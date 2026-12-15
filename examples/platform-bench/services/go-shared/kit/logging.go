package kit

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
)

// Logger writes structured JSON log records. The zero value is not usable;
// construct one with NewLogger or use the package-level LogEvent helpers.
type Logger struct {
	service string
	level   string
	stdout  io.Writer
	stderr  io.Writer
	mu      sync.Mutex
	fields  map[string]any
}

var (
	logMu      sync.Mutex
	stdoutSink io.Writer = os.Stdout
	stderrSink io.Writer = os.Stderr
)

// SetSinks replaces the process-wide log writers. It exists so tests can
// capture log output without touching the real standard streams.
func SetSinks(stdout, stderr io.Writer) func() {
	logMu.Lock()
	prevOut, prevErr := stdoutSink, stderrSink
	stdoutSink, stderrSink = stdout, stderr
	logMu.Unlock()
	return func() {
		logMu.Lock()
		stdoutSink, stderrSink = prevOut, prevErr
		logMu.Unlock()
	}
}

func sinks() (io.Writer, io.Writer) {
	logMu.Lock()
	defer logMu.Unlock()
	return stdoutSink, stderrSink
}

// NewLogger returns a logger tagged with service and the LOG_LEVEL filter
// (DEBUG, INFO, WARN, ERROR; default INFO).
func NewLogger(service string) *Logger {
	return &Logger{
		service: service,
		level:   strings.ToUpper(Env("LOG_LEVEL", "INFO")),
		stdout:  nil,
		stderr:  nil,
		fields:  map[string]any{},
	}
}

// With returns a child logger that copies the current fields and adds extra.
func (l *Logger) With(fields map[string]any) *Logger {
	child := &Logger{
		service: l.service,
		level:   l.level,
		stdout:  l.stdout,
		stderr:  l.stderr,
		fields:  make(map[string]any, len(l.fields)+len(fields)),
	}
	for k, v := range l.fields {
		child.fields[k] = v
	}
	for k, v := range fields {
		child.fields[k] = v
	}
	return child
}

func levelRank(level string) int {
	switch strings.ToUpper(level) {
	case "DEBUG":
		return 10
	case "INFO":
		return 20
	case "WARN", "WARNING":
		return 30
	case "ERROR":
		return 40
	default:
		return 20
	}
}

func (l *Logger) enabled(level string) bool {
	return levelRank(level) >= levelRank(l.level)
}

func (l *Logger) write(level, code, msg string, fields map[string]any) {
	if l == nil {
		return
	}
	upper := strings.ToUpper(level)
	if !l.enabled(upper) {
		return
	}
	record := map[string]any{
		"ts":      time.Now().UTC().Format(time.RFC3339Nano),
		"level":   upper,
		"service": l.service,
		"pid":     os.Getpid(),
		"msg":     msg,
	}
	if code != "" {
		record["code"] = code
	}
	for k, v := range l.fields {
		record[k] = v
	}
	for k, v := range fields {
		record[k] = v
	}
	data, err := json.Marshal(record)
	if err != nil {
		out, errOut := sinks()
		if l.stdout != nil {
			out = l.stdout
		}
		if l.stderr != nil {
			errOut = l.stderr
		}
		_ = out
		fmt.Fprintf(errOut, "{\"level\":\"ERROR\",\"msg\":\"log marshal failed\"}\n")
		return
	}
	out, errOut := sinks()
	if l.stdout != nil {
		out = l.stdout
	}
	if l.stderr != nil {
		errOut = l.stderr
	}
	switch upper {
	case "WARN", "WARNING", "ERROR":
		l.mu.Lock()
		fmt.Fprintf(errOut, "%s\n", data)
		l.mu.Unlock()
	default:
		l.mu.Lock()
		fmt.Fprintf(out, "%s\n", data)
		l.mu.Unlock()
	}
}

// Debug logs a DEBUG record.
func (l *Logger) Debug(code, msg string, fields map[string]any) {
	l.write("DEBUG", code, msg, fields)
}

// Info logs an INFO record.
func (l *Logger) Info(code, msg string, fields map[string]any) {
	l.write("INFO", code, msg, fields)
}

// Warn logs a WARN record.
func (l *Logger) Warn(code, msg string, fields map[string]any) {
	l.write("WARN", code, msg, fields)
}

// Error logs an ERROR record.
func (l *Logger) Error(code, msg string, fields map[string]any) {
	l.write("ERROR", code, msg, fields)
}

// LogEvent writes one compact JSON log line using the default sinks.
func LogEvent(service, level, code, msg string, fields map[string]any) {
	record := map[string]any{
		"ts":      time.Now().UTC().Format(time.RFC3339Nano),
		"level":   strings.ToUpper(level),
		"service": service,
		"pid":     os.Getpid(),
		"msg":     msg,
	}
	if code != "" {
		record["code"] = code
	}
	for key, value := range fields {
		record[key] = value
	}
	data, err := json.Marshal(record)
	out, errOut := sinks()
	if err != nil {
		fmt.Fprintf(errOut, "{\"level\":\"ERROR\",\"msg\":\"log marshal failed\"}\n")
		return
	}
	switch strings.ToUpper(level) {
	case "WARN", "WARNING", "ERROR":
		logMu.Lock()
		fmt.Fprintf(errOut, "%s\n", data)
		logMu.Unlock()
	default:
		logMu.Lock()
		fmt.Fprintf(out, "%s\n", data)
		logMu.Unlock()
	}
}
