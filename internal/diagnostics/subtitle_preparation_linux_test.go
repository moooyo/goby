//go:build linux

package diagnostics

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestSubtitlePreparationQueueDoesNotWaitForLogging(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := testStore(t, Config{})
		name := store.activeName
		gate := newDiagnosticSyncGate()
		defer gate.allow()
		firstSync := true
		store.syncFile = func(file *os.File) error {
			if firstSync && strings.HasSuffix(file.Name(), ".jsonl") {
				firstSync = false
				gate.block()
			}
			return file.Sync()
		}
		line := []byte("{}\n")
		durable := startDiagnosticAppend(store, context.Background(), line)
		<-gate.entered
		store.writerMu.Lock()
		contended := store.TrySubtitlePreparation(time.Now(), slog.String("request_id", diagnosticTestID))
		store.writerMu.Unlock()
		if contended || store.tryAppendRecord(nil) || store.tryAppendRecord(bytes.Repeat([]byte("x"), MaxRecordBytes+1)) {
			t.Fatal("best-effort admission waited for a lock or accepted invalid data")
		}
		at := time.Now()
		if !store.TrySubtitlePreparation(at, slog.String("request_id", diagnosticTestID), slog.String("subtitle_outcome", "ready"),
			slog.Int64("duration_ms", 32), slog.Int64("queue_ms", 0), slog.Int64("ffmpeg_wall_ms", 21),
			slog.String("source", "private-path"), slog.String("subtitle_lookup", "hit"), slog.String("subtitle_attempt_id", diagnosticTestID),
			slog.String("subtitle_render_ms", "private-cue"), slog.Int("read_setup_ms", -1), slog.Int64("validate_ms", 1<<62)) {
			t.Fatal("settlement blocked on the unrelated synchronous write")
		}
		copyLine := []byte("{\"witness\":true}\n")
		if !store.tryAppendRecord(copyLine) {
			t.Fatal("small copied line was not accepted")
		}
		clear(copyLine)
		for i := 2; i < maxQueuedRecords; i++ {
			if !store.tryAppendRecord(line) {
				t.Fatalf("shared writer rejected bounded record %d", i)
			}
		}
		if store.TrySubtitlePreparation(time.Now(), slog.String("request_id", diagnosticTestID)) {
			t.Fatal("best-effort publication exceeded the normal queue capacity")
		}
		requireDiagnosticPending(t, durable)
		closed := make(chan error, 1)
		go func() { closed <- store.Close() }()
		requireDiagnosticPending(t, closed)
		if store.TrySubtitlePreparation(time.Now(), slog.String("request_id", diagnosticTestID)) {
			t.Fatal("the draining writer accepted a late optional record")
		}
		gate.allow()
		requireDiagnosticResult(t, durable, nil)
		requireDiagnosticResult(t, closed, nil)
		data, err := os.ReadFile(filepath.Join(store.cfg.Directory, name))
		if err != nil {
			t.Fatal(err)
		}
		lines := bytes.Split(bytes.TrimSuffix(data, []byte{'\n'}), []byte{'\n'})
		if len(lines) != 1+maxQueuedRecords || string(lines[2]) != `{"witness":true}` {
			t.Fatal("shutdown did not drain optional records, or the input buffer was borrowed")
		}
		got := diagnosticJSON(t, append(bytes.Clone(lines[1]), '\n'))
		if got["event"] != subtitlePreparationEvent || got["request_id"] != diagnosticTestID || got["subtitle_outcome"] != "ready" ||
			got["queue_ms"] != float64(0) || got["ffmpeg_wall_ms"] != float64(21) || got["duration_ms"] != float64(32) || got["time"] != at.UTC().Format(time.RFC3339Nano) {
			t.Fatalf("settlement fields or occurrence clock were lost: %v", got)
		}
		for _, key := range []string{"source", "subtitle_lookup", "subtitle_attempt_id", "subtitle_render_ms", "read_setup_ms", "validate_ms"} {
			if _, present := got[key]; present {
				t.Fatalf("unexpected settlement field: %s", key)
			}
		}
		if bytes.Contains(data, []byte("private-")) {
			t.Fatal("diagnostic retained a sentinel private value")
		}
	})
}

func TestSubtitleTimingFieldsAreBoundToTheirEvents(t *testing.T) {
	h := &diagnosticHandler{}
	at := time.Now()
	for _, test := range []struct {
		name  string
		attrs []slog.Attr
		kept  []string
	}{
		{"request.completed", []slog.Attr{slog.String("subtitle_attempt_id", diagnosticTestID), slog.String("subtitle_lookup", "joined"),
			slog.String("subtitle_read", "preparing"), slog.Int("subtitle_cache_ms", 500), slog.Int("subtitle_ready_before_ms", 0),
			slog.Int("queue_ms", 6), slog.String("subtitle_outcome", "ready"), slog.String("path", "private-path")},
			[]string{"subtitle_attempt_id", "subtitle_lookup", "subtitle_read", "subtitle_cache_ms", "subtitle_ready_before_ms"}},
		{"request.completed", []slog.Attr{slog.String("subtitle_attempt_id", "private-token"), slog.Int("subtitle_lookup", 1),
			slog.String("subtitle_read", "private-text"), slog.Int("subtitle_cache_ms", -1)}, nil},
		{"transcode.completed", []slog.Attr{slog.Int("ffmpeg_wall_ms", 5), slog.String("subtitle_attempt_id", diagnosticTestID),
			slog.Int("queue_ms", 0), slog.Int("duration_ms", 20)}, []string{"duration_ms"}},
	} {
		r := slog.NewRecord(at, slog.LevelInfo, test.name, 0)
		r.AddAttrs(test.attrs...)
		_, line, err := h.encode(context.Background(), r)
		if err != nil {
			t.Fatal(err)
		}
		got := diagnosticJSON(t, line)
		if len(got) != 4+len(test.kept) {
			t.Fatalf("unexpected diagnostic fields for %s: %v", test.name, got)
		}
		for _, key := range test.kept {
			if _, present := got[key]; !present {
				t.Fatalf("allowed diagnostic field %s was lost", key)
			}
		}
	}
}
