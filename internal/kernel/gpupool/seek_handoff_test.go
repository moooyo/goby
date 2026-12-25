package gpupool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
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

func TestPoolDefaultMaxJobsPerHelperIs4096(t *testing.T) {
	if DefaultMaxJobsPerHelper != 4096 {
		t.Fatalf("DefaultMaxJobsPerHelper = %d, want 4096", DefaultMaxJobsPerHelper)
	}
	pDefault := New(Config{CacheDir: t.TempDir()})
	if pDefault.cfg.MaxJobsPerHelper != 4096 {
		t.Fatalf("default cfg.MaxJobsPerHelper = %d, want 4096", pDefault.cfg.MaxJobsPerHelper)
	}
	pOverride := New(Config{MaxJobsPerHelper: 2, CacheDir: t.TempDir()})
	if pOverride.cfg.MaxJobsPerHelper != 2 {
		t.Fatalf("override cfg.MaxJobsPerHelper = %d, want 2", pOverride.cfg.MaxJobsPerHelper)
	}
}

func TestExtractJobMetaFromSpecPopulatesOuterEnvelope(t *testing.T) {
	jid, sk := extractJobMetaFromSpec(helperwire.JobStartPayload{
		JobID:     " tc-1 ",
		StreamKey: " a1:r1:h264:video ",
	})
	if jid != "tc-1" || sk != "a1:r1:h264:video" {
		t.Fatalf("JobStartPayload meta = (%q, %q), want (tc-1, a1:r1:h264:video)", jid, sk)
	}
	jid, sk = extractJobMetaFromSpec(helperwire.RemuxSegmentSpec{JobID: "remux-seg-7"})
	if jid != "remux-seg-7" || sk != "" {
		t.Fatalf("RemuxSegmentSpec meta = (%q, %q), want (remux-seg-7, \"\")", jid, sk)
	}
	jid, sk = extractJobMetaFromSpec(&helperwire.ProbeSpec{JobID: "probe-9"})
	if jid != "probe-9" || sk != "" {
		t.Fatalf("*ProbeSpec meta = (%q, %q), want (probe-9, \"\")", jid, sk)
	}
	jid, sk = extractJobMetaFromSpec((*helperwire.ProbeSpec)(nil))
	if jid != "" || sk != "" {
		t.Fatalf("nil *ProbeSpec meta = (%q, %q), want empty", jid, sk)
	}
	jid, sk = extractJobMetaFromSpec(map[string]any{"job_id": "map-j", "stream_key": "map-s"})
	if jid != "map-j" || sk != "map-s" {
		t.Fatalf("map meta = (%q, %q), want (map-j, map-s)", jid, sk)
	}
}

// TestPoolCheckoutReplacesRetiredAndDeadHelpersWithoutSpuriousErrPoolBusy
// verifies under -race that slot-holding callers calling Checkout immediately
// after helper retirement (MaxJobsPerHelper) or unexpected idle helper death
// never hit spurious transient ErrPoolBusy or ErrHelperUnavailable, even with
// a very short AcquireWait.
func TestPoolCheckoutReplacesRetiredAndDeadHelpersWithoutSpuriousErrPoolBusy(t *testing.T) {
	t.Run("retire_right_before_checkout_elastic_and_fixed", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			minWarmProcs int
			idleReap     time.Duration
		}{
			{name: "fixed_min_warm", minWarmProcs: 2, idleReap: 0},
			{name: "elastic_min_warm_1", minWarmProcs: 1, idleReap: 5 * time.Minute},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv(envWantGPUPoolMock, "1")
				t.Setenv(envGPUPoolMockLog, filepath.Join(t.TempDir(), "retire-checkout.log"))

				p := New(Config{
					HelperBin:          os.Args[0],
					HelperArgs:         []string{"-test.run=^TestGPUPoolMockHelper$", "--"},
					PoolSize:           2,
					MinWarmProcs:       tc.minWarmProcs,
					IdleReapTimeout:    tc.idleReap,
					MaxJobsPerHelper:   1, // retire immediately on every Release
					StartupTimeout:     5 * time.Second,
					CancelTimeout:      2 * time.Second,
					AcquireWait:        15 * time.Millisecond, // deliberately shorter than process spawn
					RespawnBaseBackoff: 5 * time.Millisecond,
					RespawnMaxBackoff:  25 * time.Millisecond,
					CacheDir:           t.TempDir(),
					Hardware:           hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
				})
				if err := p.Start(context.Background()); err != nil {
					t.Fatalf("Start: %v", err)
				}
				defer func() { _ = p.Close(context.Background()) }()

				// Two concurrent slot-holding workers matching PoolSize=2: each job
				// retires its helper upon Release right before the next Checkout.
				const rounds = 4
				var wg sync.WaitGroup
				errCh := make(chan error, 2*rounds)
				for slot := range 2 {
					wg.Add(1)
					go func(slotID int) {
						defer wg.Done()
						for r := range rounds {
							streamKey := fmt.Sprintf("slot-%d-round-%d", slotID, r)
							h, err := p.Checkout(context.Background(), streamKey)
							if err != nil {
								errCh <- fmt.Errorf("slot %d round %d Checkout: %w", slotID, r, err)
								return
							}
							var out bytes.Buffer
							runErr := h.RunTranscode(context.Background(), helperwire.JobStartPayload{
								JobID:      fmt.Sprintf("ok-s%d-r%d", slotID, r),
								StreamKey:  streamKey,
								Mode:       "window_cmaf",
								InputMode:  "local_file",
								VideoCodec: "h264",
							}, nil, nil, func(rd io.Reader) (bool, error) {
								_, cerr := io.Copy(&out, rd)
								return false, cerr
							})
							h.Release()
							if runErr != nil {
								errCh <- fmt.Errorf("slot %d round %d RunTranscode: %w", slotID, r, runErr)
								return
							}
							if out.Len() == 0 {
								errCh <- fmt.Errorf("slot %d round %d empty output", slotID, r)
								return
							}
						}
					}(slot)
				}
				wg.Wait()
				close(errCh)
				for err := range errCh {
					if errors.Is(err, ErrPoolBusy) {
						t.Fatalf("spurious ErrPoolBusy during helper retirement: %v", err)
					}
					t.Fatalf("unexpected error during retirement checkout: %v", err)
				}
			})
		}
	})

	t.Run("dead_idle_helper_replaced_synchronously_in_checkout", func(t *testing.T) {
		t.Setenv(envWantGPUPoolMock, "1")
		t.Setenv(envGPUPoolMockLog, filepath.Join(t.TempDir(), "dead-idle-checkout.log"))

		p := New(Config{
			HelperBin:        os.Args[0],
			HelperArgs:       []string{"-test.run=^TestGPUPoolMockHelper$", "--"},
			PoolSize:         1,
			MaxJobsPerHelper: 16,
			StartupTimeout:   5 * time.Second,
			CancelTimeout:    2 * time.Second,
			AcquireWait:      15 * time.Millisecond,
			CacheDir:         t.TempDir(),
			Hardware:         hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
		})
		if err := p.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer func() { _ = p.Close(context.Background()) }()

		pids := p.ActiveHelperPIDs()
		if len(pids) != 1 {
			t.Fatalf("expected 1 initial helper, got %v", pids)
		}
		deadPID := pids[0]

		// Kill the idle helper behind the pool's back and wait for its waitDone to close.
		if err := syscall.Kill(deadPID, syscall.SIGKILL); err != nil {
			t.Fatalf("SIGKILL idle helper %d: %v", deadPID, err)
		}
		snap := p.snapshotHelpers()
		if len(snap) != 1 {
			t.Fatalf("expected 1 helper in snapshot, got %d", len(snap))
		}
		select {
		case <-snap[0].waitDone:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for killed helper %d waitDone", deadPID)
		}

		// Checkout must synchronously retire the dead idle helper, spawn a fresh
		// replacement PID, and return a live Handle with zero ErrPoolBusy / ErrHelperUnavailable.
		h, err := p.Checkout(context.Background(), "after-dead-idle")
		if err != nil {
			t.Fatalf("Checkout after idle helper death failed: %v", err)
		}
		defer h.Release()
		if h.PID() == 0 || h.PID() == deadPID {
			t.Fatalf("expected fresh replacement helper PID != %d, got %d", deadPID, h.PID())
		}
		var out bytes.Buffer
		if err := h.RunTranscode(context.Background(), helperwire.JobStartPayload{
			JobID:      "ok-after-dead-idle",
			StreamKey:  "after-dead-idle",
			Mode:       "window_cmaf",
			InputMode:  "local_file",
			VideoCodec: "h264",
		}, nil, nil, func(rd io.Reader) (bool, error) {
			_, cerr := io.Copy(&out, rd)
			return false, cerr
		}); err != nil {
			t.Fatalf("RunTranscode on synchronously replaced helper failed: %v", err)
		}
		if out.Len() == 0 {
			t.Fatal("expected non-empty output from replacement helper")
		}
	})
}

func TestKeyedSpecExtractionAndMarshaling(t *testing.T) {
	inner := helperwire.BuildIndexSpec{JobID: "remux-idx-42", InputMode: "fd", GridMS: 4000}
	ks := KeyedSpec{Spec: inner, StreamKey: "asset:42:r3"}

	jid, sk := extractJobMetaFromSpec(ks)
	if jid != "remux-idx-42" || sk != "asset:42:r3" {
		t.Fatalf("extractJobMetaFromSpec(KeyedSpec) = (%q, %q), want (remux-idx-42, asset:42:r3)", jid, sk)
	}
	raw, err := marshalJobSpec(ks)
	if err != nil {
		t.Fatalf("marshalJobSpec(KeyedSpec): %v", err)
	}
	wantRaw, _ := json.Marshal(inner)
	if !bytes.Equal(raw, wantRaw) {
		t.Fatalf("marshalJobSpec(KeyedSpec) = %s, want %s", raw, wantRaw)
	}
}

func TestStatelessStreamKeyAffinityAndLeastLoadedFallback(t *testing.T) {
	p := New(Config{PoolSize: 3, MaxConcurrentJobsPerHelper: 2, CacheDir: t.TempDir()})
	h1 := &warmHelper{pid: 1001, maxSlots: 2}
	h2 := &warmHelper{pid: 1002, maxSlots: 2}
	h3 := &warmHelper{pid: 1003, maxSlots: 2}

	p.idleMu.Lock()
	for _, h := range []*warmHelper{h1, h2, h3} {
		p.addLiveHelperLocked(h)
		p.pushIdleLocked(h)
	}

	lease := slotLease{lane: helperwire.LaneInteractive, stateful: false}
	const key = "asset:777:r1"

	// First pick for key selects the consistent-hashed preferred worker.
	first, ok := p.popIdleLocked(lease, key)
	if !ok || first == nil {
		p.idleMu.Unlock()
		t.Fatal("expected first popIdleLocked to succeed")
	}

	// Second concurrent pick for the same key MUST still hit the same preferred
	// worker even though the other two workers have statelessInFlight == 0,
	// because preferred still has capacity (1 < 2).
	second, ok := p.popIdleLocked(lease, key)
	if !ok || second != first {
		p.idleMu.Unlock()
		t.Fatalf("second pick = %v (pid=%d), want same preferred worker pid=%d", second, second.pid, first.pid)
	}

	// Preferred worker is now saturated (2/2) and removed from idleList.
	// Bump load on one of the remaining two workers so the other is strictly least-loaded.
	var busyOther, idleOther *warmHelper
	for _, h := range []*warmHelper{h1, h2, h3} {
		if h == first {
			continue
		}
		if busyOther == nil {
			busyOther = h
			h.stateMu.Lock()
			h.claimSlotLocked(false)
			h.stateMu.Unlock()
		} else {
			idleOther = h
		}
	}

	third, ok := p.popIdleLocked(lease, key)
	p.idleMu.Unlock()
	if !ok || third != idleOther {
		t.Fatalf("saturated fallback pick = %v, want least-loaded worker pid=%d (busyOther pid=%d)", third, idleOther.pid, busyOther.pid)
	}
}

func TestResolveArenaResultInlineAndArenaBytes(t *testing.T) {
	// 1. Inline JSON result passes through untouched without reading arenaFile.
	inline := json.RawMessage(`{"container":"mkv","duration_ms":12000,"video_stream_index":0}`)
	gotInline, err := resolveArenaResult(inline, nil)
	if err != nil {
		t.Fatalf("resolveArenaResult(inline): %v", err)
	}
	if !bytes.Equal(gotInline, inline) {
		t.Fatalf("inline result mismatch: got %s, want %s", gotInline, inline)
	}

	// 2. Arena-backed > 1 MiB JSON result decoded via {"arena_bytes": N}.
	arenaFile, err := os.CreateTemp(t.TempDir(), "build-index-arena-*")
	if err != nil {
		t.Fatalf("CreateTemp: %v", err)
	}
	defer func() { _ = arenaFile.Close() }()

	// Construct a > 1 MiB valid BuildIndexResult JSON payload.
	bigIdx := helperwire.BuildIndexResult{
		Container:        "mkv",
		DurationMS:       7_200_000,
		VideoStreamIndex: 0,
		Keyframes:        make([]helperwire.IndexKeyframe, 20_000),
	}
	for i := range bigIdx.Keyframes {
		bigIdx.Keyframes[i] = helperwire.IndexKeyframe{
			SampleIndex: i * 24,
			PTS:         int64(i) * 1000,
			DTS:         int64(i) * 1000,
			TimeMS:      int64(i) * 1000,
			Offset:      int64(i) * 65536,
		}
	}
	bigJSON, err := json.Marshal(bigIdx)
	if err != nil {
		t.Fatalf("json.Marshal(bigIdx): %v", err)
	}
	if len(bigJSON) <= 1<<20 {
		t.Fatalf("expected test payload > 1 MiB, got %d bytes", len(bigJSON))
	}
	if _, err := arenaFile.WriteAt(bigJSON, 0); err != nil {
		t.Fatalf("arenaFile.WriteAt: %v", err)
	}

	envelope := json.RawMessage(fmt.Sprintf(`{"arena_bytes":%d}`, len(bigJSON)))
	gotArena, err := resolveArenaResult(envelope, arenaFile)
	if err != nil {
		t.Fatalf("resolveArenaResult(arena_bytes): %v", err)
	}
	var decoded helperwire.BuildIndexResult
	if err := json.Unmarshal(gotArena, &decoded); err != nil {
		t.Fatalf("json.Unmarshal(decoded): %v", err)
	}
	if decoded.Container != "mkv" || decoded.DurationMS != 7_200_000 || len(decoded.Keyframes) != 20_000 {
		t.Fatalf("decoded arena BuildIndexResult mismatch: container=%q dur=%d kfs=%d", decoded.Container, decoded.DurationMS, len(decoded.Keyframes))
	}
}

func TestStatelessBoundedLoadAffinitySpreadsHotAssetAndRetireRemovesLiveHelpers(t *testing.T) {
	t.Run("bounded_load_spreads_hot_asset_across_siblings", func(t *testing.T) {
		p := New(Config{PoolSize: 3, MaxConcurrentJobsPerHelper: 8, CacheDir: t.TempDir()})
		h1 := &warmHelper{pid: 2001, maxSlots: 8}
		h2 := &warmHelper{pid: 2002, maxSlots: 8}
		h3 := &warmHelper{pid: 2003, maxSlots: 8}

		p.idleMu.Lock()
		for _, h := range []*warmHelper{h1, h2, h3} {
			p.addLiveHelperLocked(h)
			p.pushIdleLocked(h)
		}

		lease := slotLease{lane: helperwire.LaneInteractive, stateful: false}
		const hotKey = "asset:999:r1"

		picks := make([]*warmHelper, 0, 9)
		for range 9 {
			h, ok := p.popIdleLocked(lease, hotKey)
			if !ok || h == nil {
				p.idleMu.Unlock()
				t.Fatalf("popIdleLocked failed after %d picks", len(picks))
			}
			picks = append(picks, h)
		}
		p.idleMu.Unlock()

		// First two picks keep affinity on the preferred worker (0 <= 0+1, 1 <= 0+1),
		// and the 3rd spills to a sibling rather than piling 8/8 onto one worker.
		if picks[0] != picks[1] {
			t.Fatalf("expected first two picks to share preferred worker, got pids %d and %d", picks[0].pid, picks[1].pid)
		}
		if picks[2] == picks[0] {
			t.Fatalf("expected 3rd hot-asset pick to spill to sibling worker, stayed on pid %d", picks[0].pid)
		}
		counts := map[int]int{}
		for _, h := range picks {
			counts[h.pid]++
		}
		for _, h := range []*warmHelper{h1, h2, h3} {
			if counts[h.pid] < 2 || counts[h.pid] > 4 {
				t.Fatalf("uneven bounded-load distribution across 9 hot-asset picks: %v", counts)
			}
		}
	})

	t.Run("retire_dead_and_reap_idle_remove_from_liveHelpers_under_idleMu", func(t *testing.T) {
		p := New(Config{
			PoolSize:        2,
			MinWarmProcs:    0,
			IdleReapTimeout: 50 * time.Millisecond,
			CacheDir:        t.TempDir(),
		})
		deadCh := make(chan struct{})
		close(deadCh)
		hDead := &warmHelper{
			pid:      3001,
			maxSlots: 4,
			stopRead: make(chan struct{}),
			waitDone: deadCh,
			procCancel: func() {},
		}
		hDead.claimSlotLocked(false)
		hDead.killOnce.Do(func() {}) // no OS process to kill in unit test

		reapDone := make(chan struct{})
		close(reapDone)
		hIdle := &warmHelper{
			pid:        3002,
			maxSlots:   4,
			lastUsedAt: time.Now().Add(-time.Minute),
			stopRead:   make(chan struct{}),
			waitDone:   reapDone,
			procCancel: func() {},
		}
		hIdle.stopOnce.Do(func() {})
		hIdle.killOnce.Do(func() {})

		p.mu.Lock()
		p.allHelpers[hDead] = struct{}{}
		p.allHelpers[hIdle] = struct{}{}
		p.mu.Unlock()
		p.busy.Add(1)

		p.idleMu.Lock()
		p.addLiveHelperLocked(hDead)
		p.addLiveHelperLocked(hIdle)
		p.pushIdleLocked(hIdle)
		p.idleMu.Unlock()

		// retireDeadHelperForReplacement must remove hDead from liveHelpers immediately.
		p.retireDeadHelperForReplacement(hDead, slotLease{lane: helperwire.LaneInteractive, stateful: false})
		p.idleMu.Lock()
		for _, lh := range p.liveHelpers {
			if lh == hDead {
				p.idleMu.Unlock()
				t.Fatal("hDead still present in liveHelpers after retireDeadHelperForReplacement")
			}
		}
		p.idleMu.Unlock()

		// reapIdleHelpersOnce must remove hIdle from liveHelpers under idleMu.
		p.reapIdleHelpersOnce(time.Now())
		p.idleMu.Lock()
		remaining := len(p.liveHelpers)
		p.idleMu.Unlock()
		if remaining != 0 {
			t.Fatalf("liveHelpers len = %d after reapIdleHelpersOnce, want 0", remaining)
		}
	})
}

func TestWarmHelperSlotAdmissionPreventsOverAdmission(t *testing.T) {
	t.Run("one_stateful_plus_three_stateless_saturates_4_slot_helper", func(t *testing.T) {
		h := &warmHelper{pid: 4001, maxSlots: 4}
		h.claimSlotLocked(true)
		for range 3 {
			if !h.canAcceptLocked(false) {
				t.Fatal("expected helper with < 4 inFlight to accept stateless job")
			}
			h.claimSlotLocked(false)
		}
		if h.inFlight != 4 {
			t.Fatalf("inFlight = %d, want 4", h.inFlight)
		}
		if h.canAcceptLocked(false) {
			t.Fatal("4-slot helper with 1 stateful + 3 stateless must reject 4th stateless job")
		}
		if h.canAcceptLocked(true) {
			t.Fatal("4-slot helper with 1 stateful + 3 stateless must reject stateful job")
		}
		if h.hasAnyCapacityLocked() {
			t.Fatal("4-slot helper at inFlight == 4 must report hasAnyCapacityLocked() == false")
		}
	})

	t.Run("four_stateless_jobs_reject_stateful_job_on_4_slot_helper", func(t *testing.T) {
		h := &warmHelper{pid: 4002, maxSlots: 4}
		for range 4 {
			h.claimSlotLocked(false)
		}
		if h.canAcceptLocked(true) {
			t.Fatal("4-slot helper with 4 stateless jobs must reject stateful job")
		}
		if h.canAcceptLocked(false) {
			t.Fatal("4-slot helper with 4 stateless jobs must reject stateless job")
		}
		if h.hasAnyCapacityLocked() {
			t.Fatal("4-slot helper with 4 stateless jobs must report hasAnyCapacityLocked() == false")
		}
	})

	t.Run("popIdleLocked_uses_total_inFlight_load_including_stateful_job", func(t *testing.T) {
		p := New(Config{PoolSize: 2, MaxConcurrentJobsPerHelper: 4, CacheDir: t.TempDir()})
		hStateful := &warmHelper{pid: 5001, maxSlots: 4}
		hIdle := &warmHelper{pid: 5002, maxSlots: 4}
		hStateful.claimSlotLocked(true) // inFlight == 1, statelessInFlight == 0

		p.idleMu.Lock()
		p.addLiveHelperLocked(hStateful)
		p.addLiveHelperLocked(hIdle)
		p.pushIdleLocked(hStateful)
		p.pushIdleLocked(hIdle)

		// With empty streamKey (no affinity preference), bounded-load selection
		// must see hStateful.inFlight == 1 > hIdle.inFlight == 0 and pick hIdle.
		picked, ok := p.popIdleLocked(slotLease{lane: helperwire.LaneInteractive, stateful: false}, "")
		p.idleMu.Unlock()
		if !ok || picked != hIdle {
			t.Fatalf("picked = %v, want idle sibling hIdle (pid=%d)", picked, hIdle.pid)
		}
	})
}

func TestHandle_LateSendSeekFromOldJobDoesNotTargetNewOpRun(t *testing.T) {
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

	handle, err := p.Checkout(context.Background(), "stream-job-id")
	if err != nil {
		t.Fatalf("Checkout: %v", err)
	}
	defer handle.Release()

	runOneJob := func(jobName string) (started <-chan struct{}, done <-chan error, out *bytes.Buffer) {
		st := make(chan struct{})
		dn := make(chan error, 1)
		buf := &bytes.Buffer{}
		go func() {
			dn <- handle.RunTranscode(context.Background(), helperwire.JobStartPayload{
				JobID:      jobName,
				StreamKey:  "stream-job-id",
				Mode:       "window_cmaf",
				InputMode:  "local_file",
				VideoCodec: "h264",
			}, nil, nil, func(r io.Reader) (bool, error) {
				b := make([]byte, 128)
				n, rerr := r.Read(b)
				if n > 0 {
					buf.Write(b[:n])
					close(st)
				}
				if rerr != nil && rerr != io.EOF {
					return false, rerr
				}
				_, cerr := io.Copy(buf, r)
				return false, cerr
			})
		}()
		return st, dn, buf
	}

	// 1. Start job 1, capture its explicit jobSeq, seek it, and let it complete.
	st1, dn1, _ := runOneJob("job-1")
	<-st1
	job1ID := handle.ActiveJobID()
	if job1ID == 0 {
		t.Fatal("expected non-zero ActiveJobID for job 1")
	}
	if err := handle.SendSeek(job1ID, helperwire.SeekSpec{StartMS: 4000, StartSeg: 1, SeekEpoch: 1}, nil); err != nil {
		t.Fatalf("SendSeek(job1): %v", err)
	}
	if err := <-dn1; err != nil {
		t.Fatalf("job 1 failed: %v", err)
	}

	// 2. Start job 2 on the SAME retained Handle.
	st2, dn2, out2 := runOneJob("job-2")
	<-st2
	job2ID := handle.ActiveJobID()
	if job2ID == 0 || job2ID == job1ID {
		t.Fatalf("expected distinct non-zero job2ID != %d, got %d", job1ID, job2ID)
	}

	// 3. A late SendSeek carrying job1ID MUST be rejected with ErrHelperUnavailable
	// and MUST NOT disrupt job 2.
	if err := handle.SendSeek(job1ID, helperwire.SeekSpec{StartMS: 8000, StartSeg: 2, SeekEpoch: 99}, nil); !errors.Is(err, ErrHelperUnavailable) {
		t.Fatalf("late SendSeek(job1ID=%d) during job2=%d = %v, want ErrHelperUnavailable", job1ID, job2ID, err)
	}

	// 4. Job 2 must still be waiting for its own seek and complete cleanly with job2ID.
	if err := handle.SendSeek(job2ID, helperwire.SeekSpec{StartMS: 16000, StartSeg: 4, SeekEpoch: 1}, nil); err != nil {
		t.Fatalf("SendSeek(job2): %v", err)
	}
	if err := <-dn2; err != nil {
		t.Fatalf("job 2 failed: %v", err)
	}
	want := fmt.Sprintf("seek:id=%d:start_ms=16000:start_seg=4", job2ID)
	if !bytes.Contains(out2.Bytes(), []byte(want)) {
		t.Fatalf("job 2 output = %q, want substring %q", out2.String(), want)
	}

	// Released handle must report ActiveJobID() == 0.
	handle.Release()
	if got := handle.ActiveJobID(); got != 0 {
		t.Fatalf("released handle ActiveJobID = %d, want 0", got)
	}
}

func TestSanitizedHelperEnvStripsSecretsAndPreservesAllowlist(t *testing.T) {
	secrets := map[string]string{
		"PGPASSWORD":         "super-secret-pg-pass",
		"GOBY_DATABASE_URL":  "postgres://goby:secret@db/goby",
		"GOBY_TICKET_SECRET": "ticket-hmac-secret",
		"GOBY_S3_SECRET_KEY": "s3-secret-key",
		"GOBY_TMDB_API_KEY":  "tmdb-api-key",
		"GOBY_METRICS_TOKEN": "metrics-bearer-token",
	}
	for k, v := range secrets {
		t.Setenv(k, v)
	}

	t.Setenv("LIBVA_DRIVER_NAME", "radeonsi")
	t.Setenv("CUDA_CACHE_PATH", "/tmp/cuda-cache")
	t.Setenv("GOBY_GPU_CACHE_DIR", "/tmp/goby-gpu-cache")
	t.Setenv("XDG_CACHE_HOME", "/tmp/old-xdg")

	got := SanitizedHelperEnv([]string{
		"XDG_CACHE_HOME=/tmp/override-xdg",
		"MESA_SHADER_CACHE_MAX_SIZE=512M",
	})
	if got == nil {
		t.Fatal("SanitizedHelperEnv must never return nil slice")
	}

	envMap := make(map[string]string, len(got))
	for _, kv := range got {
		k, v, ok := bytes.Cut([]byte(kv), []byte("="))
		if ok {
			envMap[string(k)] = string(v)
		}
	}

	for k := range secrets {
		if _, leaked := envMap[k]; leaked {
			t.Fatalf("secret env var %s leaked into SanitizedHelperEnv", k)
		}
	}
	if envMap["PATH"] == "" {
		t.Fatal("expected PATH to be preserved in SanitizedHelperEnv")
	}
	if envMap["LIBVA_DRIVER_NAME"] != "radeonsi" {
		t.Fatalf("LIBVA_DRIVER_NAME = %q, want radeonsi", envMap["LIBVA_DRIVER_NAME"])
	}
	if envMap["CUDA_CACHE_PATH"] != "/tmp/cuda-cache" {
		t.Fatalf("CUDA_CACHE_PATH = %q, want /tmp/cuda-cache", envMap["CUDA_CACHE_PATH"])
	}
	if envMap["GOBY_GPU_CACHE_DIR"] != "/tmp/goby-gpu-cache" {
		t.Fatalf("GOBY_GPU_CACHE_DIR = %q, want /tmp/goby-gpu-cache", envMap["GOBY_GPU_CACHE_DIR"])
	}
	if envMap["XDG_CACHE_HOME"] != "/tmp/override-xdg" {
		t.Fatalf("XDG_CACHE_HOME = %q, want /tmp/override-xdg (extra override)", envMap["XDG_CACHE_HOME"])
	}
	if envMap["MESA_SHADER_CACHE_MAX_SIZE"] != "512M" {
		t.Fatalf("MESA_SHADER_CACHE_MAX_SIZE = %q, want 512M", envMap["MESA_SHADER_CACHE_MAX_SIZE"])
	}

	// End-to-end verification that ProbeHardwareWithHelper and WarmupGPUCaches
	// strip secrets from real child subprocesses.
	dumpPath := filepath.Join(t.TempDir(), "child-env.txt")
	probeScript := filepath.Join(t.TempDir(), "fake-probe.sh")
	script := fmt.Sprintf("#!/bin/sh\nenv > %q\necho '{\"backend\":\"software\",\"shaders_warmed\":2}'\n", dumpPath)
	if err := os.WriteFile(probeScript, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake-probe.sh: %v", err)
	}

	ProbeHardwareWithHelper(context.Background(), probeScript, hwspec.BackendSoftware, "")
	rawProbeEnv, err := os.ReadFile(dumpPath)
	if err != nil {
		t.Fatalf("read probe child env: %v", err)
	}
	for k, v := range secrets {
		if bytes.Contains(rawProbeEnv, []byte(k+"=")) || bytes.Contains(rawProbeEnv, []byte(v)) {
			t.Fatalf("ProbeHardwareWithHelper leaked secret %s to child process", k)
		}
	}
	if !bytes.Contains(rawProbeEnv, []byte("LIBVA_DRIVER_NAME=radeonsi")) {
		t.Fatalf("ProbeHardwareWithHelper dropped allowlisted LIBVA_DRIVER_NAME: %s", string(rawProbeEnv))
	}

	_ = os.Remove(dumpPath)
	res := WarmupGPUCaches(context.Background(), probeScript, hwspec.HardwareMatrix{Backend: hwspec.BackendVAAPI}, t.TempDir())
	if res.ShadersWarmed != 2 {
		t.Fatalf("WarmupGPUCaches ShadersWarmed = %d, want 2", res.ShadersWarmed)
	}
	rawWarmEnv, err := os.ReadFile(dumpPath)
	if err != nil {
		t.Fatalf("read warmup child env: %v", err)
	}
	for k, v := range secrets {
		if bytes.Contains(rawWarmEnv, []byte(k+"=")) || bytes.Contains(rawWarmEnv, []byte(v)) {
			t.Fatalf("WarmupGPUCaches leaked secret %s to child process", k)
		}
	}
	if !bytes.Contains(rawWarmEnv, []byte("MESA_SHADER_CACHE_MAX_SIZE=512M")) {
		t.Fatalf("WarmupGPUCaches missing MESA_SHADER_CACHE_MAX_SIZE overlay: %s", string(rawWarmEnv))
	}
}
