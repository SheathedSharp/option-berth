package kit

import (
	"encoding/json"
	"fmt"
	"os"
	"time"
)

// LogEvent writes one compact JSON log line.
func LogEvent(service, level, code, msg string, fields map[string]any) {
	record := map[string]any{
		"ts":      time.Now().UTC().Format(time.RFC3339Nano),
		"level":   level,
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
	if err != nil {
		fmt.Fprintf(os.Stderr, "{\"level\":\"ERROR\",\"msg\":\"log marshal failed\"}\n")
		return
	}
	switch level {
	case "WARN", "ERROR":
		fmt.Fprintf(os.Stderr, "%s\n", data)
	default:
		fmt.Fprintf(os.Stdout, "%s\n", data)
	}
}