package natswire

import (
	"bufio"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

const dialTimeout = 5 * time.Second

func dial(host string, port int) (net.Conn, error) {
	return net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), dialTimeout)
}

func handshake(conn net.Conn) (*bufio.Reader, error) {
	reader := bufio.NewReader(conn)
	line, err := reader.ReadString('\n')
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(line, "INFO ") {
		return nil, fmt.Errorf("expected INFO, got %q", strings.TrimSpace(line))
	}
	if _, err := conn.Write([]byte(`CONNECT {"verbose":false,"pedantic":false,"lang":"go","version":"bench"}` + "\r\n")); err != nil {
		return nil, err
	}
	return reader, nil
}

// Ping checks NATS liveness with a PING/PONG round trip.
func Ping(host string, port int) error {
	conn, err := dial(host, port)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(dialTimeout))
	reader, err := handshake(conn)
	if err != nil {
		return err
	}
	if _, err := conn.Write([]byte("PING\r\n")); err != nil {
		return err
	}
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return err
		}
		text := strings.TrimSpace(line)
		switch text {
		case "PONG":
			return nil
		case "PING":
			if _, err := conn.Write([]byte("PONG\r\n")); err != nil {
				return err
			}
		default:
			if strings.HasPrefix(text, "-ERR") {
				return fmt.Errorf("%s", text)
			}
		}
	}
}

// Publish sends a fire-and-forget PUB to NATS.
func Publish(host string, port int, subject string, payload []byte) error {
	conn, err := dial(host, port)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(dialTimeout))
	reader, err := handshake(conn)
	if err != nil {
		return err
	}
	header := fmt.Sprintf("PUB %s %d\r\n", subject, len(payload))
	if _, err := conn.Write([]byte(header)); err != nil {
		return err
	}
	if _, err := conn.Write(payload); err != nil {
		return err
	}
	if _, err := conn.Write([]byte("\r\n")); err != nil {
		return err
	}
	if _, err := conn.Write([]byte("PING\r\n")); err != nil {
		return err
	}
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return err
		}
		text := strings.TrimSpace(line)
		switch text {
		case "PONG":
			return nil
		case "PING":
			if _, err := conn.Write([]byte("PONG\r\n")); err != nil {
				return err
			}
		default:
			if strings.HasPrefix(text, "-ERR") {
				return fmt.Errorf("%s", text)
			}
		}
	}
}