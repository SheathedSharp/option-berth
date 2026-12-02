package main

// The tests speak the wire format themselves: a tiny TCP server that answers a
// startup and one query the way PostgreSQL would. They prove the client parses
// real bytes, not that a real Postgres is installed.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"
)

func testMessage(kind byte, payload []byte) []byte {
	header := make([]byte, 5)
	header[0] = kind
	binary.BigEndian.PutUint32(header[1:], uint32(len(payload)+4))
	return append(header, payload...)
}

func rowDescription(columns ...string) []byte {
	payload := make([]byte, 2)
	binary.BigEndian.PutUint16(payload, uint16(len(columns)))
	for _, column := range columns {
		payload = append(payload, []byte(column)...)
		payload = append(payload, 0)
		payload = append(payload, make([]byte, 18)...)
	}
	return payload
}

func text(value string) *string { return &value }

func dataRow(values ...*string) []byte {
	payload := make([]byte, 2)
	binary.BigEndian.PutUint16(payload, uint16(len(values)))
	for _, value := range values {
		if value == nil {
			payload = binary.BigEndian.AppendUint32(payload, 0xffffffff)
			continue
		}
		payload = binary.BigEndian.AppendUint32(payload, uint32(len(*value)))
		payload = append(payload, []byte(*value)...)
	}
	return payload
}

func errorResponse(severity, code, message string) []byte {
	payload := []byte{}
	for _, field := range []struct {
		kind  byte
		value string
	}{{'S', severity}, {'C', code}, {'M', message}} {
		payload = append(payload, field.kind)
		payload = append(payload, []byte(field.value)...)
		payload = append(payload, 0)
	}
	return append(payload, 0)
}

func serveStartup(conn net.Conn) (string, error) {
	header := make([]byte, 4)
	if _, err := io.ReadFull(conn, header); err != nil {
		return "", err
	}
	size := int(binary.BigEndian.Uint32(header))
	payload := make([]byte, size-4)
	if _, err := io.ReadFull(conn, payload); err != nil {
		return "", err
	}
	if version := binary.BigEndian.Uint32(payload[:4]); version != pgProtocolVersion {
		return "", fmt.Errorf("protocol version = %d", version)
	}
	params := string(bytes.TrimRight(payload[4:], "\x00"))
	if _, err := conn.Write(testMessage('R', []byte{0, 0, 0, 0})); err != nil {
		return "", err
	}
	if _, err := conn.Write(testMessage('Z', []byte{'I'})); err != nil {
		return "", err
	}
	return params, nil
}

func readQuery(conn net.Conn) (string, error) {
	header := make([]byte, 5)
	if _, err := io.ReadFull(conn, header); err != nil {
		return "", err
	}
	if header[0] != 'Q' {
		return "", fmt.Errorf("expected Query, got %q", header[0])
	}
	size := int(binary.BigEndian.Uint32(header[1:]))
	payload := make([]byte, size-4)
	if _, err := io.ReadFull(conn, payload); err != nil {
		return "", err
	}
	return string(bytes.TrimRight(payload, "\x00")), nil
}

func listen(t *testing.T) (net.Listener, int) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener, listener.Addr().(*net.TCPAddr).Port
}

func TestQueryReadsRowsOverTheWire(t *testing.T) {
	listener, port := listen(t)
	done := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		params, err := serveStartup(conn)
		if err != nil {
			done <- err
			return
		}
		if params != "user\x00plat\x00database\x00plat_main" {
			done <- fmt.Errorf("startup params = %q", params)
			return
		}
		query, err := readQuery(conn)
		if err != nil {
			done <- err
			return
		}
		if query != "SELECT sku, stock FROM inventory_ledger" {
			done <- fmt.Errorf("query = %q", query)
			return
		}
		frames := [][]byte{
			testMessage('T', rowDescription("sku", "stock")),
			testMessage('D', dataRow(text("sku-atlas"), text("100"))),
			testMessage('D', dataRow(text("sku-beacon"), text("7"))),
			testMessage('C', []byte("SELECT 2\x00")),
			testMessage('Z', []byte{'I'}),
		}
		if _, err := conn.Write(bytes.Join(frames, nil)); err != nil {
			done <- err
			return
		}
		header := make([]byte, 5)
		if _, err := io.ReadFull(conn, header); err != nil {
			done <- err
			return
		}
		if header[0] != 'X' {
			done <- fmt.Errorf("expected Terminate, got %q", header[0])
			return
		}
		done <- nil
	}()

	rows, err := Query("127.0.0.1", port, "plat", "plat_main", "SELECT sku, stock FROM inventory_ledger")
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	if got := rows[0]["sku"]; got == nil || *got != "sku-atlas" {
		t.Fatalf("first sku = %v", got)
	}
	if got := rows[1]["stock"]; got == nil || *got != "7" {
		t.Fatalf("second stock = %v", got)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestQueryReturnsStructuredError(t *testing.T) {
	listener, port := listen(t)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := serveStartup(conn); err != nil {
			return
		}
		if _, err := readQuery(conn); err != nil {
			return
		}
		_, _ = conn.Write(testMessage('E', errorResponse("ERROR", "42P01", "relation \"orders\" does not exist")))
		_, _ = conn.Write(testMessage('Z', []byte{'I'}))
		// The client stops reading after the error; its Terminate may or may
		// not arrive before the socket closes, and either is fine here.
		header := make([]byte, 5)
		_, _ = io.ReadFull(conn, header)
	}()

	_, err := Query("127.0.0.1", port, "plat", "plat_main", "SELECT * FROM orders")
	if err == nil {
		t.Fatal("expected an error from ErrorResponse")
	}
	var pgErr *PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("error type = %T, want *PgError", err)
	}
	if pgErr.Code != "42P01" || pgErr.Severity != "ERROR" {
		t.Fatalf("PgError = %+v", pgErr)
	}
}
