package logx

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAsyncDoesNotWaitForJournalLock(t *testing.T) {
	dir := t.TempDir()
	Open(dir, "async.log", "async")
	defer Close()
	stop := Async()
	mu.Lock()
	done := make(chan struct{})
	go func() {
		for i := range 2048 {
			Printf("probe %d", i)
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		mu.Unlock()
		stop()
		t.Fatal("producer blocked")
	}
	mu.Unlock()
	stop()
	b, err := os.ReadFile(filepath.Join(dir, "async.log"))
	if err != nil || !strings.Contains(string(b), "log queue full") || !strings.Contains(string(b), "probe 0") {
		t.Fatal("missing diagnostics", err)
	}
}
