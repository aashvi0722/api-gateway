// Package reload applies changes to files while the gateway is running.
package reload

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"
)

// Watcher notices changes to a set of files.
type Watcher struct {
	paths   []string
	current string
}

// NewWatcher should be called before the files are first loaded, so that a
// change made during startup is not missed.
func NewWatcher(paths ...string) *Watcher {
	return &Watcher{paths: paths, current: signature(paths)}
}

// Run calls load whenever one of the files changes, until ctx is cancelled.
// It polls, because file system events do not reach containers reliably.
// A failed load is retried at every interval.
func (w *Watcher) Run(ctx context.Context, interval time.Duration, log *slog.Logger, load func() error) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		// Taken before loading, so a change made meanwhile is seen next time.
		latest := signature(w.paths)
		if latest == w.current {
			continue
		}
		if err := load(); err != nil {
			log.Error("reload failed, still using the previous version", "files", w.paths, "error", err)
			continue
		}
		log.Info("reloaded", "files", w.paths)
		w.current = latest
	}
}

// signature changes when any of the files does.
func signature(paths []string) string {
	var b strings.Builder
	for _, path := range paths {
		if info, err := os.Stat(path); err == nil {
			fmt.Fprintf(&b, "%d:%d;", info.ModTime().UnixNano(), info.Size())
		} else {
			b.WriteString("missing;")
		}
	}
	return b.String()
}
