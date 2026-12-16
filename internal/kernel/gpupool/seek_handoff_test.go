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
const envWantSeekMock = "GO_WANT_GPUPOOL_SEEK_MOCK"

func TestGPUPoolSeekMockHelper(t *testing.T) {
	if os.Getenv(envWantSeekMock) != "1" {
		return
	}
	os.Exit(runSeekMockHelper())
}

func runSeekMockHelper() int {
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
	if err := conn.Send(helperwire.Message{
		Op:                helperwire.OpReady,
		PID:               os.Getpid(),
		HWBackend:         "software",
		MaxConcurrentJobs: 1,
		SupportedJobs:     []string{helperwire.JobKindTranscode},
	}); err != nil {
		return 6
	}

	type seekEvent struct {
		id   uint64
		spec helperwire.SeekSpec
		fd   *os.File
	}
	var (
		mu       sync.Mutex
		activeID uint64
		seekCh   chan seekEvent
		wg       sync.WaitGroup
	)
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
			ch := make(chan seekEvent, 4)
			mu.Lock()
			activeID = msg.ID
			seekCh = ch
			mu.Unlock()
			wg.Add(1)
			go func(m helperwire.Message, files []*os.File, ch chan seekEvent) {
				defer wg.Done()
				_, outFD := mapFDsByRole(m.FDs, files)
				defer closeFiles(files)
				var spec helperwire.JobStartPayload
				_ = json.Unmarshal(m.Spec, &spec)
				if outFD != nil {
					_, _ = fmt.Fprintf(outFD, "started:%d\n", m.ID)
				}
				ev := <-ch
				var arenaAck string
				if ev.fd != nil {
					_, _ = ev.fd.Write([]byte("ARENA-SEEK-OK"))
					_ = ev.fd.Close()
					arenaAck = "arena=yes"
				} else {
					arenaAck = "arena=no"
				}
				if outFD != nil {
					_, _ = fmt.Fprintf(outFD, "seek:id=%d:start_ms=%d:start_seg=%d:count=%d:epoch=%d:anchor=%d:grid=%d:%s\n",
						ev.id, ev.spec.StartMS, ev.spec.StartSeg, ev.spec.SegmentCount, ev.spec.SeekEpoch, ev.spec.SeekAnchorMS, ev.spec.SegmentGridMS, arenaAck)
					_ = outFD.Close()
				}
				mu.Lock()
				if activeID == m.ID {
					activeID = 0
					seekCh = nil
				}
				mu.Unlock()
				_ = conn.Send(helperwire.Message{
					Op:     helperwire.OpDone,
					ID:     m.ID,
					JobID:  spec.JobID,
					Frames: 10,
				})
			}(msg, rxFDs, ch)
		case helperwire.OpSeek:
			var spec helperwire.SeekSpec
			_ = json.Unmarshal(msg.Spec, &spec)
			var arenaFD *os.File
			for i, role := range msg.FDs {
				if i < len(rxFDs) && role == helperwire.FDRoleArena {
					arenaFD = rxFDs[i]
				} else if i < len(rxFDs) && rxFDs[i] != nil {
					_ = rxFDs[i].Close()
				}
			}
			mu.Lock()
			ch := seekCh
			cur := activeID
			mu.Unlock()
			if ch != nil && (msg.ID == 0 || msg.ID == cur) {
				ch <- seekEvent{id: msg.ID, spec: spec, fd: arenaFD}
			} else if arenaFD != nil {
				_ = arenaFD.Close()
			}
		default:
			closeFiles(rxFDs)
		}
	}
}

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

func TestHandle_PinnedReuseBeatsCompetingWaiter(t *testing.T) {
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

	handle, err := p.Checkout(context.Background(), "stream-alpha")
	if err != nil {
		t.Fatalf("Checkout: %v", err)
	}
	defer handle.Release()
	firstPID := handle.PID()
	if firstPID <= 0 {
		t.Fatalf("expected positive firstPID, got %d", firstPID)
	}

	// Start a long-running job for stream "stream-alpha" directly on the checked-out Handle.
	job1Ctx, job1Cancel := context.WithCancel(context.Background())
	job1Started := make(chan struct{})
	job1Done := make(chan error, 1)
	go func() {
		job1Done <- handle.RunTranscode(job1Ctx, helperwire.JobStartPayload{
			JobID:      "cancel-under-bulk-alpha-1",
			StreamKey:  "stream-alpha",
			Mode:       "window_cmaf",
			InputMode:  "demux_stream",
			VideoCodec: "h264",
		}, bytes.NewReader([]byte("in")), nil, func(r io.Reader) (bool, error) {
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
	for p.waiting.Load() < 1 {
		time.Sleep(time.Millisecond)
	}

	// Cancel job1 and immediately issue the seek job on the SAME checked-out Handle
	// without releasing it back to the pool or racing competing waiters.
	job1Cancel()
	<-job1Done
	if !handle.Alive() {
		t.Fatal("expected Handle to remain Alive after clean OpCancel")
	}

	var seekOut bytes.Buffer
	if err := handle.RunTranscode(context.Background(), helperwire.JobStartPayload{
		JobID:      "alpha-seek-2",
		StreamKey:  "stream-alpha",
		Mode:       "window_cmaf",
		InputMode:  "demux_stream",
		VideoCodec: "h264",
	}, bytes.NewReader([]byte("seek")), nil, func(r io.Reader) (bool, error) {
		_, err := io.Copy(&seekOut, r)
		return false, err
	}); err != nil {
		t.Fatalf("handle.RunTranscode(seek): %v", err)
	}
	if p.LastHelperPID() != firstPID {
		t.Fatalf("expected pinned handle reuse to keep PID %d, got %d", firstPID, p.LastHelperPID())
	}

	handle.Release()

	// Competing waiter must subsequently complete cleanly once handle is released.
	select {
	case err := <-competingDone:
		if err != nil {
			t.Fatalf("competing job failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("competing waiter stalled after handle release")
	}

	st := p.Stats()
	if st.Busy != 0 || st.WarmReady != 1 {
		t.Fatalf("unexpected final stats: %+v", st)
	}
	if st.SessionHits < 1 {
		t.Fatalf("expected SessionHits >= 1, got %d", st.SessionHits)
	}
}

func TestHandle_ReleaseIdempotentNeverLeaksHelper(t *testing.T) {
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

	handle, err := p.Checkout(context.Background(), "stream-leak")
	if err != nil {
		t.Fatalf("Checkout: %v", err)
	}
	job1Ctx, job1Cancel := context.WithCancel(context.Background())
	job1Started := make(chan struct{})
	job1Done := make(chan error, 1)
	go func() {
		job1Done <- handle.RunTranscode(job1Ctx, helperwire.JobStartPayload{
			JobID:      "cancel-under-bulk-leak-1",
			StreamKey:  "stream-leak",
			Mode:       "window_cmaf",
			InputMode:  "demux_stream",
			VideoCodec: "h264",
		}, bytes.NewReader([]byte("in")), nil, func(r io.Reader) (bool, error) {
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

	job1Cancel()
	<-job1Done
	handle.Release()
	// Second Release must be an idempotent no-op.
	handle.Release()

	st := p.Stats()
	if st.Busy != 0 || st.WarmReady != 1 {
		t.Fatalf("helper leaked after Handle.Release(): %+v", st)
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

func TestHandle_SendSeekWireFramingAndArenaDelivery(t *testing.T) {
	t.Setenv(envWantSeekMock, "1")
	p := New(Config{
		HelperBin:      os.Args[0],
		HelperArgs:     []string{"-test.run=^TestGPUPoolSeekMockHelper$"},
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

	handle, err := p.Checkout(context.Background(), "stream-opseek")
	if err != nil {
		t.Fatalf("Checkout: %v", err)
	}
	defer handle.Release()

	// SendSeek with jobID == 0 when idle must return ErrHelperUnavailable.
	if err := handle.SendSeek(0, helperwire.SeekSpec{StartMS: 4000, StartSeg: 1, SeekEpoch: 1}, nil); err == nil {
		t.Fatal("expected SendSeek on idle handle to fail")
	}

	arenaFile, err := os.CreateTemp(t.TempDir(), "opseek-arena-*")
	if err != nil {
		t.Fatalf("CreateTemp arena: %v", err)
	}
	defer arenaFile.Close()

	started := make(chan struct{})
	var outBuf bytes.Buffer
	jobDone := make(chan error, 1)
	go func() {
		jobDone <- handle.RunTranscode(context.Background(), helperwire.JobStartPayload{
			JobID:      "opseek-live-1",
			StreamKey:  "stream-opseek",
			Mode:       "window_cmaf",
			InputMode:  "local_file",
			VideoCodec: "h264",
		}, nil, nil, func(r io.Reader) (bool, error) {
			buf := make([]byte, 256)
			n, rerr := r.Read(buf)
			if n > 0 {
				outBuf.Write(buf[:n])
				close(started)
			}
			if rerr != nil && rerr != io.EOF {
				return false, rerr
			}
			_, cerr := io.Copy(&outBuf, r)
			return false, cerr
		})
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for live job to start")
	}

	activeID := handle.ActiveJobID()
	if activeID == 0 {
		t.Fatal("expected non-zero ActiveJobID while job is running")
	}

	seekSpec := helperwire.SeekSpec{
		StartMS:         12000,
		StartSeg:        3,
		SegmentCount:    4,
		SeekEpoch:       2,
		SeekAnchorMS:    12000,
		TotalDurationMS: 60000,
		SegmentGridMS:   4000,
	}
	if err := handle.SendSeek(0, seekSpec, arenaFile); err != nil {
		t.Fatalf("SendSeek: %v", err)
	}

	select {
	case err := <-jobDone:
		if err != nil {
			t.Fatalf("RunTranscode after SendSeek failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for live job completion after SendSeek")
	}

	wantLine := fmt.Sprintf("seek:id=%d:start_ms=12000:start_seg=3:count=4:epoch=2:anchor=12000:grid=4000:arena=yes", activeID)
	if !bytes.Contains(outBuf.Bytes(), []byte(wantLine)) {
		t.Fatalf("mock helper output = %q, want substring %q", outBuf.String(), wantLine)
	}
	arenaBytes, err := os.ReadFile(arenaFile.Name())
	if err != nil {
		t.Fatalf("ReadFile arena: %v", err)
	}
	if string(arenaBytes) != "ARENA-SEEK-OK" {
		t.Fatalf("arena content = %q, want ARENA-SEEK-OK", string(arenaBytes))
	}
	if !handle.Alive() {
		t.Fatal("expected Handle to remain Alive after in-band SendSeek")
	}
	if handle.ActiveJobID() != 0 {
		t.Fatalf("expected ActiveJobID == 0 after job exit, got %d", handle.ActiveJobID())
	}
}
