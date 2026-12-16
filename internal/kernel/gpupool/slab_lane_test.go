package gpupool

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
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
