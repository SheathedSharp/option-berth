package natswire_test

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"meridian/services/go-shared/natswire"
)

func startMockNats(t *testing.T) (string, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go handleMockNats(t, conn)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	addr := ln.Addr().(*net.TCPAddr)
	return addr.IP.String(), addr.Port
}

func handleMockNats(t *testing.T, conn net.Conn) {
	t.Helper()
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	reader := bufio.NewReader(conn)
	if _, err := conn.Write([]byte(`INFO {"server_id":"mock","version":"test"}` + "\r\n")); err != nil {
		return
	}
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		text := strings.TrimSpace(line)
		if strings.HasPrefix(text, "CONNECT") {
			continue
		}
		if strings.HasPrefix(text, "PUB ") {
			parts := strings.Fields(text)
			if len(parts) >= 3 {
				size := 0
				_, _ = fmt.Sscanf(parts[2], "%d", &size)
				payload := make([]byte, size+2)
				_, _ = reader.Read(payload)
			}
			continue
		}
		if text == "PING" {
			_, _ = conn.Write([]byte("PONG\r\n"))
		}
	}
}

func TestPingAgainstMockServer(t *testing.T) {
	host, port := startMockNats(t)
	if err := natswire.Ping(host, port); err != nil {
		t.Fatalf("Ping: %v", err)
	}
}

func TestPublishAgainstMockServer(t *testing.T) {
	host, port := startMockNats(t)
	if err := natswire.Publish(host, port, "meridian.orders.created", []byte(`{"id":"o-1"}`)); err != nil {
		t.Fatalf("Publish: %v", err)
	}
}