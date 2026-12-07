//go:build linux

package diagnostics

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAsyncAccessLogBatchesWithoutBlockingCallers(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir logs: %v", err)
	}
	store, err := Open(Config{Directory: dir, MaxFileBytes: 1 << 20})
	if err != nil {
		t.Fatalf("open diagnostics store: %v", err)
	}
	var syncCalls atomic.Int64
	origSync := store.syncFile
	store.syncFile = func(f *os.File) error {
		syncCalls.Add(1)
		return origSync(f)
	}
	var fallback bytes.Buffer
	logger := slog.New(NewHandler(store, slog.NewJSONHandler(&fallback, nil)))

	// Emit 16 async 2xx request completions; they must coalesce into far fewer fsyncs
	// while still reaching the fallback handler immediately and persisting on Close.
	asyncCtx := WithAsyncAccessLog(context.Background())
	for i := 0; i < 16; i++ {
		logger.LogAttrs(asyncCtx, slog.LevelInfo, "request completed",
			slog.String("method", "GET"), slog.String("route", "GET /emby/Videos/{Id}/stream"),
			slog.Int("status", 206), slog.Int64("bytes", 2097152), slog.String("outcome", "completed"))
	}
	if got := strings.Count(fallback.String(), `"event":"request.completed"`); got != 16 {
		t.Fatalf("expected 16 fallback records immediately, got %d", got)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close diagnostics store: %v", err)
	}
	if calls := syncCalls.Load(); calls > 4 {
		t.Fatalf("expected async access logs to coalesce into <=4 fsyncs, got %d", calls)
	}
	matches, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil || len(matches) == 0 {
		t.Fatalf("expected persisted jsonl file, matches=%v err=%v", matches, err)
	}
	raw, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatalf("read persisted jsonl: %v", err)
	}
	if got := bytes.Count(raw, []byte(`"event":"request.completed"`)); got != 16 {
		t.Fatalf("expected all 16 async access records flushed on Close, got %d", got)
	}
}
