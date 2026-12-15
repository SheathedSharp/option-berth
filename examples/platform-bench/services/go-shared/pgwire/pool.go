package pgwire

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Config describes how a Pool connects to one database.
type Config struct {
	Host     string
	Port     int
	User     string
	Database string
	Timeout  time.Duration
}

// Stats is a point-in-time snapshot of pool activity.
type Stats struct {
	Opened      int64 `json:"opened"`
	Closed      int64 `json:"closed"`
	Acquired    int64 `json:"acquired"`
	Released    int64 `json:"released"`
	Timeouts    int64 `json:"timeouts"`
	InUse       int64 `json:"in_use"`
	Idle        int64 `json:"idle"`
	MaxOpen     int   `json:"max_open"`
	Waiters     int   `json:"waiters"`
	QueryErrors int64 `json:"query_errors"`
}

// Conn is one reusable PostgreSQL wire connection.
type Conn struct {
	address string
	conn    net.Conn
	reader  *bufio.Reader
	timeout time.Duration
	broken  bool
}

func dialConn(cfg Config) (*Conn, error) {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	host := cfg.Host
	if host == "" {
		host = "127.0.0.1"
	}
	user := cfg.User
	if user == "" {
		user = "plat"
	}
	database := cfg.Database
	if database == "" {
		database = "plat_main"
	}
	address := net.JoinHostPort(host, strconv.Itoa(cfg.Port))
	conn, err := net.DialTimeout("tcp", address, timeout)
	if err != nil {
		return nil, fmt.Errorf("postgres at %s: %w", address, err)
	}
	c := &Conn{address: address, conn: conn, reader: bufio.NewReader(conn), timeout: timeout}
	if err := c.setDeadline(timeout); err != nil {
		c.Close()
		return nil, err
	}
	if err := startup(conn, c.reader, user, database); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func (c *Conn) setDeadline(timeout time.Duration) error {
	if timeout <= 0 {
		timeout = c.timeout
	}
	return c.conn.SetDeadline(time.Now().Add(timeout))
}

// Query runs a simple-protocol query and returns rows keyed by column name.
func (c *Conn) Query(ctx context.Context, sql string) ([]Row, error) {
	if c.broken {
		return nil, errors.New("pgwire: connection is broken")
	}
	deadline := c.timeout
	if ctx != nil {
		if ctxDeadline, ok := ctx.Deadline(); ok {
			remaining := time.Until(ctxDeadline)
			if remaining <= 0 {
				return nil, context.DeadlineExceeded
			}
			if remaining < deadline {
				deadline = remaining
			}
		}
	}
	if err := c.setDeadline(deadline); err != nil {
		c.broken = true
		return nil, err
	}
	rows, err := simpleQuery(c.conn, c.reader, sql)
	if err != nil {
		var pgErr *PgError
		if !errors.As(err, &pgErr) {
			c.broken = true
		}
		return nil, err
	}
	return rows, nil
}

// Execute runs a statement and returns its command tag.
func (c *Conn) Execute(ctx context.Context, sql string) (string, error) {
	if c.broken {
		return "", errors.New("pgwire: connection is broken")
	}
	deadline := c.timeout
	if ctx != nil {
		if ctxDeadline, ok := ctx.Deadline(); ok {
			remaining := time.Until(ctxDeadline)
			if remaining <= 0 {
				return "", context.DeadlineExceeded
			}
			if remaining < deadline {
				deadline = remaining
			}
		}
	}
	if err := c.setDeadline(deadline); err != nil {
		c.broken = true
		return "", err
	}
	if err := writeMessage(c.conn, 'Q', append([]byte(sql), 0)); err != nil {
		c.broken = true
		return "", err
	}
	var tag string
	for {
		kind, payload, err := readMessage(c.reader)
		if err != nil {
			c.broken = true
			return "", err
		}
		switch kind {
		case 'C':
			tag = string(payload)
			for len(tag) > 0 && tag[len(tag)-1] == 0 {
				tag = tag[:len(tag)-1]
			}
		case 'E':
			return "", parsePgError(payload)
		case 'Z':
			return tag, nil
		}
	}
}

// Ping checks the connection with a trivial SELECT.
func (c *Conn) Ping(ctx context.Context) error {
	_, err := c.Query(ctx, "SELECT 1")
	return err
}

// Close terminates the wire protocol session and closes the socket.
func (c *Conn) Close() error {
	if c.conn == nil {
		return nil
	}
	_ = writeMessage(c.conn, 'X', nil)
	err := c.conn.Close()
	c.conn = nil
	c.broken = true
	return err
}

// Pool borrows reusable connections up to MaxOpen. A connection that failed in
// transport terms is discarded rather than returned to the idle set.
type Pool struct {
	cfg      Config
	maxOpen  int
	maxIdle  int
	mu       sync.Mutex
	idle     []*Conn
	waiters  int
	inUse    int
	opened   atomic.Int64
	closed   atomic.Int64
	acquired atomic.Int64
	released atomic.Int64
	timeouts atomic.Int64
	qErrors  atomic.Int64
}

// NewPool validates config and returns a pool. maxOpen <= 0 defaults to 4.
func NewPool(cfg Config, maxOpen, maxIdle int) *Pool {
	if maxOpen <= 0 {
		maxOpen = 4
	}
	if maxIdle < 0 {
		maxIdle = 0
	}
	if maxIdle > maxOpen {
		maxIdle = maxOpen
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 5 * time.Second
	}
	return &Pool{cfg: cfg, maxOpen: maxOpen, maxIdle: maxIdle}
}

// Acquire returns a connection, waiting until one is idle or the context ends.
func (p *Pool) Acquire(ctx context.Context) (*Conn, error) {
	deadlineCh := ctx.Done()
	for {
		p.mu.Lock()
		if len(p.idle) > 0 {
			conn := p.idle[len(p.idle)-1]
			p.idle = p.idle[:len(p.idle)-1]
			p.inUse++
			p.mu.Unlock()
			p.acquired.Add(1)
			return conn, nil
		}
		if p.inUse < p.maxOpen {
			p.inUse++
			p.mu.Unlock()
			conn, err := dialConn(p.cfg)
			if err != nil {
				p.mu.Lock()
				p.inUse--
				p.mu.Unlock()
				return nil, err
			}
			p.opened.Add(1)
			p.acquired.Add(1)
			return conn, nil
		}
		p.waiters++
		p.mu.Unlock()
		waitTimer := time.NewTimer(2 * time.Millisecond)
		select {
		case <-deadlineCh:
			waitTimer.Stop()
			p.mu.Lock()
			p.waiters--
			p.mu.Unlock()
			p.timeouts.Add(1)
			return nil, ctx.Err()
		case <-waitTimer.C:
			p.mu.Lock()
			p.waiters--
			p.mu.Unlock()
		}
	}
}

// Release returns a healthy connection to the pool or closes it.
func (p *Pool) Release(conn *Conn) {
	if conn == nil {
		return
	}
	p.released.Add(1)
	p.mu.Lock()
	p.inUse--
	if conn.broken || len(p.idle) >= p.maxIdle {
		p.mu.Unlock()
		_ = conn.Close()
		p.closed.Add(1)
		return
	}
	p.idle = append(p.idle, conn)
	p.mu.Unlock()
}

// Query borrows a connection for one query and always returns it.
func (p *Pool) Query(ctx context.Context, sql string) ([]Row, error) {
	conn, err := p.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer p.Release(conn)
	rows, err := conn.Query(ctx, sql)
	if err != nil {
		p.qErrors.Add(1)
	}
	return rows, err
}

// Execute borrows a connection for one statement.
func (p *Pool) Execute(ctx context.Context, sql string) (string, error) {
	conn, err := p.Acquire(ctx)
	if err != nil {
		return "", err
	}
	defer p.Release(conn)
	tag, err := conn.Execute(ctx, sql)
	if err != nil {
		p.qErrors.Add(1)
	}
	return tag, err
}

// Ping tests a borrowed connection.
func (p *Pool) Ping(ctx context.Context) error {
	conn, err := p.Acquire(ctx)
	if err != nil {
		return err
	}
	defer p.Release(conn)
	return conn.Ping(ctx)
}

// Stats reports pool counters and current occupancy.
func (p *Pool) Stats() Stats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return Stats{
		Opened:      p.opened.Load(),
		Closed:      p.closed.Load(),
		Acquired:    p.acquired.Load(),
		Released:    p.released.Load(),
		Timeouts:    p.timeouts.Load(),
		InUse:       int64(p.inUse),
		Idle:        int64(len(p.idle)),
		MaxOpen:     p.maxOpen,
		Waiters:     p.waiters,
		QueryErrors: p.qErrors.Load(),
	}
}

// Close drains idle connections. In-flight connections close when released.
func (p *Pool) Close() {
	p.mu.Lock()
	idle := p.idle
	p.idle = nil
	p.mu.Unlock()
	for _, conn := range idle {
		_ = conn.Close()
		p.closed.Add(1)
	}
}
