package pgwire_test

import (
	"bytes"
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"meridian/services/go-shared/pgwire"
)

// mockServer accepts many sequential connections and answers each query with
// the fixed "SELECT 1" row, recording connection count.
type mockServer struct {
	listener net.Listener
	port     int
	mu       sync.Mutex
	conns    int
	queries  []string
	closed   bool
	wg       sync.WaitGroup
}

func startMockServer(t *testing.T) *mockServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := &mockServer{listener: ln, port: ln.Addr().(*net.TCPAddr).Port}
	server.wg.Add(1)
	go server.accept()
	t.Cleanup(func() {
		server.mu.Lock()
		server.closed = true
		server.mu.Unlock()
		_ = ln.Close()
		server.wg.Wait()
	})
	return server
}

func (s *mockServer) accept() {
	defer s.wg.Done()
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conns++
		s.mu.Unlock()
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.handle(conn)
		}()
	}
}

func (s *mockServer) handle(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := serveStartup(conn); err != nil {
		return
	}
	for {
		query, err := readQuery(conn)
		if err != nil {
			return
		}
		s.mu.Lock()
		s.queries = append(s.queries, query)
		s.mu.Unlock()
		colName := "one"
		payload := rowDescription(colName)
		frames := [][]byte{
			testMessage('T', payload),
			testMessage('D', dataRow(text("1"))),
			testMessage('C', []byte("SELECT 1\x00")),
			testMessage('Z', []byte{'I'}),
		}
		if _, err := conn.Write(bytes.Join(frames, nil)); err != nil {
			return
		}
	}
}

func TestPoolReusesConnectionsAndReportsStats(t *testing.T) {
	server := startMockServer(t)
	pool := pgwire.NewPool(pgwire.Config{Host: "127.0.0.1", Port: server.port, Timeout: time.Second}, 2, 1)
	defer pool.Close()
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		rows, err := pool.Query(ctx, "SELECT 1")
		if err != nil {
			t.Fatalf("query %d: %v", i, err)
		}
		if len(rows) != 1 || *rows[0]["one"] != "1" {
			t.Fatalf("rows = %v", rows)
		}
	}
	stats := pool.Stats()
	if stats.Opened != 1 {
		t.Fatalf("opened = %d, want reused connection", stats.Opened)
	}
	if stats.Acquired != 3 || stats.Released != 3 || stats.InUse != 0 || stats.Idle != 1 {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestPoolLimitsConcurrencyAndTimesOut(t *testing.T) {
	server := startMockServer(t)
	pool := pgwire.NewPool(pgwire.Config{Host: "127.0.0.1", Port: server.port, Timeout: time.Second}, 1, 1)
	defer pool.Close()
	conn, err := pool.Acquire(context.Background())
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := pool.Query(ctx, "SELECT 1"); err == nil {
		t.Fatal("expected timeout while pool is exhausted")
	}
	pool.Release(conn)
	if _, err := pool.Query(context.Background(), "SELECT 1"); err != nil {
		t.Fatalf("query after release: %v", err)
	}
	if pool.Stats().Timeouts != 1 {
		t.Fatalf("timeouts = %d", pool.Stats().Timeouts)
	}
}

func TestPoolPingAndExecute(t *testing.T) {
	server := startMockServer(t)
	pool := pgwire.NewPool(pgwire.Config{Host: "127.0.0.1", Port: server.port, Timeout: time.Second}, 1, 1)
	defer pool.Close()
	if err := pool.Ping(context.Background()); err != nil {
		t.Fatalf("ping: %v", err)
	}
	tag, err := pool.Execute(context.Background(), "SELECT 1")
	if err != nil || tag != "SELECT 1" {
		t.Fatalf("tag=%q err=%v", tag, err)
	}
}

func TestQuoteIdentAndLiteral(t *testing.T) {
	if got := pgwire.Quote("O'Brien"); got != "'O''Brien'" {
		t.Fatalf("Quote = %q", got)
	}
	if got := pgwire.Ident(`weird"name`); got != `"weird""name"` {
		t.Fatalf("Ident = %q", got)
	}
	if got := pgwire.Literal(nil); got != "NULL" {
		t.Fatalf("Literal(nil) = %q", got)
	}
	if got := pgwire.Literal(true); got != "TRUE" {
		t.Fatalf("Literal(true) = %q", got)
	}
	if got := pgwire.Literal(42); got != "42" {
		t.Fatalf("Literal(42) = %q", got)
	}
	if got := pgwire.Literal("x"); got != "'x'" {
		t.Fatalf("Literal(x) = %q", got)
	}
}

func TestSelectBuilderRendering(t *testing.T) {
	cond := &pgwire.Conditions{}
	cond.Eq("sku", "sku-keyboard").Eq("deleted_at", nil).In("status", "created", "paid")
	query := pgwire.Select("id", "sku").
		From("orders", "o").
		Where("qty >= ?", 2).
		Where("created_at > now() - interval ?", "1 day").
		OrderBy("created_at DESC").
		Limit(50).
		Offset(10).
		String()
	want := "SELECT id, sku FROM orders AS o WHERE qty >= 2 AND created_at > now() - interval '1 day' ORDER BY created_at DESC LIMIT 50 OFFSET 10"
	if query != want {
		t.Fatalf("query =\n%s\nwant\n%s", query, want)
	}
	if got := cond.SQL(); got != "sku = 'sku-keyboard' AND deleted_at IS NULL AND status IN ('created', 'paid')" {
		t.Fatalf("conditions = %q", got)
	}
	empty := &pgwire.Conditions{}
	if got := empty.In("sku"); got == nil || empty.SQL() != "FALSE" {
		t.Fatalf("empty IN = %q", empty.SQL())
	}
}

func TestInsertBuilderAndErrors(t *testing.T) {
	stmt, err := pgwire.Insert("orders", "id", "qty", "status").
		Values("ord_1", 2, "created").
		OnConflictDoNothing("id").
		Returning("id").
		Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	want := "INSERT INTO orders (id, qty, status) VALUES ('ord_1', 2, 'created') ON CONFLICT (id) DO NOTHING RETURNING id"
	if stmt != want {
		t.Fatalf("stmt = %q", stmt)
	}
	if _, err := pgwire.Insert("t", "a").Values(1, 2).Build(); err == nil {
		t.Fatal("expected column count error")
	}
	if _, err := pgwire.Insert("t", "a").Build(); err == nil {
		t.Fatal("expected empty row error")
	}
	update := pgwire.Update("inventory_ledger").Set("available", 10).Where("sku = ?", "sku-dock").String()
	if update != "UPDATE inventory_ledger SET available = 10 WHERE sku = 'sku-dock'" {
		t.Fatalf("update = %q", update)
	}
}

func TestRowMapDropsPointersAndKeepsOrderIndependent(t *testing.T) {
	value := "50"
	rows := []pgwire.Row{{"sku": text("sku-dock"), "reserved": nil, "available": &value}}
	mapped := pgwire.RowMap(rows)
	if len(mapped) != 1 || mapped[0]["sku"] != "sku-dock" || mapped[0]["reserved"] != nil || mapped[0]["available"] != "50" {
		t.Fatalf("mapped = %v", mapped)
	}
}
