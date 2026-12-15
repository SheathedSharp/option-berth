package natswire

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Message is one subject/payload pair delivered by the server.
type Message struct {
	Subject string
	Payload []byte
}

// Client is a persistent NATS connection supporting fire-and-forget publishes
// and subscriptions over the text protocol. It serialises writes with a mutex
// and lets one reader goroutine or caller drive NextMessage.
type Client struct {
	host   string
	port   int
	mu     sync.Mutex
	conn   net.Conn
	reader *bufio.Reader
	closed bool
}

// Dial opens a persistent NATS connection and completes the INFO/CONNECT
// handshake.
func Dial(host string, port int) (*Client, error) {
	conn, err := dial(host, port)
	if err != nil {
		return nil, err
	}
	reader, err := handshake(conn)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &Client{host: host, port: port, conn: conn, reader: reader}, nil
}

// Close closes the underlying connection idempotently.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	if c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

// Publish writes a PUB frame. It does not wait for a server round trip; call
// Flush or Ping when delivery acknowledgement is required.
func (c *Client) Publish(subject string, payload []byte) error {
	if err := ValidateSubject(subject); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.conn == nil {
		return fmt.Errorf("nats client is closed")
	}
	if err := c.conn.SetWriteDeadline(time.Now().Add(dialTimeout)); err != nil {
		return err
	}
	header := fmt.Sprintf("PUB %s %d\r\n", subject, len(payload))
	if _, err := c.conn.Write([]byte(header)); err != nil {
		return err
	}
	if _, err := c.conn.Write(payload); err != nil {
		return err
	}
	_, err := c.conn.Write([]byte("\r\n"))
	return err
}

// Subscribe registers interest in subject under a subscription id.
func (c *Client) Subscribe(subject, sid string) error {
	if err := ValidateSubject(subject); err != nil {
		return err
	}
	if sid == "" {
		sid = "1"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.conn == nil {
		return fmt.Errorf("nats client is closed")
	}
	if err := c.conn.SetWriteDeadline(time.Now().Add(dialTimeout)); err != nil {
		return err
	}
	_, err := c.conn.Write([]byte(fmt.Sprintf("SUB %s %s\r\n", subject, sid)))
	return err
}

// Ping performs a PING/PONG round trip, answering any server PING along the
// way.
func (c *Client) Ping() error {
	if err := c.writeControl("PING\r\n"); err != nil {
		return err
	}
	for {
		line, err := c.readLine(dialTimeout)
		if err != nil {
			return err
		}
		switch strings.TrimSpace(line) {
		case "PONG":
			return nil
		case "PING":
			if err := c.writeControl("PONG\r\n"); err != nil {
				return err
			}
		default:
			if strings.HasPrefix(line, "-ERR") {
				return fmt.Errorf("%s", strings.TrimSpace(line))
			}
		}
	}
}

// Flush sends PING and waits for PONG so previously published frames have
// reached the server before the connection is used for another purpose.
func (c *Client) Flush() error { return c.Ping() }

// NextMessage waits up to timeout for one MSG frame. It returns (Message{},
// false, nil) on timeout, answering server PINGs while waiting.
func (c *Client) NextMessage(timeout time.Duration) (Message, bool, error) {
	deadline := time.Now().Add(timeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return Message{}, false, nil
		}
		line, err := c.readLine(remaining)
		if err != nil {
			if isTimeout(err) {
				return Message{}, false, nil
			}
			return Message{}, false, err
		}
		text := strings.TrimSpace(line)
		switch {
		case text == "PING":
			if err := c.writeControl("PONG\r\n"); err != nil {
				return Message{}, false, err
			}
		case text == "PONG" || text == "+OK" || strings.HasPrefix(text, "INFO "):
			continue
		case strings.HasPrefix(text, "-ERR"):
			return Message{}, false, fmt.Errorf("%s", text)
		case strings.HasPrefix(text, "MSG "):
			message, err := c.readMessageBody(text, deadline)
			if err != nil {
				return Message{}, false, err
			}
			return message, true, nil
		}
	}
}

func (c *Client) readMessageBody(header string, deadline time.Time) (Message, error) {
	parts := strings.Fields(header)
	if len(parts) < 4 {
		return Message{}, fmt.Errorf("malformed MSG line: %q", header)
	}
	subject := parts[1]
	size, err := strconv.Atoi(parts[len(parts)-1])
	if err != nil || size < 0 {
		return Message{}, fmt.Errorf("malformed MSG size in %q", header)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		return Message{}, fmt.Errorf("nats client is closed")
	}
	_ = c.conn.SetReadDeadline(deadline)
	payload := make([]byte, size)
	if _, err := io.ReadFull(c.reader, payload); err != nil {
		return Message{}, err
	}
	terminator := make([]byte, 2)
	if _, err := io.ReadFull(c.reader, terminator); err != nil {
		return Message{}, err
	}
	if string(terminator) != "\r\n" {
		return Message{}, fmt.Errorf("nats sent a malformed payload terminator")
	}
	return Message{Subject: subject, Payload: payload}, nil
}

func (c *Client) readLine(timeout time.Duration) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		return "", fmt.Errorf("nats client is closed")
	}
	if err := c.conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return "", err
	}
	return c.reader.ReadString('\n')
}

func (c *Client) writeControl(frame string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.conn == nil {
		return fmt.Errorf("nats client is closed")
	}
	if err := c.conn.SetWriteDeadline(time.Now().Add(dialTimeout)); err != nil {
		return err
	}
	_, err := c.conn.Write([]byte(frame))
	return err
}

func isTimeout(err error) bool {
	type timeout interface{ Timeout() bool }
	if netErr, ok := err.(timeout); ok {
		return netErr.Timeout()
	}
	return false
}

// ValidateSubject checks the NATS subject token rules: non-empty dot-separated
// tokens containing no whitespace or wildcard characters.
func ValidateSubject(subject string) error {
	if subject == "" {
		return fmt.Errorf("nats subject is empty")
	}
	for _, token := range strings.Split(subject, ".") {
		if token == "" {
			return fmt.Errorf("nats subject %q has an empty token", subject)
		}
		if strings.ContainsAny(token, " \t\r\n*>\x00") {
			return fmt.Errorf("nats subject %q contains invalid characters", subject)
		}
	}
	return nil
}

// EncodeMessage marshals a record as compact JSON bytes for publishing.
func EncodeMessage(record map[string]any) ([]byte, error) {
	return json.Marshal(record)
}
