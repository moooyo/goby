//go:build linux

package transcode

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDirEventWatcherAtomicRenameTriggersPromptly(t *testing.T) {
	base := t.TempDir()
	watchDir := filepath.Join(base, "out")
	stagingDir := filepath.Join(base, "staging")
	if err := os.Mkdir(watchDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(stagingDir, 0700); err != nil {
		t.Fatal(err)
	}

	w := newDirEventWatcher(watchDir)
	if w == nil {
		t.Fatal("expected inotify watcher to initialize on temp directory")
	}
	defer w.Close()

	// Stage the temporary file outside watchDir so only the atomic rename into
	// watchDir (IN_MOVED_TO) can trigger an event.
	tmpPath := filepath.Join(stagingDir, "seg0.m4s.tmp")
	if err := os.WriteFile(tmpPath, []byte("segment-payload"), 0600); err != nil {
		t.Fatal(err)
	}

	select {
	case <-w.Events():
		t.Fatal("unexpected event before atomic rename")
	default:
	}

	start := time.Now()
	if err := os.Rename(tmpPath, filepath.Join(watchDir, "seg0.m4s")); err != nil {
		t.Fatal(err)
	}

	select {
	case <-w.Events():
		if elapsed := time.Since(start); elapsed >= 50*time.Millisecond {
			t.Fatalf("atomic rename wakeup took %v, expected < 50ms", elapsed)
		}
	case <-time.After(50 * time.Millisecond):
		t.Fatal("timed out waiting for atomic rename event within 50ms")
	}
}

func TestDirEventWatcherCloseWriteTriggersPromptly(t *testing.T) {
	watchDir := t.TempDir()
	target := filepath.Join(watchDir, "segment-000000.ts.tmp")
	if err := os.WriteFile(target, []byte("init"), 0600); err != nil {
		t.Fatal(err)
	}

	w := newDirEventWatcher(watchDir)
	if w == nil {
		t.Fatal("expected inotify watcher to initialize on temp directory")
	}
	defer w.Close()

	f, err := os.OpenFile(target, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("-more")); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}

	start := time.Now()
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	select {
	case <-w.Events():
		if elapsed := time.Since(start); elapsed >= 50*time.Millisecond {
			t.Fatalf("close-write wakeup took %v, expected < 50ms", elapsed)
		}
	case <-time.After(50 * time.Millisecond):
		t.Fatal("timed out waiting for close-write event within 50ms")
	}
}

func TestDirEventWatcherBurstCoalescesWithoutBlockingOrLeak(t *testing.T) {
	base := t.TempDir()
	watchDir := filepath.Join(base, "out")
	stagingDir := filepath.Join(base, "staging")
	if err := os.Mkdir(watchDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(stagingDir, 0700); err != nil {
		t.Fatal(err)
	}

	w := newDirEventWatcher(watchDir)
	if w == nil {
		t.Fatal("expected inotify watcher to initialize on temp directory")
	}

	const burstCount = 64
	for i := range burstCount {
		src := filepath.Join(stagingDir, fmt.Sprintf("seg%d.m4s.tmp", i))
		dst := filepath.Join(watchDir, fmt.Sprintf("seg%d.m4s", i))
		if err := os.WriteFile(src, []byte("data"), 0600); err != nil {
			w.Close()
			t.Fatal(err)
		}
		if err := os.Rename(src, dst); err != nil {
			w.Close()
			t.Fatal(err)
		}
	}

	// Receive the coalesced wakeup after the entire burst completes.
	select {
	case <-w.Events():
	case <-time.After(50 * time.Millisecond):
		w.Close()
		t.Fatal("timed out waiting for coalesced burst event")
	}

	// Drain any single trailing coalesced signal that arrived during consumption.
	select {
	case <-w.Events():
	default:
	}

	// Verify the watcher remains responsive after coalescing the burst.
	finalSrc := filepath.Join(stagingDir, "final.m4s.tmp")
	if err := os.WriteFile(finalSrc, []byte("final"), 0600); err != nil {
		w.Close()
		t.Fatal(err)
	}
	if err := os.Rename(finalSrc, filepath.Join(watchDir, "final.m4s")); err != nil {
		w.Close()
		t.Fatal(err)
	}
	select {
	case <-w.Events():
	case <-time.After(50 * time.Millisecond):
		w.Close()
		t.Fatal("watcher stopped delivering events after burst")
	}

	closeDone := make(chan struct{})
	go func() {
		w.Close()
		close(closeDone)
	}()
	select {
	case <-closeDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Close blocked after burst")
	}
}

func TestDirEventWatcherCloseTerminatesGoroutineAndClosesFDs(t *testing.T) {
	watchDir := t.TempDir()
	w := newDirEventWatcher(watchDir)
	if w == nil {
		t.Fatal("expected inotify watcher to initialize on temp directory")
	}

	trackedFDs := map[string]struct {
		fd     int
		target string
	}{
		"inotify":   {fd: w.fd},
		"wakeRead":  {fd: w.wakeRead},
		"wakeWrite": {fd: w.wakeWrite},
	}
	for name, entry := range trackedFDs {
		target, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(entry.fd))
		if err != nil {
			w.Close()
			t.Fatalf("readlink %s fd %d while open: %v", name, entry.fd, err)
		}
		entry.target = target
		trackedFDs[name] = entry
	}
	if !strings.Contains(trackedFDs["inotify"].target, "inotify") {
		w.Close()
		t.Fatalf("unexpected inotify fd target: %q", trackedFDs["inotify"].target)
	}

	start := time.Now()
	w.Close()
	if elapsed := time.Since(start); elapsed >= 100*time.Millisecond {
		t.Fatalf("Close took %v, expected prompt wakeup via pipe", elapsed)
	}
	// Second Close must be a safe no-op.
	w.Close()

	select {
	case <-w.done:
	default:
		t.Fatal("watcher goroutine did not terminate before Close returned")
	}

	for name, entry := range trackedFDs {
		afterTarget, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(entry.fd))
		if err == nil && afterTarget == entry.target {
			t.Fatalf("%s fd %d (%s) remained open after Close", name, entry.fd, entry.target)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected readlink error for closed %s fd %d: %v", name, entry.fd, err)
		}
	}
}

func TestDirEventWatcherFallbackAndNilReceiver(t *testing.T) {
	if w := newDirEventWatcher(""); w != nil {
		w.Close()
		t.Fatal("expected nil watcher for empty directory")
	}
	missing := filepath.Join(t.TempDir(), "missing")
	w := newDirEventWatcher(missing)
	if w != nil {
		w.Close()
		t.Fatal("expected nil watcher for nonexistent directory")
	}
	if w.Events() != nil {
		t.Fatal("nil watcher must return nil Events channel")
	}
	w.Close()
}

func TestPublishTickerIntervalAndContextPropagation(t *testing.T) {
	if got := publishTickerInterval(0, true); got != 250*time.Millisecond {
		t.Fatalf("default with watcher = %v, want 250ms", got)
	}
	if got := publishTickerInterval(0, false); got != 25*time.Millisecond {
		t.Fatalf("default without watcher = %v, want 25ms", got)
	}
	if got := publishTickerInterval(10*time.Millisecond, true); got != 10*time.Millisecond {
		t.Fatalf("custom with watcher = %v, want 10ms", got)
	}
	if got := publishTickerInterval(10*time.Millisecond, false); got != 10*time.Millisecond {
		t.Fatalf("custom without watcher = %v, want 10ms", got)
	}
	if got := publishPollIntervalFromContext(context.Background()); got != 0 {
		t.Fatalf("empty context interval = %v, want 0", got)
	}
	if got := publishPollIntervalFromContext(withPublishPollInterval(context.Background(), 0)); got != 0 {
		t.Fatalf("zero interval = %v, want 0", got)
	}
	if got := publishPollIntervalFromContext(withPublishPollInterval(context.Background(), 15*time.Millisecond)); got != 15*time.Millisecond {
		t.Fatalf("propagated interval = %v, want 15ms", got)
	}
}
