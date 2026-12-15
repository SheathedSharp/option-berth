package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"sync"
	"time"

	"meridian/services/go-shared/kit"
)

// Watcher polls a file for content changes and invokes onChange with the new
// digest. It is used for tax table hot reloads without adding filesystem
// dependencies outside the standard library.
type Watcher struct {
	Path       string
	Interval   time.Duration
	Logger     *kit.Logger
	onChange   func(digest string)
	mu         sync.Mutex
	lastDigest string
}

// NewWatcher builds a file watcher; interval <= 0 defaults to 2 seconds.
func NewWatcher(path string, interval time.Duration, logger *kit.Logger, onChange func(digest string)) *Watcher {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	return &Watcher{Path: path, Interval: interval, Logger: logger, onChange: onChange}
}

// Prime records the current file digest without invoking onChange.
func (w *Watcher) Prime() string {
	digest, err := fileDigest(w.Path)
	if err != nil {
		return ""
	}
	w.mu.Lock()
	w.lastDigest = digest
	w.mu.Unlock()
	return digest
}

// Run polls until ctx is cancelled. A digest change triggers onChange once;
// read errors are logged at WARN and retried on the next tick.
func (w *Watcher) Run(ctx context.Context) {
	if w.lastDigest == "" {
		w.Prime()
	}
	ticker := time.NewTicker(w.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.check()
		}
	}
}

func (w *Watcher) check() {
	digest, err := fileDigest(w.Path)
	if err != nil {
		if w.Logger != nil {
			w.Logger.Warn("watch_read_failed", "could not stat watched file", map[string]any{
				"path": w.Path, "error": err.Error(),
			})
		}
		return
	}
	w.mu.Lock()
	changed := digest != w.lastDigest
	if changed {
		w.lastDigest = digest
	}
	w.mu.Unlock()
	if changed && w.onChange != nil {
		w.onChange(digest)
	}
}

// CurrentDigest returns the last observed digest.
func (w *Watcher) CurrentDigest() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.lastDigest
}

func fileDigest(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}
