package gpupool

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/hwspec"
)

const envWantSlabMock = "GO_WANT_GPUPOOL_SLAB_MOCK"

func TestGPUPoolSlabMockHelper(t *testing.T) {
	if os.Getenv(envWantSlabMock) != "1" {
		return
	}
	os.Exit(runSlabMockHelper())
}

func runSlabMockHelper() int {
	conn, err := helperwire.OpenInheritedConn()
	if err != nil {
		return 2
	}
	defer conn.Close()

	hello, helloFDs, err := conn.RecvMessage()
	if err != nil || hello.Op != helperwire.OpHello {
		closeFiles(helloFDs)
		return 5
	}

	var (
		slabFile *os.File
		slabMem  []byte
	)
	for i, role := range hello.FDs {
		if role == helperwire.FDRoleSlab && i < len(helloFDs) && hello.SlabBytes > 0 {
			slabFile = helloFDs[i]
			mem, merr := syscall.Mmap(int(slabFile.Fd()), 0, hello.SlabBytes, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
			if merr == nil {
				slabMem = mem
			}
		} else if i < len(helloFDs) {
			_ = helloFDs[i].Close()
		}
	}
	defer func() {
		if slabMem != nil {
			_ = syscall.Munmap(slabMem)
		}
		if slabFile != nil {
			_ = slabFile.Close()
		}
	}()

	maxConc := max(1, hello.MaxConcurrentJobs)
	if err := conn.Send(helperwire.Message{
		Op:                helperwire.OpReady,
		PID:               os.Getpid(),
		HWBackend:         "software",
		MaxConcurrentJobs: maxConc,
		SlabBytes:         len(slabMem),
		SupportedJobs:     []string{helperwire.JobKindTranscode, helperwire.JobKindProbe, helperwire.JobKindResizeImage, helperwire.JobKindSubsetFont},
	}); err != nil {
		return 6
	}

	var (
		wg         sync.WaitGroup
		cancelMu   sync.Mutex
		cancelChs  = make(map[uint64]chan struct{})
		statefulMu sync.Mutex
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
			cancelMu.Lock()
			for _, ch := range cancelChs {
				close(ch)
			}
			cancelChs = make(map[uint64]chan struct{})
			cancelMu.Unlock()
			wg.Wait()
			return 0
		case helperwire.OpPing:
			closeFiles(rxFDs)
			_ = conn.Send(helperwire.Message{Op: helperwire.OpPong})
		case helperwire.OpCancel:
			closeFiles(rxFDs)
			cancelMu.Lock()
			if ch, ok := cancelChs[msg.ID]; ok {
				close(ch)
				delete(cancelChs, msg.ID)
			}
			cancelMu.Unlock()
		case helperwire.OpRun:
			cch := make(chan struct{})
			cancelMu.Lock()
			cancelChs[msg.ID] = cch
			cancelMu.Unlock()

			wg.Add(1)
			go func(m helperwire.Message, files []*os.File, cancelCh <-chan struct{}) {
				defer wg.Done()
				defer closeFiles(files)
				defer func() {
					cancelMu.Lock()
					delete(cancelChs, m.ID)
					cancelMu.Unlock()
				}()

				if m.Kind == helperwire.JobKindTranscode {
					if !statefulMu.TryLock() {
						_ = conn.Send(helperwire.Message{
							Op:      helperwire.OpErr,
							ID:      m.ID,
							Code:    "busy",
							Message: "stateful audio slot busy",
						})
						return
					}
					defer statefulMu.Unlock()
				}

				inFD, outFD := mapFDsByRole(m.FDs, files)
				var spec struct {
					JobID         string `json:"job_id"`
					SleepMS       int    `json:"sleep_ms"`
					Block         bool   `json:"block"`
					IgnoreCancel  bool   `json:"ignore_cancel"`
					ForceOverflow bool   `json:"force_overflow"`
				}
				_ = json.Unmarshal(m.Spec, &spec)

				var inData []byte
				usedSlabIn := false
				if m.SlabInLen > 0 && slabMem != nil && m.SlabInOffset+m.SlabInLen <= len(slabMem) {
					inData = append([]byte(nil), slabMem[m.SlabInOffset:m.SlabInOffset+m.SlabInLen]...)
					usedSlabIn = true
				} else if inFD != nil {
					inData, _ = io.ReadAll(inFD)
				}

				if spec.Block {
					<-cancelCh
					_ = conn.Send(helperwire.Message{
						Op:       helperwire.OpDone,
						ID:       m.ID,
						JobID:    spec.JobID,
						Canceled: true,
					})
					return
				}
				if spec.SleepMS > 0 {
					if spec.IgnoreCancel {
						time.Sleep(time.Duration(spec.SleepMS) * time.Millisecond)
					} else {
						select {
						case <-time.After(time.Duration(spec.SleepMS) * time.Millisecond):
						case <-cancelCh:
							_ = conn.Send(helperwire.Message{
								Op:       helperwire.OpDone,
								ID:       m.ID,
								JobID:    spec.JobID,
								Canceled: true,
							})
							return
						}
					}
				}

				outPayload := fmt.Sprintf("slab_in=%v fds=%d job=%s payload=%s", usedSlabIn, len(m.FDs), spec.JobID, string(inData))
				if m.SlabOutCap > 0 && slabMem != nil {
					if spec.ForceOverflow || len(outPayload) > m.SlabOutCap {
						_ = conn.Send(helperwire.Message{
							Op:      helperwire.OpErr,
							ID:      m.ID,
							JobID:   spec.JobID,
							Code:    "slab_overflow",
							Message: "simulated slab output overflow",
						})
						return
					}
					copy(slabMem[m.SlabOutOffset:m.SlabOutOffset+len(outPayload)], outPayload)
					res, _ := json.Marshal(map[string]any{"mode": "slab", "fds": len(m.FDs)})
					_ = conn.Send(helperwire.Message{
						Op:            helperwire.OpDone,
						ID:            m.ID,
						JobID:         spec.JobID,
						Frames:        1,
						SlabOutOffset: m.SlabOutOffset,
						SlabOutLen:    len(outPayload),
						Result:        res,
					})
					return
				}

				if outFD != nil {
					_, _ = outFD.WriteString(outPayload)
					_ = outFD.Close()
				}
				res, _ := json.Marshal(map[string]any{"mode": "pipe", "fds": len(m.FDs)})
				_ = conn.Send(helperwire.Message{
					Op:     helperwire.OpDone,
					ID:     m.ID,
					JobID:  spec.JobID,
					Frames: 1,
					Result: res,
				})
			}(msg, rxFDs, cch)
		default:
			closeFiles(rxFDs)
		}
	}
}

func writeSlabMockWrapper(t *testing.T) string {
	t.Helper()
	wrapper := filepath.Join(t.TempDir(), "mock-slab-cpu.sh")
	script := fmt.Sprintf("#!/bin/sh\n%s=1 exec %q -test.run=^TestGPUPoolSlabMockHelper$\n",
		envWantSlabMock, os.Args[0])
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatalf("write wrapper: %v", err)
	}
	return wrapper
}

func TestResidentSlabIPC_ZeroPipeRoundTripAndOverflowFallback(t *testing.T) {
	wrapper := writeSlabMockWrapper(t)
	p := New(Config{
		HelperBin:                  wrapper,
		PoolSize:                   1,
		MinWarmProcs:               1,
		MaxConcurrentJobsPerHelper: 4,
		EnableSlabIPC:              true,
		AcquireWait:                2 * time.Second,
		Hardware:                   hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := p.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = p.Close(context.Background()) }()

	// 1. Concurrent resize_image jobs must use the resident slab with ZERO SCM_RIGHTS FDs.
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := range 4 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var out bytes.Buffer
			rawRes, err := p.RunJobWithFDsInLane(
				ctx,
				helperwire.LaneInteractive,
				helperwire.JobKindResizeImage,
				map[string]any{"job_id": fmt.Sprintf("img-%d", idx), "sleep_ms": 20},
				nil,
				bytes.NewReader([]byte(fmt.Sprintf("jpeg-bytes-%d", idx))),
				true,
				func(r io.Reader) (bool, error) {
					_, cerr := io.Copy(&out, r)
					return false, cerr
				},
			)
			if err != nil {
				errs <- fmt.Errorf("img-%d: %w", idx, err)
				return
			}
			wantOut := fmt.Sprintf("slab_in=true fds=0 job=img-%d payload=jpeg-bytes-%d", idx, idx)
			if out.String() != wantOut {
				errs <- fmt.Errorf("img-%d out = %q, want %q", idx, out.String(), wantOut)
				return
			}
			if !strings.Contains(string(rawRes), `"mode":"slab"`) {
				errs <- fmt.Errorf("img-%d result = %s, want mode=slab", idx, string(rawRes))
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if st := p.Stats(); st.SlabJobsServed != 4 {
		t.Fatalf("SlabJobsServed = %d, want 4", st.SlabJobsServed)
	}

	// 2. When the worker signals slab_overflow, Go must transparently retry over os.Pipe
	//    preserving the input bytes cleanly.
	var overflowOut bytes.Buffer
	rawRes, err := p.RunJobWithFDsInLane(
		ctx,
		helperwire.LaneInteractive,
		helperwire.JobKindSubsetFont,
		map[string]any{"job_id": "font-big", "force_overflow": true},
		nil,
		bytes.NewReader([]byte("ttf-font-data")),
		true,
		func(r io.Reader) (bool, error) {
			_, cerr := io.Copy(&overflowOut, r)
			return false, cerr
		},
	)
	if err != nil {
		t.Fatalf("slab_overflow retry failed: %v", err)
	}
	if !strings.Contains(string(rawRes), `"mode":"pipe"`) {
		t.Fatalf("overflow retry result = %s, want mode=pipe", string(rawRes))
	}
	if !strings.Contains(overflowOut.String(), "job=font-big payload=ttf-font-data") {
		t.Fatalf("overflow retry output = %q, want preserved input payload", overflowOut.String())
	}

	// 3. Large (>1 MiB) non-replayable piped input with >1 MiB output must bypass
	//    useSlabOut upfront so it streams cleanly over os.Pipe without hitting an
	//    un-retryable slab_overflow error.
	bigInput := bytes.Repeat([]byte("X"), defaultSlabInCap+4096)
	var bigOut bytes.Buffer
	rawRes, err = p.RunJobWithFDsInLane(
		ctx,
		helperwire.LaneInteractive,
		helperwire.JobKindResizeImage,
		map[string]any{"job_id": "img-large-pipe"},
		nil,
		io.NopCloser(bytes.NewReader(bigInput)), // non-replayable io.Reader (>1 MiB)
		true,
		func(r io.Reader) (bool, error) {
			_, cerr := io.Copy(&bigOut, r)
			return false, cerr
		},
	)
	if err != nil {
		t.Fatalf("large piped input/output failed: %v", err)
	}
	if !strings.Contains(string(rawRes), `"mode":"pipe"`) {
		t.Fatalf("large piped job result = %s, want mode=pipe", string(rawRes))
	}
	if !strings.HasPrefix(bigOut.String(), "slab_in=false fds=2 job=img-large-pipe payload=") ||
		!strings.HasSuffix(bigOut.String(), string(bigInput[:64])) {
		t.Fatalf("large piped job output mismatch (len=%d)", bigOut.Len())
	}
}

func TestMultiplexedCPUPool_BackgroundBurstNeverStarvesInteractiveOrAudio(t *testing.T) {
	wrapper := writeSlabMockWrapper(t)
	p := New(Config{
		HelperBin:                  wrapper,
		PoolSize:                   2,
		MinWarmProcs:               1,
		MaxConcurrentJobsPerHelper: 2,
		BackgroundMaxConcurrent:    2,
		EnableSlabIPC:              true,
		AcquireWait:                2 * time.Second,
		Hardware:                   hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := p.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = p.Close(context.Background()) }()

	// Flood the background lane beyond BackgroundMaxConcurrent=2 with blocking probe jobs.
	bgCtx, bgCancel := context.WithCancel(ctx)
	defer bgCancel()
	bgDone := make(chan error, 4)
	for i := range 4 {
		go func(idx int) {
			_, err := p.RunJobWithFDsInLane(
				bgCtx,
				helperwire.LaneBackground,
				helperwire.JobKindProbe,
				map[string]any{"job_id": fmt.Sprintf("bg-%d", idx), "block": true},
				nil,
				nil,
				false,
				nil,
			)
			bgDone <- err
		}(i)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if p.Stats().BackgroundBusy == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st := p.Stats(); st.BackgroundBusy != 2 || st.BackgroundLimit != 2 {
		t.Fatalf("expected BackgroundBusy=2 BackgroundLimit=2, got %+v", st)
	}

	// 1. Live stateful audio_cmaf must run immediately even while background lane is saturated.
	var audioOut bytes.Buffer
	if err := p.RunJob(ctx, helperwire.JobStartPayload{
		JobID:      "aud-live",
		StreamKey:  "stream-audio-1",
		Mode:       "audio_cmaf",
		AudioCodec: "aac",
		InputMode:  "demux_stream",
	}, bytes.NewReader([]byte("pcm")), func(r io.Reader) (bool, error) {
		_, cerr := io.Copy(&audioOut, r)
		return false, cerr
	}); err != nil {
		t.Fatalf("interactive audio_cmaf starved under background flood: %v", err)
	}
	if !strings.Contains(audioOut.String(), "job=aud-live") {
		t.Fatalf("unexpected audio output: %q", audioOut.String())
	}

	// 2. Interactive resize_image must also run immediately (scaling helper 2 on demand)
	//    without waiting behind queued background jobs.
	var imgOut bytes.Buffer
	if _, err := p.RunJobWithFDsInLane(
		ctx,
		helperwire.LaneInteractive,
		helperwire.JobKindResizeImage,
		map[string]any{"job_id": "thumb-fast"},
		nil,
		bytes.NewReader([]byte("img")),
		true,
		func(r io.Reader) (bool, error) {
			_, cerr := io.Copy(&imgOut, r)
			return false, cerr
		},
	); err != nil {
		t.Fatalf("interactive resize_image starved under background flood: %v", err)
	}
	if !strings.Contains(imgOut.String(), "slab_in=true fds=0 job=thumb-fast") {
		t.Fatalf("unexpected interactive slab output: %q", imgOut.String())
	}

	// 3. Cancel background flood and confirm clean recovery.
	bgCancel()
	for range 4 {
		<-bgDone
	}
	if st := p.Stats(); st.BackgroundBusy != 0 {
		t.Fatalf("BackgroundBusy = %d after cancel, want 0", st.BackgroundBusy)
	}
}

func TestMultiplexedCancelTimeoutDrainsHealthySiblingsAndHardKillsOnCeiling(t *testing.T) {
	wrapper := writeSlabMockWrapper(t)

	t.Run("drains_healthy_siblings_and_replaces_helper", func(t *testing.T) {
		p := New(Config{
			HelperBin:                  wrapper,
			PoolSize:                   1,
			MinWarmProcs:               1,
			MaxConcurrentJobsPerHelper: 4,
			EnableSlabIPC:              true,
			CancelTimeout:              80 * time.Millisecond,
			MultiplexDrainTimeout:      2 * time.Second,
			AcquireWait:                2 * time.Second,
			Hardware:                   hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
		})
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := p.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer func() { _ = p.Close(context.Background()) }()

		pidsBefore := p.ActiveHelperPIDs()
		if len(pidsBefore) != 1 {
			t.Fatalf("ActiveHelperPIDs = %v, want 1", pidsBefore)
		}
		origPID := pidsBefore[0]

		// Start a stuck job (ignores OpCancel) and a healthy sibling (250ms) concurrently on origPID.
		stuckCtx, stuckCancel := context.WithCancel(ctx)
		stuckDone := make(chan error, 1)
		go func() {
			_, err := p.RunJobWithFDsInLane(
				stuckCtx,
				helperwire.LaneInteractive,
				helperwire.JobKindResizeImage,
				map[string]any{"job_id": "stuck", "sleep_ms": 5000, "ignore_cancel": true},
				nil,
				bytes.NewReader([]byte("stuck-in")),
				true,
				func(r io.Reader) (bool, error) { _, cerr := io.Copy(io.Discard, r); return false, cerr },
			)
			stuckDone <- err
		}()

		siblingDone := make(chan error, 1)
		var siblingOut bytes.Buffer
		go func() {
			_, err := p.RunJobWithFDsInLane(
				ctx,
				helperwire.LaneInteractive,
				helperwire.JobKindResizeImage,
				map[string]any{"job_id": "healthy-sibling", "sleep_ms": 280},
				nil,
				bytes.NewReader([]byte("ok-in")),
				true,
				func(r io.Reader) (bool, error) { _, cerr := io.Copy(&siblingOut, r); return false, cerr },
			)
			siblingDone <- err
		}()

		// Wait until both jobs are in flight on origPID.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && p.Stats().Busy < 2 {
			time.Sleep(10 * time.Millisecond)
		}
		if p.Stats().Busy < 2 {
			stuckCancel()
			t.Fatalf("expected 2 busy jobs, got %+v", p.Stats())
		}

		// Cancel stuck job -> OpCancel times out after 80ms, retiring origPID without killing sibling.
		stuckCancel()
		if err := <-stuckDone; err == nil {
			t.Fatal("expected canceled error from stuck job")
		}

		// New job submitted right after cancel timeout MUST dispatch to a fresh replacement PID.
		var freshOut bytes.Buffer
		if _, err := p.RunJobWithFDsInLane(
			ctx,
			helperwire.LaneInteractive,
			helperwire.JobKindResizeImage,
			map[string]any{"job_id": "fresh-job"},
			nil,
			bytes.NewReader([]byte("fresh-in")),
			true,
			func(r io.Reader) (bool, error) { _, cerr := io.Copy(&freshOut, r); return false, cerr },
		); err != nil {
			t.Fatalf("fresh job on replacement helper failed: %v", err)
		}
		if gotPID := p.LastHelperPID(); gotPID == origPID {
			t.Fatalf("fresh job unexpectedly routed to retiring PID %d", origPID)
		}

		// Healthy sibling MUST drain cleanly to completion without getting SIGKILLed!
		if err := <-siblingDone; err != nil {
			t.Fatalf("healthy sibling killed during multiplexed cancel timeout: %v", err)
		}
		if !strings.Contains(siblingOut.String(), "job=healthy-sibling payload=ok-in") {
			t.Fatalf("healthy sibling output mismatch: %q", siblingOut.String())
		}
	})

	t.Run("hard_ceiling_kills_unresponsive_draining_helper", func(t *testing.T) {
		p := New(Config{
			HelperBin:                  wrapper,
			PoolSize:                   1,
			MinWarmProcs:               1,
			MaxConcurrentJobsPerHelper: 4,
			EnableSlabIPC:              true,
			CancelTimeout:              60 * time.Millisecond,
			MultiplexDrainTimeout:      150 * time.Millisecond,
			AcquireWait:                2 * time.Second,
			Hardware:                   hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
		})
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := p.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer func() { _ = p.Close(context.Background()) }()

		stuckCtx, stuckCancel := context.WithCancel(ctx)
		stuckDone := make(chan error, 1)
		go func() {
			_, err := p.RunJobWithFDsInLane(
				stuckCtx,
				helperwire.LaneInteractive,
				helperwire.JobKindResizeImage,
				map[string]any{"job_id": "stuck-1", "sleep_ms": 5000, "ignore_cancel": true},
				nil,
				bytes.NewReader([]byte("a")),
				true,
				func(r io.Reader) (bool, error) { _, cerr := io.Copy(io.Discard, r); return false, cerr },
			)
			stuckDone <- err
		}()

		slowDone := make(chan error, 1)
		go func() {
			_, err := p.RunJobWithFDsInLane(
				ctx,
				helperwire.LaneInteractive,
				helperwire.JobKindResizeImage,
				map[string]any{"job_id": "slow-sibling", "sleep_ms": 5000},
				nil,
				bytes.NewReader([]byte("b")),
				true,
				func(r io.Reader) (bool, error) { _, cerr := io.Copy(io.Discard, r); return false, cerr },
			)
			slowDone <- err
		}()

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && p.Stats().Busy < 2 {
			time.Sleep(10 * time.Millisecond)
		}

		start := time.Now()
		stuckCancel()
		<-stuckDone

		select {
		case err := <-slowDone:
			if err == nil {
				t.Fatal("expected slow sibling to fail after drain ceiling SIGKILL")
			}
			if elapsed := time.Since(start); elapsed > 2*time.Second {
				t.Fatalf("drain ceiling kill took too long: %s", elapsed)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("drain ceiling watchdog did not kill retiring helper in time")
		}
	})
}

func TestSlabSlotPoisoningAndUnmap(t *testing.T) {
	slab, err := newHelperSlab(2)
	if err != nil {
		t.Fatalf("newHelperSlab: %v", err)
	}

	s0, ok := slab.acquireSlot()
	if !ok || s0.idx != 0 {
		t.Fatalf("acquireSlot(0) = (%+v, %v)", s0, ok)
	}
	s1, ok := slab.acquireSlot()
	if !ok || s1.idx != 1 {
		t.Fatalf("acquireSlot(1) = (%+v, %v)", s1, ok)
	}

	// Poisoning slot 0 must keep bit 0 permanently set in usedMask while
	// decrementing active so munmap completes once slot 1 finishes and slab closes.
	s0.poison()
	slab.mu.Lock()
	maskAfterPoison := slab.usedMask
	activeAfterPoison := slab.active
	slab.mu.Unlock()
	if maskAfterPoison&(1<<uint(s0.idx)) == 0 {
		t.Fatalf("poisoned slot %d bit cleared in usedMask: %b", s0.idx, maskAfterPoison)
	}
	if activeAfterPoison != 1 {
		t.Fatalf("active after poison = %d, want 1", activeAfterPoison)
	}

	// No sibling may acquire the poisoned slot even though active < slotCount.
	if _, acquired := slab.acquireSlot(); acquired {
		t.Fatal("expected poisoned slot 0 not to be reacquired")
	}

	// Releasing slot 1 allows reacquisition of slot 1 only, never poisoned slot 0.
	s1.release()
	s1Again, ok := slab.acquireSlot()
	if !ok || s1Again.idx != 1 {
		t.Fatalf("expected reacquire of slot 1 only, got idx=%d ok=%v", s1Again.idx, ok)
	}

	// Close while s1Again is active: must stay mapped until s1Again releases, then unmap.
	slab.close()
	slab.mu.Lock()
	unmappedWhileActive := slab.unmapped
	slab.mu.Unlock()
	if unmappedWhileActive {
		t.Fatal("slab unmapped while slot 1 still active")
	}

	s1Again.release()
	slab.mu.Lock()
	unmappedAfterDrain := slab.unmapped
	slab.mu.Unlock()
	if !unmappedAfterDrain {
		t.Fatal("expected slab to unmap once closed and all non-poisoned leases drained")
	}
}

func TestMultiplexedCancelTimeoutPoisonsSlabSlot(t *testing.T) {
	wrapper := writeSlabMockWrapper(t)
	p := New(Config{
		HelperBin:                  wrapper,
		PoolSize:                   1,
		MinWarmProcs:               1,
		MaxConcurrentJobsPerHelper: 2,
		EnableSlabIPC:              true,
		CancelTimeout:              60 * time.Millisecond,
		MultiplexDrainTimeout:      2 * time.Second,
		AcquireWait:                2 * time.Second,
		Hardware:                   hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := p.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = p.Close(context.Background()) }()

	p.mu.Lock()
	var origHelper *warmHelper
	for h := range p.allHelpers {
		origHelper = h
	}
	p.mu.Unlock()
	if origHelper == nil || origHelper.slab == nil {
		t.Fatal("expected initial warm helper with active slab")
	}

	stuckCtx, stuckCancel := context.WithCancel(ctx)
	stuckDone := make(chan error, 1)
	go func() {
		_, err := p.RunJobWithFDsInLane(
			stuckCtx,
			helperwire.LaneInteractive,
			helperwire.JobKindResizeImage,
			map[string]any{"job_id": "stuck-slab", "sleep_ms": 5000, "ignore_cancel": true},
			nil,
			bytes.NewReader([]byte("stuck-payload")),
			true,
			func(r io.Reader) (bool, error) { _, cerr := io.Copy(io.Discard, r); return false, cerr },
		)
		stuckDone <- err
	}()

	siblingDone := make(chan error, 1)
	go func() {
		_, err := p.RunJobWithFDsInLane(
			ctx,
			helperwire.LaneInteractive,
			helperwire.JobKindResizeImage,
			map[string]any{"job_id": "sibling-slab", "sleep_ms": 300},
			nil,
			bytes.NewReader([]byte("sibling-payload")),
			true,
			func(r io.Reader) (bool, error) { _, cerr := io.Copy(io.Discard, r); return false, cerr },
		)
		siblingDone <- err
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && p.Stats().Busy < 2 {
		time.Sleep(10 * time.Millisecond)
	}
	if p.Stats().Busy < 2 {
		stuckCancel()
		t.Fatalf("expected 2 busy jobs, got %+v", p.Stats())
	}

	stuckCancel()
	if err := <-stuckDone; err == nil {
		t.Fatal("expected cancel error from stuck job")
	}

	// While the sibling is still draining on origHelper, the timed-out slot bit
	// must remain poisoned in origHelper.slab.usedMask while active == 1!
	origHelper.slab.mu.Lock()
	mask := origHelper.slab.usedMask
	active := origHelper.slab.active
	origHelper.slab.mu.Unlock()
	if mask != 0b11 {
		t.Fatalf("expected both slot bits set (1 active + 1 poisoned), got usedMask=%b active=%d", mask, active)
	}
	if active != 1 {
		t.Fatalf("expected active=1 while sibling drains after stuck slot poisoned, got %d", active)
	}

	if err := <-siblingDone; err != nil {
		t.Fatalf("healthy sibling failed: %v", err)
	}
}

func TestProbeHardwareWithHelperLogsStderrOnFailure(t *testing.T) {
	script := filepath.Join(t.TempDir(), "fail-probe.sh")
	body := "#!/bin/sh\necho 'vaInitialize failed: permission denied on /dev/dri/renderD128' >&2\nexit 1\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	hw, sw := ProbeHardwareWithHelperLogged(context.Background(), script, hwspec.BackendVAAPI, "/dev/dri/renderD128", logger)
	if hw.Backend != hwspec.BackendSoftware || len(sw) != 0 {
		t.Fatalf("got (%+v, %v), want software fallback", hw, sw)
	}
	if !strings.Contains(logBuf.String(), "vaInitialize failed: permission denied") {
		t.Fatalf("expected bounded stderr logged via slog.Warn, got %q", logBuf.String())
	}
}
