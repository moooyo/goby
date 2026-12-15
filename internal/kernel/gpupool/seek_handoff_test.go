package gpupool

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/hwspec"
)

const envWantConcurrentMock = "GO_WANT_GPUPOOL_CONCURRENT_MOCK"

func TestGPUPoolConcurrentMockHelper(t *testing.T) {
	if os.Getenv(envWantConcurrentMock) != "1" {
		return
	}
	os.Exit(runConcurrentMockHelper())
}

func runConcurrentMockHelper() int {
	conn, err := helperwire.OpenInheritedConn()
	if err != nil {
		return 2
	}
	defer conn.Close()

	hello, fds, err := conn.RecvMessage()
	closeFiles(fds)
	if err != nil || hello.Op != helperwire.OpHello {
		return 5
	}
	maxConc := max(1, hello.MaxConcurrentJobs)
	if err := conn.Send(helperwire.Message{
		Op:                helperwire.OpReady,
		PID:               os.Getpid(),
		HWBackend:         "software",
		MaxConcurrentJobs: maxConc,
		SupportedJobs:     []string{helperwire.JobKindProbe, helperwire.JobKindResizeImage},
	}); err != nil {
		return 6
	}

	var wg sync.WaitGroup
	for {
		msg, rxFDs, rerr := conn.RecvMessage()
		if rerr != nil {
			closeFiles(rxFDs)
			wg.Wait()
			return 0
		}
		switch msg.Op {
		case helperwire.OpShutdown:
			closeFiles(rxFDs)
			wg.Wait()
			return 0
		case helperwire.OpPing:
			closeFiles(rxFDs)
			_ = conn.Send(helperwire.Message{Op: helperwire.OpPong})
		case helperwire.OpRun:
			wg.Add(1)
			go func(m helperwire.Message, files []*os.File) {
				defer wg.Done()
				inFD, outFD := mapFDsByRole(m.FDs, files)
				defer closeFiles(files)
				var spec struct {
					JobID   string `json:"job_id"`
					SleepMS int    `json:"sleep_ms"`
				}
				_ = json.Unmarshal(m.Spec, &spec)
				var inData []byte
				if inFD != nil {
					inData, _ = io.ReadAll(inFD)
				}
				if spec.SleepMS > 0 {
					time.Sleep(time.Duration(spec.SleepMS) * time.Millisecond)
				}
				if outFD != nil {
					_, _ = fmt.Fprintf(outFD, "pid=%d job=%s in=%s", os.Getpid(), spec.JobID, string(inData))
					_ = outFD.Close()
				}
				res, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "job_id": spec.JobID})
				_ = conn.Send(helperwire.Message{
					Op:     helperwire.OpDone,
					ID:     m.ID,
					JobID:  spec.JobID,
					Frames: 1,
					Result: res,
				})
			}(msg, rxFDs)
		default:
			closeFiles(rxFDs)
		}
	}
}

func writeConcurrentMockWrapper(t *testing.T) string {
	t.Helper()
	wrapper := filepath.Join(t.TempDir(), "mock-concurrent-cpu.sh")
	script := fmt.Sprintf("#!/bin/sh\n%s=1 exec %q -test.run=^TestGPUPoolConcurrentMockHelper$\n",
		envWantConcurrentMock, os.Args[0])
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatalf("write wrapper: %v", err)
	}
	return wrapper
}

func TestSeekHandoff_PinnedReuseBeatsCompetingWaiter(t *testing.T) {
	t.Setenv(envWantGPUPoolMock, "1")
	t.Setenv(envGPUPoolMockLog, filepath.Join(t.TempDir(), "mock.log"))
	p := New(Config{
		HelperBin:      os.Args[0],
		HelperArgs:     []string{"-test.run=^TestGPUPoolMockHelper$"},
		PoolSize:       1,
		StartupTimeout: 5 * time.Second,
		CancelTimeout:  2 * time.Second,
		AcquireWait:    3 * time.Second,
		CacheDir:       t.TempDir(),
		Hardware:       hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
	})
	if err := p.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = p.Close(context.Background()) }()

	// Start a long-running job for stream "stream-alpha".
	job1Ctx, job1Cancel := context.WithCancel(context.Background())
	job1Started := make(chan struct{})
	job1Done := make(chan error, 1)
	go func() {
		job1Done <- p.RunJob(job1Ctx, helperwire.JobStartPayload{
			JobID:      "cancel-under-bulk-alpha-1",
			StreamKey:  "stream-alpha",
			Mode:       "window_cmaf",
			InputMode:  "demux_stream",
			VideoCodec: "h264",
		}, bytes.NewReader([]byte("in")), func(r io.Reader) (bool, error) {
			var b [1]byte
			_, err := r.Read(b[:])
			if err == nil {
				close(job1Started)
				_, _ = io.Copy(io.Discard, r)
			}
			return false, err
		})
	}()

	select {
	case <-job1Started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for job1 to start")
	}
	firstPID := p.LastHelperPID()
	if firstPID <= 0 {
		t.Fatalf("expected positive firstPID, got %d", firstPID)
	}

	// Queue an unrelated competing waiter on the 1-slot pool.
	competingDone := make(chan error, 1)
	go func() {
		competingDone <- p.RunJob(context.Background(), helperwire.JobStartPayload{
			JobID:      "other-beta",
			StreamKey:  "stream-beta",
			Mode:       "window_cmaf",
			InputMode:  "demux_stream",
			VideoCodec: "h264",
		}, bytes.NewReader([]byte("beta")), func(r io.Reader) (bool, error) {
			_, _ = io.Copy(io.Discard, r)
			return false, nil
		})
	}()
	// Give the competing waiter a moment to enter p.waiters.
	time.Sleep(30 * time.Millisecond)

	// Reserve pinned seek handoff BEFORE canceling job1.
	handoff := p.ReserveSeekHandoff("stream-alpha")
	if handoff == nil {
		t.Fatal("expected non-nil SeekHandoff for active stream-alpha")
	}
	// Duplicate reservation for the same active helper must return nil.
	if dup := p.ReserveSeekHandoff("stream-alpha"); dup != nil {
		dup.Cancel()
		t.Fatal("expected nil duplicate SeekHandoff")
	}

	job1Cancel()
	<-job1Done

	// Replacement job MUST take the exact pinned warm helper directly ahead of
	// the competing waiter without losing its warm session!
	var seekOut bytes.Buffer
	if err := p.RunJobWithArenaPinned(context.Background(), helperwire.JobStartPayload{
		JobID:      "alpha-seek-2",
		StreamKey:  "stream-alpha",
		Mode:       "window_cmaf",
		InputMode:  "demux_stream",
		VideoCodec: "h264",
	}, bytes.NewReader([]byte("seek")), nil, handoff, func(r io.Reader) (bool, error) {
		_, err := io.Copy(&seekOut, r)
		return false, err
	}); err != nil {
		t.Fatalf("RunJobWithArenaPinned: %v", err)
	}
	if p.LastHelperPID() != firstPID {
		t.Fatalf("expected pinned handoff to keep PID %d, got %d", firstPID, p.LastHelperPID())
	}

	// Competing waiter must subsequently complete cleanly once seek job releases.
	select {
	case err := <-competingDone:
		if err != nil {
			t.Fatalf("competing job failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("competing waiter stalled after pinned handoff completed")
	}

	st := p.Stats()
	if st.Busy != 0 || st.WarmReady != 1 {
		t.Fatalf("unexpected final stats: %+v", st)
	}
	if st.SessionHits < 1 {
		t.Fatalf("expected SessionHits >= 1, got %d", st.SessionHits)
	}
}

func TestSeekHandoff_CancelNeverLeaksHelper(t *testing.T) {
	t.Setenv(envWantGPUPoolMock, "1")
	t.Setenv(envGPUPoolMockLog, filepath.Join(t.TempDir(), "mock.log"))
	p := New(Config{
		HelperBin:      os.Args[0],
		HelperArgs:     []string{"-test.run=^TestGPUPoolMockHelper$"},
		PoolSize:       1,
		StartupTimeout: 5 * time.Second,
		CancelTimeout:  2 * time.Second,
		AcquireWait:    2 * time.Second,
		CacheDir:       t.TempDir(),
		Hardware:       hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
	})
	if err := p.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = p.Close(context.Background()) }()

	job1Ctx, job1Cancel := context.WithCancel(context.Background())
	job1Started := make(chan struct{})
	job1Done := make(chan error, 1)
	go func() {
		job1Done <- p.RunJob(job1Ctx, helperwire.JobStartPayload{
			JobID:      "cancel-under-bulk-leak-1",
			StreamKey:  "stream-leak",
			Mode:       "window_cmaf",
			InputMode:  "demux_stream",
			VideoCodec: "h264",
		}, bytes.NewReader([]byte("in")), func(r io.Reader) (bool, error) {
			var b [1]byte
			_, err := r.Read(b[:])
			if err == nil {
				close(job1Started)
				_, _ = io.Copy(io.Discard, r)
			}
			return false, err
		})
	}()
	<-job1Started

	handoff := p.ReserveSeekHandoff("stream-leak")
	if handoff == nil {
		t.Fatal("expected non-nil SeekHandoff")
	}
	// Cancel job1 first so releaseHelper delivers the helper into handoff.ch,
	// THEN cancel the unconsumed handoff -> must return the helper to idleList!
	job1Cancel()
	<-job1Done
	handoff.Cancel()
	// Second Cancel must be an idempotent no-op.
	handoff.Cancel()

	st := p.Stats()
	if st.Busy != 0 || st.WarmReady != 1 {
		t.Fatalf("helper leaked after SeekHandoff.Cancel(): %+v", st)
	}
}

func TestConcurrentStatelessCPUWorker_OverlapsOnSingleProcess(t *testing.T) {
	wrapper := writeConcurrentMockWrapper(t)
	p := New(Config{
		HelperBin:                  wrapper,
		PoolSize:                   1,
		MaxConcurrentJobsPerHelper: 2,
		StartupTimeout:             5 * time.Second,
		CancelTimeout:              2 * time.Second,
		AcquireWait:                3 * time.Second,
		CacheDir:                   t.TempDir(),
		Hardware:                   hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
	})
	if err := p.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = p.Close(context.Background()) }()

	start := time.Now()
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var out bytes.Buffer
			_, err := p.RunJobWithFDs(
				context.Background(),
				helperwire.JobKindResizeImage,
				map[string]any{"job_id": fmt.Sprintf("c-%d", idx), "sleep_ms": 180},
				nil,
				bytes.NewReader([]byte("img")),
				true,
				func(r io.Reader) (bool, error) {
					_, cerr := io.Copy(&out, r)
					return false, cerr
				},
			)
			if err != nil {
				errs <- err
				return
			}
			if !bytes.Contains(out.Bytes(), []byte(fmt.Sprintf("job=c-%d", idx))) {
				errs <- fmt.Errorf("unexpected output %q", out.String())
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent stateless job error: %v", err)
	}
	elapsed := time.Since(start)
	// Two 180ms jobs on a 1-process pool with MaxConcurrentJobsPerHelper=2 must
	// overlap and finish well under sequential 360ms!
	if elapsed >= 340*time.Millisecond {
		t.Fatalf("expected overlapping execution (<340ms), took %s", elapsed)
	}
	st := p.Stats()
	if st.HelperProcesses != 1 || st.Busy != 0 || st.WarmReady != 1 {
		t.Fatalf("unexpected pool stats after concurrent burst: %+v", st)
	}
}
