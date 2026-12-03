package kit

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// WriteLive atomically records a live service file.
func WriteLive(root, service string, port int, metadata map[string]any) error {
	liveDir := filepath.Join(root, ".runtime", "live")
	if err := os.MkdirAll(liveDir, 0o755); err != nil {
		return err
	}
	target := filepath.Join(liveDir, service+".json")
	document := map[string]any{
		"service":    service,
		"pid":        os.Getpid(),
		"port":       port,
		"cwd":        mustGetwd(),
		"started_at": time.Now().UTC().Format(time.RFC3339Nano),
		"metadata":   metadata,
	}
	payload, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, payload, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, target)
}

// RemoveLive deletes the live file when it belongs to this process.
func RemoveLive(root, service string) {
	target := filepath.Join(root, ".runtime", "live", service+".json")
	raw, err := os.ReadFile(target)
	if err != nil {
		return
	}
	var document struct {
		PID int `json:"pid"`
	}
	if json.Unmarshal(raw, &document) != nil || document.PID != os.Getpid() {
		return
	}
	_ = os.Remove(target)
}

func mustGetwd() string {
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return cwd
}