package natswire_test

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"meridian/services/go-shared/natswire"
)

type mockBroker struct {
	listener net.Listener
	addr     string
	mu       sync.Mutex
	received []string
}

func startBroker(t *testing.T) *mockBroker {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	broker := &mockBroker{listener: ln, addr: ln.Addr().String()}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go broker.handle(conn)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return broker
}

func (b *mockBroker) handle(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	reader := bufio.NewReader(conn)
	_, _ = conn.Write([]byte(`INFO {"server_id":"mock-broker"}` + "\r\n"))
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		text := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(text, "CONNECT"):
			continue
		case strings.HasPrefix(text, "SUB "):
			subject := strings.Fields(text)[1]
			b.mu.Lock()
			b.received = append(b.received, "SUB "+subject)
			b.mu.Unlock()
		case strings.HasPrefix(text, "PUB "):
			parts := strings.Fields(text)
			subject := parts[1]
			size := 0
			_, _ = fmt.Sscanf(parts[2], "%d", &size)
			payload := make([]byte, size+2)
			_, _ = reader.Read(payload)
			b.mu.Lock()
			b.received = append(b.received, "PUB "+subject+" "+string(payload[:size]))
			b.mu.Unlock()
		case text == "PING":
			_, _ = conn.Write([]byte("PONG\r\n"))
		}
	}
}

func TestClientPublishSubscribeAndNextMessage(t *testing.T) {
	broker := startBroker(t)
	host, port, err := net.SplitHostPort(broker.addr)
	if err != nil {
		t.Fatal(err)
	}
	portNum := 0
	_, _ = fmt.Sscanf(port, "%d", &portNum)

	client, err := natswire.Dial(host, portNum)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer client.Close()
	if err := client.Ping(); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	msg := map[string]any{"order_id": "ord_1"}
	payload, err := natswire.EncodeMessage(msg)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Publish("meridian.orders.created", payload); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if err := client.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if err := client.Subscribe("meridian.orders.created", "1"); err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	if err := client.Flush(); err != nil {
		t.Fatalf("Flush after subscribe: %v", err)
	}
	broker.mu.Lock()
	received := append([]string(nil), broker.received...)
	broker.mu.Unlock()
	joined := strings.Join(received, "\n")
	if !strings.Contains(joined, `PUB meridian.orders.created {"order_id":"ord_1"}`) {
		t.Fatalf("broker received %q", joined)
	}
	if !strings.Contains(joined, "SUB meridian.orders.created") {
		t.Fatalf("broker subscriptions %q", joined)
	}
}

func TestClientNextMessageTimeout(t *testing.T) {
	broker := startBroker(t)
	host, port, _ := net.SplitHostPort(broker.addr)
	portNum := 0
	_, _ = fmt.Sscanf(port, "%d", &portNum)
	client, err := natswire.Dial(host, portNum)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer client.Close()
	start := time.Now()
	_, ok, err := client.NextMessage(40 * time.Millisecond)
	if err != nil {
		t.Fatalf("NextMessage: %v", err)
	}
	if ok {
		t.Fatal("expected timeout without messages")
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Fatalf("timeout took too long: %v", time.Since(start))
	}
}

func TestValidateSubject(t *testing.T) {
	for _, valid := range []string{"orders.created", "meridian.orders.created"} {
		if err := natswire.ValidateSubject(valid); err != nil {
			t.Fatalf("%q rejected: %v", valid, err)
		}
	}
	for _, invalid := range []string{"", "a..b", "a.*", "a b"} {
		if err := natswire.ValidateSubject(invalid); err == nil {
			t.Fatalf("%q accepted", invalid)
		}
	}
}
