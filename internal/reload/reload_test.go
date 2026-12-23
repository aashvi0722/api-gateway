package reload

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestWatcher(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	write := func(content string) {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	synctest.Test(t, func(t *testing.T) {
		var loads atomic.Int64
		var broken atomic.Bool
		w := NewWatcher(path)
		go w.Run(t.Context(), time.Second, slog.New(slog.DiscardHandler), func() error {
			loads.Add(1)
			if broken.Load() {
				return errors.New("broken")
			}
			return nil
		})
		step := func(want int64, what string) {
			t.Helper()
			time.Sleep(time.Second)
			synctest.Wait()
			if got := loads.Load(); got != want {
				t.Fatalf("%s: %d loads, want %d", what, got, want)
			}
		}
		step(0, "nothing there yet")
		write("a")
		step(1, "created")
		step(1, "unchanged")
		broken.Store(true)
		write("ab")
		step(2, "changed but broken")
		step(3, "retried")
		broken.Store(false)
		step(4, "retried and fixed")
		step(4, "unchanged after the fix")
	})
}
