package pgwire

// A PostgreSQL v3.0 simple-query client in the standard library only.
//
// It is deliberately a function, not a pool: `bff-admin` opens a connection
// per request, uses it and closes it. A pool would be a second piece of state
// to keep consistent, and at this call rate it buys nothing.

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

const (
	pgProtocolVersion = 196608 // 3.0
	pgDialTimeout     = 5 * time.Second
)

// Row is one result row keyed by column name. A nil value is SQL NULL.
type Row map[string]*string

// PgError is a structured ErrorResponse from the server.
type PgError struct {
	Severity string
	Code     string
	Message  string
}

func (e *PgError) Error() string {
	return fmt.Sprintf("%s %s: %s", e.Severity, e.Code, e.Message)
}

// Quote escapes a string as a SQL literal.
func Quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// Query runs one simple-protocol statement and returns its rows.
func Query(host string, port int, user, database, sql string) ([]Row, error) {
	address := net.JoinHostPort(host, strconv.Itoa(port))
	conn, err := net.DialTimeout("tcp", address, pgDialTimeout)
	if err != nil {
		return nil, fmt.Errorf("postgres at %s: %w", address, err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(pgDialTimeout)); err != nil {
		return nil, err
	}
	reader := bufio.NewReader(conn)
	if err := startup(conn, reader, user, database); err != nil {
		return nil, err
	}
	rows, err := simpleQuery(conn, reader, sql)
	if err != nil {
		return nil, err
	}
	// Terminate is best effort: the answer is already read, and a refused
	// write must not turn a successful query into a failure.
	_ = writeMessage(conn, 'X', nil)
	return rows, nil
}

func writeMessage(w io.Writer, kind byte, payload []byte) error {
	header := make([]byte, 5)
	header[0] = kind
	binary.BigEndian.PutUint32(header[1:], uint32(len(payload)+4))
	if _, err := w.Write(header); err != nil {
		return err
	}
	if len(payload) == 0 {
		return nil
	}
	_, err := w.Write(payload)
	return err
}

func readMessage(r *bufio.Reader) (byte, []byte, error) {
	header := make([]byte, 5)
	if _, err := io.ReadFull(r, header); err != nil {
		return 0, nil, err
	}
	size := int(binary.BigEndian.Uint32(header[1:]))
	if size < 4 {
		return 0, nil, fmt.Errorf("postgres sent message length %d", size)
	}
	payload := make([]byte, size-4)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return header[0], payload, nil
}

func startup(conn net.Conn, r *bufio.Reader, user, database string) error {
	payload := make([]byte, 4)
	binary.BigEndian.PutUint32(payload, pgProtocolVersion)
	payload = append(payload, []byte("user\x00"+user+"\x00database\x00"+database+"\x00\x00")...)
	header := make([]byte, 4)
	binary.BigEndian.PutUint32(header, uint32(len(payload)+4))
	if _, err := conn.Write(header); err != nil {
		return err
	}
	if _, err := conn.Write(payload); err != nil {
		return err
	}
	for {
		kind, body, err := readMessage(r)
		if err != nil {
			return err
		}
		switch kind {
		case 'E':
			return parsePgError(body)
		case 'R':
			if len(body) < 4 {
				return fmt.Errorf("postgres sent a short Authentication message")
			}
			if method := binary.BigEndian.Uint32(body); method != 0 {
				return fmt.Errorf("authentication method %d is not supported; "+
					"configure POSTGRES_HOST_AUTH_METHOD=trust", method)
			}
		case 'Z':
			return nil
		}
	}
}

func parsePgError(payload []byte) error {
	err := &PgError{}
	for offset := 0; offset < len(payload) && payload[offset] != 0; {
		field := payload[offset]
		end := offset + 1
		for end < len(payload) && payload[end] != 0 {
			end++
		}
		value := string(payload[offset+1 : end])
		switch field {
		case 'S':
			err.Severity = value
		case 'C':
			err.Code = value
		case 'M':
			err.Message = value
		}
		offset = end + 1
	}
	return err
}

func parseRowDescription(payload []byte) ([]string, error) {
	if len(payload) < 2 {
		return nil, fmt.Errorf("postgres sent a short RowDescription")
	}
	count := int(int16(binary.BigEndian.Uint16(payload)))
	offset := 2
	names := make([]string, 0, count)
	for index := 0; index < count; index++ {
		end := offset
		for end < len(payload) && payload[end] != 0 {
			end++
		}
		if end >= len(payload) {
			return nil, fmt.Errorf("postgres sent an unterminated column name")
		}
		names = append(names, string(payload[offset:end]))
		offset = end + 1 + 18 // table oid, attnum, type oid, typlen, typmod, format
	}
	return names, nil
}

func parseDataRow(payload []byte, names []string) (Row, error) {
	if len(payload) < 2 {
		return nil, fmt.Errorf("postgres sent a short DataRow")
	}
	count := int(int16(binary.BigEndian.Uint16(payload)))
	offset := 2
	row := make(Row, count)
	for index := 0; index < count; index++ {
		if offset+4 > len(payload) {
			return nil, fmt.Errorf("postgres sent a short DataRow value")
		}
		length := int(int32(binary.BigEndian.Uint32(payload[offset:])))
		offset += 4
		name := strconv.Itoa(index)
		if index < len(names) {
			name = names[index]
		}
		if length == -1 {
			row[name] = nil
			continue
		}
		if offset+length > len(payload) {
			return nil, fmt.Errorf("postgres sent a short DataRow value")
		}
		value := string(payload[offset : offset+length])
		offset += length
		row[name] = &value
	}
	return row, nil
}

func simpleQuery(conn net.Conn, r *bufio.Reader, sql string) ([]Row, error) {
	if err := writeMessage(conn, 'Q', append([]byte(sql), 0)); err != nil {
		return nil, err
	}
	var names []string
	var rows []Row
	for {
		kind, payload, err := readMessage(r)
		if err != nil {
			return nil, err
		}
		switch kind {
		case 'T':
			names, err = parseRowDescription(payload)
			if err != nil {
				return nil, err
			}
		case 'D':
			row, err := parseDataRow(payload, names)
			if err != nil {
				return nil, err
			}
			rows = append(rows, row)
		case 'E':
			return nil, parsePgError(payload)
		case 'Z':
			return rows, nil
		}
	}
}
