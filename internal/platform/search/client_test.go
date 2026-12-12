package search

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCappedBufferConcurrentTailBounded(t *testing.T) {
	cb := newCappedBuffer(64)

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			msg := fmt.Sprintf("worker-%d-stderr-line\n", id)
			for range 100 {
				_, _ = cb.Write([]byte(msg))
				_ = cb.String()
			}
		}(g)
	}
	wg.Wait()

	if got := len(cb.String()); got > 64 {
		t.Fatalf("cappedBuffer length = %d, want <= 64", got)
	}

	// Single oversized write retains only the trailing max bytes.
	big := strings.Repeat("a", 100) + "TAIL_MARKER_1234"
	if _, err := cb.Write([]byte(big)); err != nil {
		t.Fatalf("Write(big): %v", err)
	}
	s := cb.String()
	if len(s) != 64 || !strings.HasSuffix(s, "TAIL_MARKER_1234") {
		t.Fatalf("cappedBuffer tail = %q (len=%d), want suffix TAIL_MARKER_1234 with len 64", s, len(s))
	}
}

// TestHelperSearchProcess acts as a fake goby-search binary over fd 3 when
// GOBY_TEST_FAKE_SEARCH=1 is set in the environment.
func TestHelperSearchProcess(t *testing.T) {
	if os.Getenv("GOBY_TEST_FAKE_SEARCH") != "1" {
		return
	}
	f := os.NewFile(3, "fd3")
	if f == nil {
		os.Exit(2)
	}
	defer func() { _ = f.Close() }()

	br := bufio.NewReader(f)
	for {
		var hdr [4]byte
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			os.Exit(0)
		}
		n := binary.BigEndian.Uint32(hdr[:])
		payload := make([]byte, n)
		if _, err := io.ReadFull(br, payload); err != nil {
			os.Exit(0)
		}
		var req struct {
			Op  string `json:"op"`
			Seq uint64 `json:"seq"`
		}
		if err := json.Unmarshal(payload, &req); err != nil {
			os.Exit(2)
		}
		if req.Op == "reset" {
			// Simulate abrupt subprocess crash with stderr message.
			_, _ = fmt.Fprintln(os.Stderr, "simulated fatal crash on reset")
			os.Exit(137)
		}
		resp := wireResponse{
			Seq:           req.Seq,
			OK:            true,
			SchemaVersion: SchemaVersion,
			DocCount:      7,
			SegmentCount:  1,
		}
		raw, _ := json.Marshal(resp)
		var outHdr [4]byte
		binary.BigEndian.PutUint32(outHdr[:], uint32(len(raw)))
		_, _ = f.Write(outHdr[:])
		_, _ = f.Write(raw)
		if req.Op == "hello" {
			if marker := os.Getenv("GOBY_TEST_CRASH_AFTER_HELLO_FILE"); marker != "" {
				if mf, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600); err == nil {
					_ = mf.Close()
					os.Exit(137)
				}
			}
		}
		if req.Op == "shutdown" {
			os.Exit(0)
		}
	}
}

func TestClientAutoRestartsAfterCrash(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	wrapper := filepath.Join(t.TempDir(), "fake-goby-search.sh")
	script := fmt.Sprintf("#!/bin/sh\nexec env GOBY_TEST_FAKE_SEARCH=1 %q -test.run=^TestHelperSearchProcess$\n", exe)
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatalf("write wrapper: %v", err)
	}

	var restarts atomic.Int32
	restartedCh := make(chan struct{}, 4)

	client := NewClient(Config{
		BinPath:           wrapper,
		StartupTimeout:    5 * time.Second,
		RestartMinBackoff: 25 * time.Millisecond,
		RestartMaxBackoff: 100 * time.Millisecond,
		HealthyResetAfter: 1 * time.Second,
	})
	client.SetOnRestart(func() {
		restarts.Add(1)
		client.SetReady(true)
		select {
		case restartedCh <- struct{}{}:
		default:
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if err := client.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = client.Close(ctx) }()
	client.SetReady(true)

	// Verify initial healthy RPC.
	st, err := client.Stats(ctx)
	if err != nil || st.DocCount != 7 {
		t.Fatalf("initial Stats = (%+v, %v), want DocCount=7", st, err)
	}

	// Trigger simulated crash inside fake subprocess.
	err = client.Reset(ctx)
	if err == nil {
		t.Fatal("expected error from crashed subprocess")
	}
	if !strings.Contains(err.Error(), "simulated fatal crash") {
		t.Logf("crash error (stderr may flush asynchronously): %v", err)
	}

	// Wait for automatic supervision respawn and OnRestart callback.
	select {
	case <-restartedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Client auto-restart after crash")
	}
	if got := restarts.Load(); got != 1 {
		t.Fatalf("restarts = %d, want 1", got)
	}

	// Verify RPCs succeed again on the respawned subprocess.
	st2, err := client.Stats(ctx)
	if err != nil || st2.DocCount != 7 || !client.Ready() {
		t.Fatalf("post-restart Stats = (%+v, %v, ready=%v), want DocCount=7 ready=true", st2, err, client.Ready())
	}
}

func TestClientAutoRestartsAfterImmediatePostHelloCrash(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	for iter := range 5 {
		t.Run(fmt.Sprintf("iter-%d", iter), func(t *testing.T) {
			tmpDir := t.TempDir()
			marker := filepath.Join(tmpDir, "crashed-once")
			wrapper := filepath.Join(tmpDir, "fake-goby-search-crash-after-hello.sh")
			script := fmt.Sprintf(
				"#!/bin/sh\nexec env GOBY_TEST_FAKE_SEARCH=1 GOBY_TEST_CRASH_AFTER_HELLO_FILE=%q %q -test.run=^TestHelperSearchProcess$\n",
				marker, exe,
			)
			if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
				t.Fatalf("write wrapper: %v", err)
			}

			var restarts atomic.Int32
			restartedCh := make(chan struct{}, 4)

			client := NewClient(Config{
				BinPath:           wrapper,
				StartupTimeout:    5 * time.Second,
				RestartMinBackoff: 10 * time.Millisecond,
				RestartMaxBackoff: 50 * time.Millisecond,
				HealthyResetAfter: 1 * time.Second,
			})
			client.SetOnRestart(func() {
				restarts.Add(1)
				client.SetReady(true)
				select {
				case restartedCh <- struct{}{}:
				default:
				}
			})

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			if err := client.Start(ctx); err != nil {
				t.Fatalf("Start: %v", err)
			}
			defer func() { _ = client.Close(ctx) }()

			// The first child exited immediately after replying to hello, racing with
			// superviseLoop startup. superviseLoop must still observe the crash and respawn.
			select {
			case <-restartedCh:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for superviseLoop to restart child that crashed immediately after hello")
			}
			if got := restarts.Load(); got != 1 {
				t.Fatalf("restarts = %d, want 1", got)
			}

			st, err := client.Stats(ctx)
			if err != nil || st.DocCount != 7 || !client.Ready() {
				t.Fatalf("post-restart Stats = (%+v, %v, ready=%v), want DocCount=7 ready=true", st, err, client.Ready())
			}
		})
	}
}
