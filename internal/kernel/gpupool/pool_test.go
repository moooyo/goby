package gpupool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/hwspec"
	"github.com/moooyo/goby/internal/kernel/helperwire"
)

const (
	envWantGPUPoolMock = "GO_WANT_GPUPOOL_MOCK"
	envGPUPoolMockLog  = "GO_GPUPOOL_MOCK_LOG"
)

func TestGPUPoolMockHelper(t *testing.T) {
	if os.Getenv(envWantGPUPoolMock) != "1" {
		return
	}
	os.Exit(runGPUPoolMockHelper())
}

func mapFDsByRole(roles []string, fds []*os.File) (inFD, outFD *os.File) {
	for i, role := range roles {
		if i >= len(fds) {
			break
		}
		switch role {
		case helperwire.FDRoleIn:
			inFD = fds[i]
		case helperwire.FDRoleOut:
			outFD = fds[i]
		}
	}
	return inFD, outFD
}

func runGPUPoolMockHelper() int {
	conn, err := helperwire.OpenInheritedConn()
	if err != nil {
		fmt.Fprintf(os.Stderr, "open inherited conn: %v\n", err)
		return 2
	}
	defer conn.Close()

	hello, fds, err := conn.RecvMessage()
	closeFiles(fds)
	if err != nil || hello.Op != helperwire.OpHello {
		return 5
	}

	logPath := os.Getenv(envGPUPoolMockLog)
	appendLog := func(line string) {
		if logPath == "" {
			return
		}
		if f, oerr := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); oerr == nil {
			_, _ = fmt.Fprintln(f, line)
			_ = f.Close()
		}
	}
	appendLog(fmt.Sprintf("HELLO pid=%d lane=%s", os.Getpid(), hello.Lane))

	if err := conn.Send(helperwire.Message{
		Op:            helperwire.OpReady,
		PID:           os.Getpid(),
		HWBackend:     hello.HWBackend,
		HWDevice:      hello.HWDevice,
		HWContextWarm: true,
		LibavVersion:  "gpupool-mock/2.0",
		SupportedJobs: []string{helperwire.JobKindTranscode, helperwire.JobKindProbe},
	}); err != nil {
		return 7
	}

	type msgRes struct {
		msg helperwire.Message
		fds []*os.File
		err error
	}
	ctrlCh := make(chan msgRes, 32)
	go func() {
		for {
			m, rxFDs, rerr := conn.RecvMessage()
			ctrlCh <- msgRes{msg: m, fds: rxFDs, err: rerr}
			if rerr != nil {
				close(ctrlCh)
				return
			}
		}
	}()

	for item := range ctrlCh {
		if item.err != nil {
			closeFiles(item.fds)
			return 0
		}
		switch item.msg.Op {
		case helperwire.OpShutdown:
			closeFiles(item.fds)
			return 0
		case helperwire.OpPing:
			closeFiles(item.fds)
			_ = conn.Send(helperwire.Message{Op: helperwire.OpPong})
		case helperwire.OpCancel:
			closeFiles(item.fds)
			// Ignore stale cancel between jobs.
		case helperwire.OpRun:
			inFD, outFD := mapFDsByRole(item.msg.FDs, item.fds)
			closeJobFDs := func() {
				if inFD != nil {
					_ = inFD.Close()
					inFD = nil
				}
				if outFD != nil {
					_ = outFD.Close()
					outFD = nil
				}
			}

			if item.msg.Kind == helperwire.JobKindProbe {
				var spec struct {
					Offset int64 `json:"offset"`
					Length int   `json:"length"`
					Block  bool  `json:"block"`
				}
				_ = json.Unmarshal(item.msg.Spec, &spec)
				if spec.Block {
					// Block until cancel arrives (used to test dual-lane isolation).
					for cm := range ctrlCh {
						closeFiles(cm.fds)
						if cm.err != nil || cm.msg.Op == helperwire.OpShutdown {
							closeJobFDs()
							return 0
						}
						if cm.msg.Op == helperwire.OpCancel {
							break
						}
					}
					closeJobFDs()
					_ = conn.Send(helperwire.Message{
						Op:       helperwire.OpDone,
						ID:       item.msg.ID,
						Canceled: true,
					})
					continue
				}
				if inFD == nil {
					closeJobFDs()
					_ = conn.Send(helperwire.Message{
						Op:      helperwire.OpErr,
						ID:      item.msg.ID,
						Code:    "missing_fd",
						Message: "probe requires input fd",
					})
					continue
				}
				buf := make([]byte, spec.Length)
				n, rerr := inFD.ReadAt(buf, spec.Offset)
				if rerr != nil && !errors.Is(rerr, io.EOF) {
					closeJobFDs()
					_ = conn.Send(helperwire.Message{
						Op:      helperwire.OpErr,
						ID:      item.msg.ID,
						Code:    "read_failed",
						Message: rerr.Error(),
					})
					continue
				}
				if outFD != nil {
					_, _ = outFD.Write(buf[:n])
				}
				closeJobFDs()
				resJSON, _ := json.Marshal(map[string]any{
					"lane": hello.Lane,
					"text": string(buf[:n]),
				})
				_ = conn.Send(helperwire.Message{
					Op:     helperwire.OpDone,
					ID:     item.msg.ID,
					Result: resJSON,
				})
				continue
			}

			var job helperwire.JobStartPayload
			if err := json.Unmarshal(item.msg.Spec, &job); err != nil {
				closeJobFDs()
				_ = conn.Send(helperwire.Message{
					Op:      helperwire.OpErr,
					ID:      item.msg.ID,
					Code:    "invalid_job",
					Message: err.Error(),
				})
				continue
			}
			appendLog(fmt.Sprintf("JOB id=%s pid=%d lane=%s stream_key=%s has_in=%v",
				job.JobID, os.Getpid(), hello.Lane, job.StreamKey, inFD != nil))

			switch {
			case job.JobID == "crash":
				os.Exit(99)

			case job.JobID == "hold-until-cancel":
				for cm := range ctrlCh {
					closeFiles(cm.fds)
					if cm.err != nil || cm.msg.Op == helperwire.OpShutdown {
						closeJobFDs()
						return 0
					}
					if cm.msg.Op == helperwire.OpCancel {
						break
					}
				}
				closeJobFDs()
				_ = conn.Send(helperwire.Message{
					Op:       helperwire.OpDone,
					ID:       item.msg.ID,
					JobID:    job.JobID,
					Canceled: true,
				})

			case strings.HasPrefix(job.JobID, "sleep-"):
				canceled := false
				timer := time.NewTimer(120 * time.Millisecond)
			sleepLoop:
				for {
					select {
					case <-timer.C:
						break sleepLoop
					case cm, ok := <-ctrlCh:
						closeFiles(cm.fds)
						if !ok || cm.err != nil || cm.msg.Op == helperwire.OpShutdown {
							timer.Stop()
							closeJobFDs()
							return 0
						}
						if cm.msg.Op == helperwire.OpCancel {
							canceled = true
							timer.Stop()
							break sleepLoop
						}
					}
				}
				if !canceled && outFD != nil {
					_, _ = outFD.Write([]byte("ok:" + job.JobID))
				}
				closeJobFDs()
				_ = conn.Send(helperwire.Message{
					Op:       helperwire.OpDone,
					ID:       item.msg.ID,
					JobID:    job.JobID,
					Canceled: canceled,
					Frames:   1,
				})

			case job.JobID == "trigger-drain" || job.JobID == "served-by-shadow":
				if outFD != nil {
					_, _ = outFD.Write([]byte("ok:" + job.JobID))
				}
				closeJobFDs()
				_ = conn.Send(helperwire.Message{
					Op:     helperwire.OpDone,
					ID:     item.msg.ID,
					JobID:  job.JobID,
					Frames: 1,
				})

			case strings.HasPrefix(job.JobID, "fallback-"):
				closeJobFDs()
				_ = conn.Send(helperwire.Message{
					Op:      helperwire.OpErr,
					ID:      item.msg.ID,
					JobID:   job.JobID,
					Code:    "unsupported",
					Message: "declined by mock helper",
				})

			case strings.HasPrefix(job.JobID, "wedge-"):
				// Emit one chunk and then wedge (do not drain inFD, ignore ctrl cancels).
				if outFD != nil {
					_, _ = outFD.Write([]byte("CHUNK-0"))
				}
				select {}

			case strings.HasPrefix(job.JobID, "cancel-under-bulk-"):
				// Drain input concurrently while streaming output slowly; respond
				// immediately to OpCancel on the control socketpair!
				if inFD != nil {
					inCopy := inFD
					inFD = nil
					go func() {
						_, _ = io.Copy(io.Discard, inCopy)
						_ = inCopy.Close()
					}()
				}
				if outFD != nil {
					_, _ = outFD.Write([]byte("CHUNK-0"))
				}
				canceled := false
				for !canceled {
					select {
					case cm, ok := <-ctrlCh:
						closeFiles(cm.fds)
						if !ok || cm.err != nil {
							closeJobFDs()
							return 0
						}
						switch cm.msg.Op {
						case helperwire.OpCancel:
							canceled = true
						case helperwire.OpShutdown:
							closeJobFDs()
							return 0
						}
					case <-time.After(15 * time.Millisecond):
						if outFD != nil {
							if _, werr := outFD.Write([]byte("CHUNK-MORE")); werr != nil {
								// EPIPE from host closing outR on cancel.
							}
						}
					}
				}
				closeJobFDs()
				_ = conn.Send(helperwire.Message{
					Op:       helperwire.OpDone,
					ID:       item.msg.ID,
					JobID:    job.JobID,
					Canceled: true,
					Frames:   1,
				})

			case strings.HasPrefix(job.JobID, "slow-80ms-"):
				if inFD != nil {
					_, _ = io.Copy(io.Discard, inFD)
				}
				time.Sleep(80 * time.Millisecond)
				if outFD != nil {
					_, _ = outFD.Write([]byte("OUT:" + job.JobID + ":" + job.StreamKey))
				}
				closeJobFDs()
				_ = conn.Send(helperwire.Message{
					Op:     helperwire.OpDone,
					ID:     item.msg.ID,
					JobID:  job.JobID,
					Frames: 1,
				})

			case strings.HasPrefix(job.JobID, "crash-now-"):
				closeJobFDs()
				return 42

			case strings.HasPrefix(job.JobID, "echo-in-"):
				var got []byte
				if inFD != nil {
					got, _ = io.ReadAll(inFD)
				}
				if outFD != nil {
					_, _ = outFD.Write([]byte("ECHO:" + job.InputMode + ":" + job.InputURL + ":" + string(got)))
				}
				closeJobFDs()
				_ = conn.Send(helperwire.Message{
					Op:     helperwire.OpDone,
					ID:     item.msg.ID,
					JobID:  job.JobID,
					Frames: 1,
				})

			default:
				if inFD != nil {
					_, _ = io.Copy(io.Discard, inFD)
				}
				if outFD != nil {
					_, _ = outFD.Write([]byte("OUT:" + job.JobID + ":" + job.StreamKey))
				}
				closeJobFDs()
				_ = conn.Send(helperwire.Message{
					Op:     helperwire.OpDone,
					ID:     item.msg.ID,
					JobID:  job.JobID,
					Frames: 1,
				})
			}
		}
	}
	return 0
}

func testVAAPIMatrix(_ bool) hwspec.HardwareMatrix {
	return hwspec.HardwareMatrix{
		Backend:    hwspec.BackendVAAPI,
		DevicePath: "/dev/dri/renderD128",
		Decode:     []hwspec.CodecCap{{Codec: "h264", MaxBitDepth: 8, Chroma: []string{hwspec.Chroma420}}},
		Encode:     []hwspec.CodecCap{{Codec: "h264", MaxBitDepth: 8, Chroma: []string{hwspec.Chroma420}}},
		Filters: hwspec.FilterCap{
			ScaleVAAPI:       true,
			VulkanLibplacebo: true,
		},
	}
}

func newMockPool(t *testing.T, poolSize, maxJobs int, reverseHWMap bool, cancelTimeout time.Duration) (*Pool, string) {
	t.Helper()
	tmpDir := t.TempDir()
	logPath := filepath.Join(tmpDir, "mock.log")
	cacheDir := filepath.Join(tmpDir, "cache")

	t.Setenv(envWantGPUPoolMock, "1")
	t.Setenv(envGPUPoolMockLog, logPath)

	pool := New(Config{
		HelperBin:        os.Args[0],
		HelperArgs:       []string{"-test.run=^TestGPUPoolMockHelper$"},
		PoolSize:         poolSize,
		MaxJobsPerHelper: maxJobs,
		StartupTimeout:   5 * time.Second,
		CancelTimeout:    cancelTimeout,
		CacheDir:         cacheDir,
		Hardware:         testVAAPIMatrix(reverseHWMap),
		Logger:           slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	startCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := pool.Start(startCtx); err != nil {
		t.Fatalf("pool.Start: %v", err)
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		_ = pool.Close(closeCtx)
	})
	return pool, logPath
}

func TestPoolExecutionStreamKeyAndReverseHWMapPropagation(t *testing.T) {
	pool, logPath := newMockPool(t, 1, 256, true, time.Second)

	pids := pool.ActiveHelperPIDs()
	if len(pids) != 1 || pids[0] <= 0 {
		t.Fatalf("expected 1 active helper PID, got %v", pids)
	}
	wantPID := pids[0]

	for i, streamKey := range []string{"asset:10:rev:1:h264:v", "asset:10:rev:1:h264:v", "asset:99:rev:2:h264:v"} {
		jobID := fmt.Sprintf("job-%d", i)
		payload := helperwire.JobStartPayload{
			JobID:            jobID,
			StreamKey:        streamKey,
			Mode:             "window_cmaf",
			InputMode:        "demux_stream",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "h264",
			SourceCodec:      "h264",
			SourceBitDepth:   8,
			TargetBitDepth:   8,
		}

		var gotOut []byte
		err := pool.RunJob(context.Background(), payload, bytes.NewReader([]byte("synthetic-demux-bytes")), func(r io.Reader) (bool, error) {
			b, rerr := io.ReadAll(r)
			gotOut = b
			return false, rerr
		})
		if err != nil {
			t.Fatalf("RunJob %s: %v", jobID, err)
		}
		wantOut := "OUT:" + jobID + ":" + streamKey
		if string(gotOut) != wantOut {
			t.Fatalf("output = %q, want %q", string(gotOut), wantOut)
		}
		if gotPID := pool.LastHelperPID(); gotPID != wantPID {
			t.Fatalf("helper PID = %d, want reused PID %d", gotPID, wantPID)
		}
	}

	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read mock log: %v", err)
	}
	logText := string(rawLog)
	if !strings.Contains(logText, "HELLO pid=") || !strings.Contains(logText, "lane=interactive") {
		t.Fatalf("expected OpHello with lane=interactive in log:\n%s", logText)
	}
	if !strings.Contains(logText, "stream_key=asset:10:rev:1:h264:v") || !strings.Contains(logText, "stream_key=asset:99:rev:2:h264:v") {
		t.Fatalf("expected propagated stream_key entries in log:\n%s", logText)
	}

	st := pool.Stats()
	if !st.Enabled || st.Lane != helperwire.LaneInteractive || st.JobsServed != 3 || st.WarmReady != 1 || st.Busy != 0 || st.Respawns != 0 {
		t.Fatalf("unexpected pool stats: %+v", st)
	}
}

func TestPoolRunJobWithFDsReadOnlyFileAndPipeOutput(t *testing.T) {
	pool, _ := newMockPool(t, 1, 256, false, time.Second)

	mediaPath := filepath.Join(t.TempDir(), "sample.mkv")
	if err := os.WriteFile(mediaPath, []byte("PREFIX-ZERO-COPY-PREAD-PAYLOAD"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	f, err := os.Open(mediaPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer f.Close()

	// 1. Metadata-only probe (wantOutput=false, read-only inFile passed via SCM_RIGHTS).
	resRaw, err := pool.RunJobWithFDs(
		context.Background(),
		helperwire.JobKindProbe,
		map[string]any{"offset": 7, "length": 15},
		f,
		nil,
		false,
		nil,
	)
	if err != nil {
		t.Fatalf("RunJobWithFDs probe: %v", err)
	}
	var parsed struct {
		Lane string `json:"lane"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(resRaw, &parsed); err != nil {
		t.Fatalf("unmarshal probe result %q: %v", string(resRaw), err)
	}
	if parsed.Lane != helperwire.LaneInteractive || parsed.Text != "ZERO-COPY-PREAD" {
		t.Fatalf("unexpected probe result: %+v", parsed)
	}

	// 2. Both read-only inFile AND streaming output pipe.
	var streamed []byte
	resRaw2, err := pool.RunJobWithFDs(
		context.Background(),
		helperwire.JobKindProbe,
		map[string]any{"offset": 23, "length": 7},
		f,
		nil,
		true,
		func(r io.Reader) (bool, error) {
			b, rerr := io.ReadAll(r)
			streamed = b
			return false, rerr
		},
	)
	if err != nil {
		t.Fatalf("RunJobWithFDs probe+out: %v", err)
	}
	if string(streamed) != "PAYLOAD" || !strings.Contains(string(resRaw2), `"PAYLOAD"`) {
		t.Fatalf("streamed=%q res=%s, want PAYLOAD", string(streamed), string(resRaw2))
	}
}

func TestPoolInstantControlCancelUnderBulkDataTraffic(t *testing.T) {
	pool, _ := newMockPool(t, 1, 256, false, time.Second)
	initialPID := pool.ActiveHelperPIDs()[0]

	// Large synthetic input stream pumping continuously on the per-job input pipe.
	bulkInput := bytes.NewReader(bytes.Repeat([]byte{0x5A}, 8<<20))

	jobCtx, jobCancel := context.WithCancel(context.Background())
	defer jobCancel()

	var cancelAt time.Time
	err := pool.RunJob(jobCtx, helperwire.JobStartPayload{
		JobID:            "cancel-under-bulk-1",
		StreamKey:        "asset:7:seek",
		Mode:             "window_cmaf",
		InputMode:        "demux_stream",
		VideoStreamIndex: 0,
		AudioStreamIndex: -1,
		VideoCodec:       "h264",
		SourceCodec:      "h264",
	}, bulkInput, func(r io.Reader) (bool, error) {
		buf := make([]byte, 32)
		n, rerr := r.Read(buf)
		if rerr != nil || n == 0 {
			return false, rerr
		}
		cancelAt = time.Now()
		jobCancel()
		return false, context.Canceled
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("RunJob error = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(cancelAt); elapsed > 300*time.Millisecond {
		t.Fatalf("control-socket cancel under bulk data took %s, want <= 300ms", elapsed)
	}

	st := pool.Stats()
	if st.FastCancels != 1 || st.Respawns != 0 || st.WarmReady != 1 || st.Busy != 0 {
		t.Fatalf("expected clean fast cancel keeping helper warm, got %+v", st)
	}
	if got := pool.LastHelperPID(); got != initialPID {
		t.Fatalf("helper PID changed from %d to %d after fast cancel", initialPID, got)
	}
}

func TestPoolWedgedHelperKilledRespawnedNoGoroutineLeak(t *testing.T) {
	const cancelTimeout = 150 * time.Millisecond
	pool, _ := newMockPool(t, 1, 256, false, cancelTimeout)
	wedgedPID := pool.ActiveHelperPIDs()[0]

	runtime.GC()
	baseGoroutines := runtime.NumGoroutine()

	jobCtx, jobCancel := context.WithCancel(context.Background())
	defer jobCancel()

	err := pool.RunJob(jobCtx, helperwire.JobStartPayload{
		JobID:            "wedge-1",
		Mode:             "window_cmaf",
		InputMode:        "demux_stream",
		VideoStreamIndex: 0,
		AudioStreamIndex: -1,
		VideoCodec:       "h264",
		SourceCodec:      "h264",
	}, bytes.NewReader(bytes.Repeat([]byte{0xEE}, 4<<20)), func(r io.Reader) (bool, error) {
		buf := make([]byte, 16)
		_, _ = r.Read(buf)
		jobCancel()
		return false, context.Canceled
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("RunJob wedged error = %v, want context.Canceled", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st := pool.Stats()
		pids := pool.ActiveHelperPIDs()
		if st.Busy == 0 && st.WarmReady == 1 && st.Respawns >= 1 && len(pids) == 1 && pids[0] != wedgedPID {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	pids := pool.ActiveHelperPIDs()
	if len(pids) != 1 || pids[0] == wedgedPID {
		t.Fatalf("expected freshly respawned helper != %d, got %v (stats=%+v)", wedgedPID, pids, pool.Stats())
	}

	// Verify goroutine count returns near baseline.
	gDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(gDeadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baseGoroutines+2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("goroutine count = %d, baseline = %d (possible leak)", runtime.NumGoroutine(), baseGoroutines)
}

func TestPoolErrorsWhenHelperAbsentOrDeclines(t *testing.T) {
	t.Run("helper binary absent returns ErrHelperUnavailable without touching input", func(t *testing.T) {
		pool := New(Config{
			HelperBin: "",
			Hardware:  testVAAPIMatrix(false),
			Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err := pool.Start(context.Background()); err != nil {
			t.Fatalf("empty HelperBin Start: %v", err)
		}
		defer pool.Close(context.Background())

		in := bytes.NewReader([]byte("must-not-be-read"))
		err := pool.RunJob(context.Background(), helperwire.JobStartPayload{
			JobID:            "absent-1",
			Mode:             "window_cmaf",
			InputMode:        "demux_stream",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "h264",
		}, in, func(r io.Reader) (bool, error) {
			t.Fatal("consumeOutput should not be called when helper is absent")
			return false, nil
		})
		if !errors.Is(err, ErrHelperUnavailable) {
			t.Fatalf("err = %v, want ErrHelperUnavailable", err)
		}
		if in.Len() != len("must-not-be-read") {
			t.Fatalf("input reader was consumed: remaining=%d", in.Len())
		}
	})

	t.Run("helper OpErr returns JobError and keeps helper warm", func(t *testing.T) {
		pool, _ := newMockPool(t, 1, 256, false, time.Second)
		err := pool.RunJob(context.Background(), helperwire.JobStartPayload{
			JobID:            "fallback-1",
			Mode:             "window_cmaf",
			InputMode:        "range_url",
			InputURL:         "http://127.0.0.1:9999/media.mkv",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "h264",
			SourceCodec:      "h264",
		}, nil, func(r io.Reader) (bool, error) {
			_, rerr := io.ReadAll(r)
			return false, rerr
		})
		var jobErr JobError
		if !errors.As(err, &jobErr) || jobErr.Code != "unsupported" {
			t.Fatalf("err = %v, want JobError{Code: unsupported}", err)
		}
		st := pool.Stats()
		if st.WarmReady != 1 || st.Respawns != 0 {
			t.Fatalf("expected warm helper retained after OpErr, got %+v", st)
		}
	})

	t.Run("OpErr arriving before consumer EOF error still returns JobError", func(t *testing.T) {
		pool, _ := newMockPool(t, 1, 256, false, time.Second)
		err := pool.RunJob(context.Background(), helperwire.JobStartPayload{
			JobID:            "fallback-ctrl-first",
			Mode:             "window_cmaf",
			InputMode:        "range_url",
			InputURL:         "http://127.0.0.1:9999/media.mkv",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "h264",
			SourceCodec:      "h264",
		}, nil, func(r io.Reader) (bool, error) {
			var buf [16]byte
			_, rerr := r.Read(buf[:])
			// Delay returning the consumer EOF error so OpErr is processed first.
			time.Sleep(25 * time.Millisecond)
			if rerr == nil {
				rerr = io.EOF
			}
			return false, fmt.Errorf("read cmaf init: %w", rerr)
		})
		var jobErr JobError
		if !errors.As(err, &jobErr) || jobErr.Code != "unsupported" {
			t.Fatalf("err = %v, want JobError{Code: unsupported}", err)
		}
		st := pool.Stats()
		if st.WarmReady != 1 || st.Respawns != 0 {
			t.Fatalf("expected warm helper retained after ctrl-first OpErr, got %+v", st)
		}
	})
}

func TestSeparateLanePoolsIsolation(t *testing.T) {
	tmpDir := t.TempDir()
	logPath := filepath.Join(tmpDir, "dual-lane.log")
	t.Setenv(envWantGPUPoolMock, "1")
	t.Setenv(envGPUPoolMockLog, logPath)

	baseCfg := Config{
		HelperBin:      os.Args[0],
		HelperArgs:     []string{"-test.run=^TestGPUPoolMockHelper$"},
		PoolSize:       1,
		StartupTimeout: 5 * time.Second,
		CancelTimeout:  time.Second,
		CacheDir:       filepath.Join(tmpDir, "cache"),
		Hardware:       testVAAPIMatrix(false),
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	interactiveCfg := baseCfg
	interactiveCfg.Lane = helperwire.LaneInteractive
	backgroundCfg := baseCfg
	backgroundCfg.Lane = helperwire.LaneBackground

	interactivePool := New(interactiveCfg)
	backgroundPool := New(backgroundCfg)
	startCtx, startCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer startCancel()
	if err := interactivePool.Start(startCtx); err != nil {
		t.Fatalf("interactivePool.Start: %v", err)
	}
	if err := backgroundPool.Start(startCtx); err != nil {
		t.Fatalf("backgroundPool.Start: %v", err)
	}
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		_ = backgroundPool.Close(closeCtx)
		_ = interactivePool.Close(closeCtx)
	}()

	ist, bst := interactivePool.Stats(), backgroundPool.Stats()
	if ist.Lane != helperwire.LaneInteractive || ist.WarmReady != 1 ||
		bst.Lane != helperwire.LaneBackground || bst.WarmReady != 1 {
		t.Fatalf("unexpected initial lane stats: interactive=%+v background=%+v", ist, bst)
	}

	// Occupy the single background helper with a blocking job.
	bgCtx, bgCancel := context.WithCancel(context.Background())
	bgDone := make(chan error, 1)
	go func() {
		_, err := backgroundPool.RunJobWithFDs(
			bgCtx,
			helperwire.JobKindProbe,
			map[string]any{"block": true},
			nil,
			nil,
			false,
			nil,
		)
		bgDone <- err
	}()

	// Wait until the background slot is busy.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if backgroundPool.Stats().Busy == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if backgroundPool.Stats().Busy != 1 {
		bgCancel()
		t.Fatalf("expected background lane to be busy, stats=%+v", backgroundPool.Stats())
	}

	// Interactive lane must still execute immediately without being starved.
	mediaPath := filepath.Join(tmpDir, "interactive.bin")
	if err := os.WriteFile(mediaPath, []byte("FAST-SEEK"), 0o600); err != nil {
		bgCancel()
		t.Fatalf("WriteFile: %v", err)
	}
	f, err := os.Open(mediaPath)
	if err != nil {
		bgCancel()
		t.Fatalf("Open: %v", err)
	}
	defer f.Close()

	resRaw, err := interactivePool.RunJobWithFDs(
		context.Background(),
		helperwire.JobKindProbe,
		map[string]any{"offset": 0, "length": 9},
		f,
		nil,
		false,
		nil,
	)
	if err != nil {
		bgCancel()
		t.Fatalf("interactive job while background busy failed: %v", err)
	}
	if !strings.Contains(string(resRaw), `"lane":"interactive"`) || !strings.Contains(string(resRaw), `"text":"FAST-SEEK"`) {
		bgCancel()
		t.Fatalf("unexpected interactive result: %s", string(resRaw))
	}

	// Cancel background job and verify clean fast-cancel recovery.
	bgCancel()
	if err := <-bgDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("background cancel err = %v, want context.Canceled", err)
	}

	ist, bst = interactivePool.Stats(), backgroundPool.Stats()
	if ist.JobsServed != 1 || bst.FastCancels != 1 || bst.WarmReady != 1 {
		t.Fatalf("unexpected final lane stats: interactive=%+v background=%+v", ist, bst)
	}
}

func TestPoolConfigurableAcquireWaitQueuesBurst(t *testing.T) {
	newSingleSlotPool := func(t *testing.T, acquireWait time.Duration) *Pool {
		t.Helper()
		tmpDir := t.TempDir()
		t.Setenv(envWantGPUPoolMock, "1")
		t.Setenv(envGPUPoolMockLog, filepath.Join(tmpDir, "mock.log"))
		pool := New(Config{
			HelperBin:        os.Args[0],
			HelperArgs:       []string{"-test.run=^TestGPUPoolMockHelper$"},
			PoolSize:         1,
			MaxJobsPerHelper: 256,
			StartupTimeout:   5 * time.Second,
			CancelTimeout:    time.Second,
			AcquireWait:      acquireWait,
			CacheDir:         filepath.Join(tmpDir, "cache"),
			Hardware:         testVAAPIMatrix(false),
			Logger:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		startCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := pool.Start(startCtx); err != nil {
			t.Fatalf("pool.Start: %v", err)
		}
		t.Cleanup(func() {
			closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer closeCancel()
			_ = pool.Close(closeCtx)
		})
		return pool
	}

	t.Run("default 250ms AcquireWait queues concurrent burst on warm helper", func(t *testing.T) {
		pool := newSingleSlotPool(t, 0) // defaults to 250ms

		firstDone := make(chan error, 1)
		go func() {
			firstDone <- pool.RunJob(context.Background(), helperwire.JobStartPayload{
				JobID:            "slow-80ms-1",
				StreamKey:        "burst:1",
				Mode:             "window_cmaf",
				InputMode:        "demux_stream",
				VideoStreamIndex: 0,
				AudioStreamIndex: -1,
				VideoCodec:       "h264",
				SourceCodec:      "h264",
			}, bytes.NewReader([]byte("in-1")), func(r io.Reader) (bool, error) {
				_, rerr := io.ReadAll(r)
				return false, rerr
			})
		}()

		// Wait until the single warm helper is busy.
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			if pool.Stats().Busy == 1 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if pool.Stats().Busy != 1 {
			t.Fatalf("expected helper to be busy before second caller arrives, stats=%+v", pool.Stats())
		}

		var secondOut []byte
		err2 := pool.RunJob(context.Background(), helperwire.JobStartPayload{
			JobID:            "fast-2",
			StreamKey:        "burst:2",
			Mode:             "window_cmaf",
			InputMode:        "demux_stream",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "h264",
			SourceCodec:      "h264",
		}, bytes.NewReader([]byte("in-2")), func(r io.Reader) (bool, error) {
			b, rerr := io.ReadAll(r)
			secondOut = b
			return false, rerr
		})
		if err2 != nil {
			t.Fatalf("second concurrent RunJob should wait and succeed on warm pool, got: %v", err2)
		}
		if string(secondOut) != "OUT:fast-2:burst:2" {
			t.Fatalf("secondOut = %q, want %q", string(secondOut), "OUT:fast-2:burst:2")
		}
		if err1 := <-firstDone; err1 != nil {
			t.Fatalf("first RunJob failed: %v", err1)
		}

		st := pool.Stats()
		if st.JobsServed != 2 {
			t.Fatalf("expected 2 warm jobs, got %+v", st)
		}
	})

	t.Run("short AcquireWait returns ErrPoolBusy when single helper stays busy", func(t *testing.T) {
		pool := newSingleSlotPool(t, 20*time.Millisecond)

		firstDone := make(chan error, 1)
		go func() {
			firstDone <- pool.RunJob(context.Background(), helperwire.JobStartPayload{
				JobID:            "slow-80ms-2",
				StreamKey:        "burst:3",
				Mode:             "window_cmaf",
				InputMode:        "demux_stream",
				VideoStreamIndex: 0,
				AudioStreamIndex: -1,
				VideoCodec:       "h264",
				SourceCodec:      "h264",
			}, bytes.NewReader([]byte("in-3")), func(r io.Reader) (bool, error) {
				_, rerr := io.ReadAll(r)
				return false, rerr
			})
		}()

		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			if pool.Stats().Busy == 1 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}

		err2 := pool.RunJob(context.Background(), helperwire.JobStartPayload{
			JobID:            "fast-timeout",
			StreamKey:        "burst:4",
			Mode:             "window_cmaf",
			InputMode:        "demux_stream",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "h264",
			SourceCodec:      "h264",
		}, bytes.NewReader([]byte("in-4")), func(r io.Reader) (bool, error) {
			_, rerr := io.ReadAll(r)
			return false, rerr
		})
		if !errors.Is(err2, ErrPoolBusy) {
			t.Fatalf("expected ErrPoolBusy with 20ms AcquireWait, got: %v", err2)
		}
		if err1 := <-firstDone; err1 != nil {
			t.Fatalf("first RunJob failed: %v", err1)
		}
		if st := pool.Stats(); st.JobsServed != 1 {
			t.Fatalf("expected 1 served job, got %+v", st)
		}
	})
}

func TestSingleSlotCancelAndCrashRecovery(t *testing.T) {
	pool, _ := newMockPool(t, 1, 256, false, 2*time.Second)
	initialPIDs := pool.ActiveHelperPIDs()
	if len(initialPIDs) != 1 {
		t.Fatalf("expected 1 helper PID, got %v", initialPIDs)
	}
	initialPID := initialPIDs[0]

	// 1. Cancel an active job cleanly: same warm PID is retained and serves the next job.
	cancelCtx, cancel := context.WithCancel(context.Background())
	chunkSeen := make(chan struct{}, 1)
	err := pool.RunJob(cancelCtx, helperwire.JobStartPayload{
		JobID:            "cancel-under-bulk-single",
		StreamKey:        "recover:1",
		Mode:             "window_cmaf",
		InputMode:        "demux_stream",
		VideoStreamIndex: 0,
		AudioStreamIndex: -1,
		VideoCodec:       "h264",
		SourceCodec:      "h264",
	}, bytes.NewReader([]byte("bulk-in")), func(r io.Reader) (bool, error) {
		buf := make([]byte, 16)
		if _, rerr := r.Read(buf); rerr == nil {
			select {
			case chunkSeen <- struct{}{}:
			default:
			}
			cancel()
		}
		_, rerr := io.ReadAll(r)
		return false, rerr
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled job err = %v, want context.Canceled", err)
	}
	if st := pool.Stats(); st.FastCancels != 1 || st.Respawns != 0 || st.WarmReady != 1 {
		t.Fatalf("expected fast cancel without respawn, got %+v", st)
	}
	if gotPID := pool.LastHelperPID(); gotPID != initialPID {
		t.Fatalf("cancel ran on PID %d, want %d", gotPID, initialPID)
	}

	// 2. Crash the single helper mid-job: pool retires it, respawns a fresh PID,
	//    and recovers cleanly for the next job.
	crashErr := pool.RunJob(context.Background(), helperwire.JobStartPayload{
		JobID:            "crash",
		StreamKey:        "recover:1",
		Mode:             "window_cmaf",
		InputMode:        "demux_stream",
		VideoStreamIndex: 0,
		AudioStreamIndex: -1,
		VideoCodec:       "h264",
		SourceCodec:      "h264",
	}, bytes.NewReader([]byte("crash-in")), func(r io.Reader) (bool, error) {
		_, rerr := io.ReadAll(r)
		return false, rerr
	})
	if crashErr == nil {
		t.Fatal("expected IPC error from crashed helper")
	}

	var recoveredOut []byte
	if err := pool.RunJob(context.Background(), helperwire.JobStartPayload{
		JobID:            "ok-after-crash",
		StreamKey:        "recover:1",
		Mode:             "window_cmaf",
		InputMode:        "demux_stream",
		VideoStreamIndex: 0,
		AudioStreamIndex: -1,
		VideoCodec:       "h264",
		SourceCodec:      "h264",
	}, bytes.NewReader([]byte("ok-in")), func(r io.Reader) (bool, error) {
		var rerr error
		recoveredOut, rerr = io.ReadAll(r)
		return false, rerr
	}); err != nil {
		t.Fatalf("post-crash recovery RunJob failed: %v", err)
	}
	if string(recoveredOut) != "OUT:ok-after-crash:recover:1" {
		t.Fatalf("recoveredOut = %q, want OUT:ok-after-crash:recover:1", string(recoveredOut))
	}
	if newPID := pool.LastHelperPID(); newPID == 0 || newPID == initialPID {
		t.Fatalf("expected fresh respawned PID != %d, got %d", initialPID, newPID)
	}
	if st := pool.Stats(); st.Respawns < 1 || st.WarmReady != 1 || st.Busy != 0 {
		t.Fatalf("unexpected post-recovery stats: %+v", st)
	}
}

func TestHelperSupportsJobDolbyVisionPreserveHDR(t *testing.T) {
	// VAAPI matrix WITHOUT Vulkan libplacebo: HDR10-compatible DoVi (P8.1 / P7)
	// with PreserveHDR=true must be supported without requiring libplacebo, while
	// DoVi P5 (IPTPQc2, non-HDR10-compatible) cannot preserve HDR and must require
	// Vulkan libplacebo tone-mapping.
	vaapiNoPlacebo := hwspec.HardwareMatrix{
		Backend:    hwspec.BackendVAAPI,
		DevicePath: "/dev/dri/renderD128",
		Decode:     []hwspec.CodecCap{{Codec: "hevc", MaxBitDepth: 10, Chroma: []string{hwspec.Chroma420}}},
		Encode:     []hwspec.CodecCap{{Codec: "hevc", MaxBitDepth: 10, Chroma: []string{hwspec.Chroma420}}},
		Filters:    hwspec.FilterCap{ScaleVAAPI: true, VulkanLibplacebo: false},
	}
	ready := &helperwire.ReadyPayload{HWBackend: hwspec.BackendVAAPI, HWContextWarm: true}

	p81 := helperwire.JobStartPayload{
		Mode:             "window_cmaf",
		VideoCodec:       "hevc",
		TargetBitDepth:   10,
		SourceCodec:      "hevc",
		SourceBitDepth:   10,
		SourceHDR:        hwspec.HDRDolbyVision,
		DVProfile:        8,
		DVBLCompatID:     1,
		PreserveHDR:      true,
		AudioStreamIndex: -1,
	}
	if !HelperSupportsJob(p81, vaapiNoPlacebo, ready) {
		t.Fatal("expected HelperSupportsJob=true for DoVi P8.1 PreserveHDR=true on VAAPI without libplacebo")
	}

	p5 := p81
	p5.DVProfile = 5
	p5.DVBLCompatID = 0
	if HelperSupportsJob(p5, vaapiNoPlacebo, ready) {
		t.Fatal("expected HelperSupportsJob=false for DoVi P5 without Vulkan libplacebo")
	}
}

func TestHelperSupportsJobInterlacedAndVideoToolbox(t *testing.T) {
	baseInterlaced := helperwire.JobStartPayload{
		Mode:             "window_cmaf",
		VideoCodec:       "h264",
		SourceCodec:      "h264",
		SourceBitDepth:   8,
		TargetBitDepth:   8,
		SourceInterlaced: true,
		AudioStreamIndex: -1,
	}

	cases := []struct {
		name    string
		payload helperwire.JobStartPayload
		hw      hwspec.HardwareMatrix
		ready   *helperwire.ReadyPayload
		want    bool
	}{
		{
			name:    "interlaced software",
			payload: baseInterlaced,
			hw:      hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
			want:    true,
		},
		{
			name:    "interlaced vaapi without external filter graph",
			payload: baseInterlaced,
			hw:      testVAAPIMatrix(false),
			ready:   &helperwire.ReadyPayload{HWBackend: hwspec.BackendVAAPI, HWContextWarm: true},
			want:    true,
		},
		{
			name:    "interlaced vaapi with VulkanYadif enabled stays supported without Vulkan filter",
			payload: baseInterlaced,
			hw: func() hwspec.HardwareMatrix {
				m := testVAAPIMatrix(false)
				m.Filters.VulkanYadif = true
				return m
			}(),
			ready: &helperwire.ReadyPayload{HWBackend: hwspec.BackendVAAPI, HWContextWarm: true},
			want:  true,
		},
		{
			name: "interlaced HDR10 with explicit Vulkan filter rejected",
			payload: func() helperwire.JobStartPayload {
				p := baseInterlaced
				p.SourceHDR = hwspec.HDR10
				p.FilterBackend = hwspec.BackendVulkan
				return p
			}(),
			hw:    testVAAPIMatrix(false),
			ready: &helperwire.ReadyPayload{HWBackend: hwspec.BackendVAAPI, HWContextWarm: true},
			want:  false,
		},
		{
			name: "bitmap PGS burn subtitle codec supported",
			payload: func() helperwire.JobStartPayload {
				p := baseInterlaced
				p.SourceInterlaced = false
				p.BurnSubtitleCodec = "pgs"
				return p
			}(),
			hw:   testVAAPIMatrix(false),
			want: true,
		},
		{
			name: "bitmap VobSub burn subtitle codec supported",
			payload: func() helperwire.JobStartPayload {
				p := baseInterlaced
				p.SourceInterlaced = false
				p.BurnSubtitleCodec = "vobsub"
				return p
			}(),
			hw:   testVAAPIMatrix(false),
			want: true,
		},
		{
			name: "bitmap DVB burn subtitle codec supported",
			payload: func() helperwire.JobStartPayload {
				p := baseInterlaced
				p.SourceInterlaced = false
				p.BurnSubtitleCodec = "dvb_subtitle"
				return p
			}(),
			hw:   testVAAPIMatrix(false),
			want: true,
		},
		{
			name: "unknown bitmap burn subtitle codec rejected",
			payload: func() helperwire.JobStartPayload {
				p := baseInterlaced
				p.SourceInterlaced = false
				p.BurnSubtitleCodec = "xsub"
				return p
			}(),
			hw:   testVAAPIMatrix(false),
			want: false,
		},
		{
			name: "interlaced cuda",
			payload: func() helperwire.JobStartPayload {
				p := baseInterlaced
				p.DecodeBackend = hwspec.BackendCUDA
				p.FilterBackend = hwspec.BackendCUDA
				p.EncodeBackend = hwspec.BackendNVENC
				return p
			}(),
			hw:    hwspec.HardwareMatrix{Backend: hwspec.BackendCUDA},
			ready: &helperwire.ReadyPayload{HWBackend: hwspec.BackendCUDA, HWContextWarm: true},
			want:  true,
		},
		{
			name: "interlaced qsv",
			payload: func() helperwire.JobStartPayload {
				p := baseInterlaced
				p.DecodeBackend = hwspec.BackendQSV
				p.FilterBackend = hwspec.BackendQSV
				p.EncodeBackend = hwspec.BackendQSV
				return p
			}(),
			hw:    hwspec.HardwareMatrix{Backend: hwspec.BackendQSV},
			ready: &helperwire.ReadyPayload{HWBackend: hwspec.BackendQSV, HWContextWarm: true},
			want:  true,
		},
		{
			name: "interlaced videotoolbox h264",
			payload: func() helperwire.JobStartPayload {
				p := baseInterlaced
				p.DecodeBackend = hwspec.BackendVideoToolbox
				p.EncodeBackend = hwspec.BackendVideoToolbox
				return p
			}(),
			hw:    hwspec.HardwareMatrix{Backend: hwspec.BackendVideoToolbox},
			ready: &helperwire.ReadyPayload{HWBackend: hwspec.BackendVideoToolbox, HWContextWarm: true},
			want:  true,
		},
		{
			name: "native vulkan video progressive and interlaced supported when warm",
			payload: func() helperwire.JobStartPayload {
				p := baseInterlaced
				p.DecodeBackend = hwspec.BackendVulkan
				p.FilterBackend = hwspec.BackendVulkan
				p.EncodeBackend = hwspec.BackendVulkan
				return p
			}(),
			hw: hwspec.HardwareMatrix{
				Backend: hwspec.BackendVulkan,
				Decode:  []hwspec.CodecCap{{Codec: "h264", MaxBitDepth: 8, Chroma: []string{hwspec.Chroma420}}},
				Encode:  []hwspec.CodecCap{{Codec: "h264", MaxBitDepth: 8, Chroma: []string{hwspec.Chroma420}}},
				Filters: hwspec.FilterCap{VulkanLibplacebo: true, VulkanYadif: true},
			},
			ready: &helperwire.ReadyPayload{HWBackend: hwspec.BackendVulkan, HWContextWarm: true},
			want:  true,
		},
		{
			name: "native vulkan video 10-bit HEVC PreserveHDR auto-selected end-to-end",
			payload: helperwire.JobStartPayload{
				Mode:             "window_cmaf",
				VideoCodec:       "hevc",
				SourceCodec:      "hevc",
				SourceBitDepth:   10,
				TargetBitDepth:   10,
				SourceHDR:        hwspec.HDR10,
				PreserveHDR:      true,
				AudioStreamIndex: -1,
			},
			hw: hwspec.HardwareMatrix{
				Backend: hwspec.BackendVulkan,
				Decode:  []hwspec.CodecCap{{Codec: "hevc", MaxBitDepth: 10, Chroma: []string{hwspec.Chroma420}}},
				Encode:  []hwspec.CodecCap{{Codec: "hevc", MaxBitDepth: 10, Chroma: []string{hwspec.Chroma420}}},
				Filters: hwspec.FilterCap{VulkanLibplacebo: true, VulkanYadif: true},
			},
			ready: &helperwire.ReadyPayload{HWBackend: hwspec.BackendVulkan, HWContextWarm: true},
			want:  true,
		},
		{
			name: "native vulkan video interlaced -> software AV1 fallback supported",
			payload: helperwire.JobStartPayload{
				Mode:             "window_cmaf",
				VideoCodec:       "av1",
				SourceCodec:      "h264",
				SourceBitDepth:   8,
				TargetBitDepth:   8,
				SourceInterlaced: true,
				AudioStreamIndex: -1,
			},
			hw: hwspec.HardwareMatrix{
				Backend: hwspec.BackendVulkan,
				Decode:  []hwspec.CodecCap{{Codec: "h264", MaxBitDepth: 8, Chroma: []string{hwspec.Chroma420}}},
				Encode:  []hwspec.CodecCap{{Codec: "h264", MaxBitDepth: 8, Chroma: []string{hwspec.Chroma420}}},
				Filters: hwspec.FilterCap{VulkanLibplacebo: true, VulkanYadif: true},
			},
			ready: &helperwire.ReadyPayload{HWBackend: hwspec.BackendVulkan, HWContextWarm: true},
			want:  true,
		},
		{
			name: "progressive videotoolbox hevc auto-selected via HardwareMatrix",
			payload: helperwire.JobStartPayload{
				Mode:             "window_cmaf",
				VideoCodec:       "hevc",
				SourceCodec:      "hevc",
				AudioStreamIndex: -1,
			},
			hw: hwspec.HardwareMatrix{
				Backend: hwspec.BackendVideoToolbox,
				Decode:  []hwspec.CodecCap{{Codec: "hevc", MaxBitDepth: 10, Chroma: []string{hwspec.Chroma420}}},
				Encode:  []hwspec.CodecCap{{Codec: "hevc", MaxBitDepth: 10}},
			},
			ready: &helperwire.ReadyPayload{HWBackend: hwspec.BackendVideoToolbox, HWContextWarm: true},
			want:  true,
		},
		{
			name: "videotoolbox av1 unsupported",
			payload: helperwire.JobStartPayload{
				Mode:             "window_cmaf",
				VideoCodec:       "av1",
				SourceCodec:      "h264",
				EncodeBackend:    "videotoolbox",
				AudioStreamIndex: -1,
			},
			hw:   hwspec.HardwareMatrix{Backend: "videotoolbox"},
			want: false,
		},
		{
			name: "videotoolbox backend mismatch with vaapi helper",
			payload: helperwire.JobStartPayload{
				Mode:             "window_cmaf",
				VideoCodec:       "h264",
				SourceCodec:      "h264",
				EncodeBackend:    "videotoolbox",
				AudioStreamIndex: -1,
			},
			hw:    hwspec.HardwareMatrix{Backend: "videotoolbox"},
			ready: &helperwire.ReadyPayload{HWBackend: hwspec.BackendVAAPI, HWContextWarm: true},
			want:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := HelperSupportsJob(tc.payload, tc.hw, tc.ready)
			if got != tc.want {
				t.Fatalf("HelperSupportsJob = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPoolSessionAffinityAndLRUEviction(t *testing.T) {
	ctx := context.Background()
	p := New(Config{
		HelperBin:   "/bin/true",
		PoolSize:    3,
		AcquireWait: 100 * time.Millisecond,
	})
	defer func() {
		p.poolCancel()
	}()

	h1 := &warmHelper{pid: 101}
	h2 := &warmHelper{pid: 102}
	h3 := &warmHelper{pid: 103}
	if !p.addHelper(h1, false) || !p.addHelper(h2, false) || !p.addHelper(h3, false) {
		t.Fatalf("failed to seed idle helpers")
	}

	lease := slotLease{lane: helperwire.LaneInteractive, stateful: true}

	// 1. Cold acquisitions bind distinct streams to cold helpers without eviction.
	a, err := p.acquireHelper(ctx, lease, "stream-A")
	if err != nil || a.pid != 101 {
		t.Fatalf("stream-A cold acquire got helper=%v err=%v, want 101", a, err)
	}
	p.releaseHelper(a, lease, false)

	b, err := p.acquireHelper(ctx, lease, "stream-B")
	if err != nil || b.pid != 102 {
		t.Fatalf("stream-B cold acquire got helper=%v err=%v, want 102", b, err)
	}
	p.releaseHelper(b, lease, false)

	c, err := p.acquireHelper(ctx, lease, "stream-C")
	if err != nil || c.pid != 103 {
		t.Fatalf("stream-C cold acquire got helper=%v err=%v, want 103", c, err)
	}
	p.releaseHelper(c, lease, false)

	// 2. Re-acquiring stream-A must hit h1 (exact affinity), moving h1 to MRU tail.
	a2, err := p.acquireHelper(ctx, lease, "stream-A")
	if err != nil || a2.pid != 101 {
		t.Fatalf("stream-A affinity hit got pid=%d err=%v, want 101", a2.pid, err)
	}
	p.releaseHelper(a2, lease, false)

	// Idle LRU order is now: [h2 (stream-B, oldest), h3 (stream-C), h1 (stream-A, MRU)].
	// 3. A new stream-D must evict LRU h2 (stream-B), preserving h3 and h1.
	d, err := p.acquireHelper(ctx, lease, "stream-D")
	if err != nil || d.pid != 102 {
		t.Fatalf("stream-D LRU eviction got pid=%d err=%v, want 102 (oldest)", d.pid, err)
	}
	p.releaseHelper(d, lease, false)

	// 4. Directed affinity handoff under saturation: when all helpers are busy and
	//    both stream-E and stream-A are queued, releasing h1 (warm for stream-A)
	//    hands h1 directly to stream-A with zero grace-wait sleep.
	aBusy, err := p.acquireHelper(ctx, lease, "stream-A")
	if err != nil || aBusy.pid != 101 {
		t.Fatalf("stream-A busy acquire got pid=%d err=%v, want 101", aBusy.pid, err)
	}
	cBusy, err := p.acquireHelper(ctx, lease, "stream-C")
	if err != nil || cBusy.pid != 103 {
		t.Fatalf("stream-C busy acquire got pid=%d err=%v, want 103", cBusy.pid, err)
	}
	dBusy, err := p.acquireHelper(ctx, lease, "stream-D")
	if err != nil || dBusy.pid != 102 {
		t.Fatalf("stream-D busy acquire got pid=%d err=%v, want 102", dBusy.pid, err)
	}
	eDone := make(chan *warmHelper, 1)
	aDone := make(chan *warmHelper, 1)
	go func() {
		h, _ := p.acquireHelper(ctx, lease, "stream-E")
		eDone <- h
	}()
	// Wait until stream-E is queued ahead of stream-A.
	for p.waiting.Load() < 1 {
		time.Sleep(time.Millisecond)
	}
	go func() {
		h, _ := p.acquireHelper(ctx, lease, "stream-A")
		aDone <- h
	}()
	for p.waiting.Load() < 2 {
		time.Sleep(time.Millisecond)
	}
	p.releaseHelper(aBusy, lease, false)
	aNext := <-aDone
	if aNext == nil || aNext.pid != 101 {
		t.Fatalf("stream-A directed handoff got %+v, want pid 101", aNext)
	}
	p.releaseHelper(cBusy, lease, false)
	eNext := <-eDone
	if eNext == nil || eNext.pid != 103 {
		t.Fatalf("stream-E FIFO handoff got %+v, want pid 103", eNext)
	}
	p.releaseHelper(aNext, lease, false)
	p.releaseHelper(eNext, lease, false)
	p.releaseHelper(dBusy, lease, false)

	st := p.Stats()
	if st.SessionHits != 5 {
		t.Fatalf("SessionHits=%d want 5", st.SessionHits)
	}
	if st.SessionMisses != 5 {
		t.Fatalf("SessionMisses=%d want 5", st.SessionMisses)
	}
}

func TestPoolProcessIsolatedFaultDomainsConcurrencyAndCrash(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socketpair helper test")
	}

	logPath := filepath.Join(t.TempDir(), "isolated.log")
	t.Setenv(envWantGPUPoolMock, "1")
	t.Setenv(envGPUPoolMockLog, logPath)

	// 4x1 isolated helper pool (`1 Process = 1 Fault Domain`).
	pool := New(Config{
		HelperBin:          os.Args[0],
		HelperArgs:         []string{"-test.run=TestGPUPoolMockHelper"},
		PoolSize:           4,
		MaxJobsPerHelper:   16,
		StartupTimeout:     5 * time.Second,
		CancelTimeout:      2 * time.Second,
		AcquireWait:        2 * time.Second,
		RespawnBaseBackoff: 10 * time.Millisecond,
		RespawnMaxBackoff:  50 * time.Millisecond,
		Hardware:           hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
		Logger:             slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err := pool.Start(context.Background()); err != nil {
		t.Fatalf("pool.Start: %v", err)
	}
	defer func() { _ = pool.Close(context.Background()) }()

	st := pool.Stats()
	if st.HelperProcesses != 4 || st.PoolSize != 4 || st.WarmReady != 4 {
		t.Fatalf("initial isolated stats = %+v, want procs=4 pool=4 warm=4", st)
	}
	initialPIDs := make(map[int]struct{}, 4)
	for _, pid := range pool.ActiveHelperPIDs() {
		initialPIDs[pid] = struct{}{}
	}
	if len(initialPIDs) != 4 {
		t.Fatalf("expected 4 distinct helper PIDs, got %v", initialPIDs)
	}

	// 1. Run 4 jobs concurrently across the 4 isolated processes.
	// Each sleeps 120ms; running sequentially would take >=480ms, parallel ~120ms.
	t0 := time.Now()
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			jid := fmt.Sprintf("sleep-%d", idx)
			var got string
			err := pool.RunJob(context.Background(), helperwire.JobStartPayload{
				JobID:      jid,
				StreamKey:  fmt.Sprintf("stream-%d", idx),
				Mode:       "window_cmaf",
				InputMode:  "local_file",
				VideoCodec: "h264",
			}, nil, func(r io.Reader) (bool, error) {
				b, rerr := io.ReadAll(r)
				got = string(b)
				return false, rerr
			})
			if err != nil {
				errs <- fmt.Errorf("job %s: %w", jid, err)
				return
			}
			if got != "ok:"+jid {
				errs <- fmt.Errorf("job %s output=%q, want ok:%s", jid, got, jid)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if elapsed := time.Since(t0); elapsed >= 420*time.Millisecond {
		t.Fatalf("4 concurrent jobs on 4 isolated helpers took %s, expected parallel execution (<420ms)", elapsed)
	}

	// 2. Crash fault isolation: crashing one helper process MUST NOT disrupt a
	// sibling in-flight job on another helper process, and must respawn only 1 process.
	siblingDone := make(chan error, 1)
	go func() {
		var got string
		err := pool.RunJob(context.Background(), helperwire.JobStartPayload{
			JobID:      "sleep-sibling",
			StreamKey:  "sibling-stream",
			Mode:       "window_cmaf",
			InputMode:  "local_file",
			VideoCodec: "h264",
		}, nil, func(r io.Reader) (bool, error) {
			b, rerr := io.ReadAll(r)
			got = string(b)
			return false, rerr
		})
		if err == nil && got != "ok:sleep-sibling" {
			err = fmt.Errorf("sibling got %q", got)
		}
		siblingDone <- err
	}()
	time.Sleep(25 * time.Millisecond)

	crashErr := pool.RunJob(context.Background(), helperwire.JobStartPayload{
		JobID:      "crash",
		StreamKey:  "crash-stream",
		Mode:       "window_cmaf",
		InputMode:  "local_file",
		VideoCodec: "h264",
	}, nil, func(r io.Reader) (bool, error) {
		_, rerr := io.ReadAll(r)
		return false, rerr
	})
	if crashErr == nil {
		t.Fatal("expected IPC error from crashed helper")
	}
	if err := <-siblingDone; err != nil {
		t.Fatalf("sibling job on isolated helper must survive peer crash, got err = %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	recovered := false
	for time.Now().Before(deadline) {
		cur := pool.Stats()
		pids := pool.ActiveHelperPIDs()
		if cur.Busy == 0 && cur.WarmReady == 4 && cur.HelperProcesses == 4 && cur.Respawns == 1 && len(pids) == 4 {
			survivors := 0
			for _, pid := range pids {
				if _, ok := initialPIDs[pid]; ok {
					survivors++
				}
			}
			if survivors == 3 {
				recovered = true
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !recovered {
		t.Fatalf("isolated crash recovery did not preserve 3 healthy helpers + respawn 1: stats=%+v pids=%v", pool.Stats(), pool.ActiveHelperPIDs())
	}
}

func TestPoolShadowSpawnRecyclingNoBlackout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("AF_UNIX socketpair helper pool requires Unix")
	}

	logPath := filepath.Join(t.TempDir(), "shadow-spawn.log")
	t.Setenv(envWantGPUPoolMock, "1")
	t.Setenv(envGPUPoolMockLog, logPath)

	// 2x1 helper pool with MaxJobsPerHelper=1: while helper A is busy, completing
	// a job on helper B triggers immediate shadow-spawn replacement so subsequent
	// jobs execute on a fresh PID without waiting for helper A (zero blackout).
	pool := New(Config{
		HelperBin:          os.Args[0],
		HelperArgs:         []string{"-test.run=TestGPUPoolMockHelper"},
		PoolSize:           2,
		MaxJobsPerHelper:   1,
		StartupTimeout:     5 * time.Second,
		CancelTimeout:      2 * time.Second,
		AcquireWait:        2 * time.Second,
		RespawnBaseBackoff: 10 * time.Millisecond,
		RespawnMaxBackoff:  50 * time.Millisecond,
		Hardware:           hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
		Logger:             slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err := pool.Start(context.Background()); err != nil {
		t.Fatalf("pool.Start: %v", err)
	}
	defer func() { _ = pool.Close(context.Background()) }()

	initialPIDList := pool.ActiveHelperPIDs()
	if len(initialPIDList) != 2 {
		t.Fatalf("expected 2 initial helper PIDs, got %v", initialPIDList)
	}
	initialPIDs := map[int]struct{}{
		initialPIDList[0]: {},
		initialPIDList[1]: {},
	}

	// Occupy one helper with a long-running job until explicitly canceled.
	holdCtx, cancelHold := context.WithCancel(context.Background())
	defer cancelHold()
	holdDone := make(chan error, 1)
	go func() {
		holdDone <- pool.RunJob(holdCtx, helperwire.JobStartPayload{
			JobID:      "hold-until-cancel",
			StreamKey:  "hold-stream",
			Mode:       "window_cmaf",
			InputMode:  "local_file",
			VideoCodec: "h264",
		}, nil, func(r io.Reader) (bool, error) {
			_, rerr := io.ReadAll(r)
			return false, rerr
		})
	}()

	// Wait until the held job is actively busy.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if pool.Stats().Busy == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if pool.Stats().Busy != 1 {
		t.Fatalf("expected busy=1 for held job, got stats=%+v", pool.Stats())
	}

	// Run a quick job on the second helper; completing it hits MaxJobsPerHelper=1.
	if err := pool.RunJob(context.Background(), helperwire.JobStartPayload{
		JobID:      "trigger-drain",
		StreamKey:  "trigger-stream",
		Mode:       "window_cmaf",
		InputMode:  "local_file",
		VideoCodec: "h264",
	}, nil, func(r io.Reader) (bool, error) {
		b, rerr := io.ReadAll(r)
		if rerr != nil {
			return false, rerr
		}
		if string(b) != "ok:trigger-drain" {
			return false, fmt.Errorf("unexpected output %q", string(b))
		}
		return false, nil
	}); err != nil {
		t.Fatalf("trigger job failed: %v", err)
	}
	drainedPID := pool.LastHelperPID()

	// Shadow-spawn MUST bring a brand-new helper online into idleList BEFORE
	// hold-until-cancel finishes (zero blackout).
	var shadowPID int
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st := pool.Stats()
		pids := pool.ActiveHelperPIDs()
		if st.WarmReady == 1 && st.Respawns == 1 {
			for _, pid := range pids {
				if _, isInitial := initialPIDs[pid]; !isInitial {
					shadowPID = pid
					break
				}
			}
			if shadowPID != 0 {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if shadowPID == 0 {
		t.Fatalf("shadow replacement helper did not become ready while peer was busy: stats=%+v pids=%v initialPIDs=%v",
			pool.Stats(), pool.ActiveHelperPIDs(), initialPIDList)
	}

	// Run a fresh job WHILE hold-until-cancel is STILL running; it must execute on shadowPID.
	if err := pool.RunJob(context.Background(), helperwire.JobStartPayload{
		JobID:      "served-by-shadow",
		StreamKey:  "shadow-stream",
		Mode:       "window_cmaf",
		InputMode:  "local_file",
		VideoCodec: "h264",
	}, nil, func(r io.Reader) (bool, error) {
		b, rerr := io.ReadAll(r)
		if rerr != nil {
			return false, rerr
		}
		if string(b) != "ok:served-by-shadow" {
			return false, fmt.Errorf("unexpected output %q", string(b))
		}
		return false, nil
	}); err != nil {
		t.Fatalf("job on shadow helper failed while peer still busy: %v", err)
	}
	if got := pool.LastHelperPID(); got != shadowPID {
		t.Fatalf("expected new job to run on shadow PID %d, ran on PID %d", shadowPID, got)
	}

	cancelHold()
	if err := <-holdDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("held job err = %v, want context.Canceled", err)
	}

	deadline = time.Now().Add(3 * time.Second)
	settled := false
	for time.Now().Before(deadline) {
		st := pool.Stats()
		pids := pool.ActiveHelperPIDs()
		hasDrained := false
		for _, pid := range pids {
			if pid == drainedPID {
				hasDrained = true
			}
		}
		if !hasDrained && st.Busy == 0 && st.HelperProcesses == 2 && st.WarmReady == 2 {
			settled = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !settled {
		t.Fatalf("recycled pool did not settle cleanly: stats=%+v pids=%v drainedPID=%d",
			pool.Stats(), pool.ActiveHelperPIDs(), drainedPID)
	}
}

func TestPoolElasticScaleToZeroAndIdleReap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("AF_UNIX socketpair helper pool requires Unix")
	}

	logPath := filepath.Join(t.TempDir(), "elastic-zero.log")
	t.Setenv(envWantGPUPoolMock, "1")
	t.Setenv(envGPUPoolMockLog, logPath)

	pool := New(Config{
		HelperBin:         os.Args[0],
		HelperArgs:        []string{"-test.run=TestGPUPoolMockHelper"},
		Lane:              helperwire.LaneBackground,
		PoolSize:          2,
		MinWarmProcs:      0,
		IdleReapTimeout:   120 * time.Millisecond,
		StartupTimeout:    5 * time.Second,
		CancelTimeout:     2 * time.Second,
		AcquireWait:       3 * time.Second,
		Hardware:          hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
		Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err := pool.Start(context.Background()); err != nil {
		t.Fatalf("pool.Start: %v", err)
	}
	defer func() { _ = pool.Close(context.Background()) }()

	// Scale-to-zero must start with 0 resident helpers.
	if st := pool.Stats(); st.HelperProcesses != 0 || st.WarmReady != 0 {
		t.Fatalf("expected 0 helpers at idle start, got %+v", st)
	}

	// Burst two concurrent jobs -> must lazily scale up to 2 helpers.
	holdCtx, cancelHold := context.WithCancel(context.Background())
	holdDone := make(chan error, 1)
	go func() {
		holdDone <- pool.RunJob(holdCtx, helperwire.JobStartPayload{
			JobID:      "cancel-under-bulk-1",
			StreamKey:  "bg-1",
			Mode:       "window_cmaf",
			InputMode:  "local_file",
			VideoCodec: "h264",
		}, nil, func(r io.Reader) (bool, error) {
			_, rerr := io.ReadAll(r)
			return false, rerr
		})
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if pool.Stats().Busy == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if pool.Stats().Busy != 1 {
		cancelHold()
		t.Fatalf("expected first on-demand helper busy, got %+v", pool.Stats())
	}

	if err := pool.RunJob(context.Background(), helperwire.JobStartPayload{
		JobID:      "slow-80ms-second",
		StreamKey:  "bg-2",
		Mode:       "window_cmaf",
		InputMode:  "local_file",
		VideoCodec: "h264",
	}, nil, func(r io.Reader) (bool, error) {
		b, rerr := io.ReadAll(r)
		if rerr != nil {
			return false, rerr
		}
		if string(b) != "OUT:slow-80ms-second:bg-2" {
			return false, fmt.Errorf("unexpected output %q", string(b))
		}
		return false, nil
	}); err != nil {
		cancelHold()
		t.Fatalf("second concurrent on-demand job failed: %v", err)
	}
	if st := pool.Stats(); st.HelperProcesses != 2 {
		cancelHold()
		t.Fatalf("expected scale-up to 2 helpers, got %+v", st)
	}

	cancelHold()
	if err := <-holdDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("held job err = %v, want context.Canceled", err)
	}

	// Wait for idle reaper to reclaim both helpers back to 0.
	deadline = time.Now().Add(3 * time.Second)
	reaped := false
	for time.Now().Before(deadline) {
		st := pool.Stats()
		if st.HelperProcesses == 0 && st.WarmReady == 0 && st.Busy == 0 {
			reaped = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !reaped {
		t.Fatalf("expected scale-to-zero idle reap to 0 helpers, got %+v", pool.Stats())
	}

	// Re-spawn cleanly on next job after scale-to-zero.
	if err := pool.RunJob(context.Background(), helperwire.JobStartPayload{
		JobID:      "slow-80ms-reap",
		StreamKey:  "bg-3",
		Mode:       "window_cmaf",
		InputMode:  "local_file",
		VideoCodec: "h264",
	}, nil, func(r io.Reader) (bool, error) {
		b, rerr := io.ReadAll(r)
		if rerr != nil {
			return false, rerr
		}
		if string(b) != "OUT:slow-80ms-reap:bg-3" {
			return false, fmt.Errorf("unexpected output %q", string(b))
		}
		return false, nil
	}); err != nil {
		t.Fatalf("post-reap job failed: %v", err)
	}
}

func TestPoolElasticMinWarmKeptAfterBurstReap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("AF_UNIX socketpair helper pool requires Unix")
	}

	logPath := filepath.Join(t.TempDir(), "elastic-min1.log")
	t.Setenv(envWantGPUPoolMock, "1")
	t.Setenv(envGPUPoolMockLog, logPath)

	pool := New(Config{
		HelperBin:         os.Args[0],
		HelperArgs:        []string{"-test.run=TestGPUPoolMockHelper"},
		Lane:              helperwire.LaneInteractive,
		PoolSize:          2,
		MinWarmProcs:      1,
		IdleReapTimeout:   120 * time.Millisecond,
		StartupTimeout:    5 * time.Second,
		CancelTimeout:     2 * time.Second,
		AcquireWait:       3 * time.Second,
		Hardware:          hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
		Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err := pool.Start(context.Background()); err != nil {
		t.Fatalf("pool.Start: %v", err)
	}
	defer func() { _ = pool.Close(context.Background()) }()

	// Must start with exactly 1 pre-warmed helper (MinWarmProcs=1, PoolSize=2).
	if st := pool.Stats(); st.HelperProcesses != 1 || st.WarmReady != 1 {
		t.Fatalf("expected 1 pre-warmed helper at start, got %+v", st)
	}

	// Burst to 2 helpers concurrently.
	holdCtx, cancelHold := context.WithCancel(context.Background())
	holdDone := make(chan error, 1)
	go func() {
		holdDone <- pool.RunJob(holdCtx, helperwire.JobStartPayload{
			JobID:      "cancel-under-bulk-2",
			StreamKey:  "int-1",
			Mode:       "window_cmaf",
			InputMode:  "local_file",
			VideoCodec: "h264",
		}, nil, func(r io.Reader) (bool, error) {
			_, rerr := io.ReadAll(r)
			return false, rerr
		})
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if pool.Stats().Busy == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := pool.RunJob(context.Background(), helperwire.JobStartPayload{
		JobID:      "slow-80ms-int-2",
		StreamKey:  "int-2",
		Mode:       "window_cmaf",
		InputMode:  "local_file",
		VideoCodec: "h264",
	}, nil, func(r io.Reader) (bool, error) {
		_, rerr := io.ReadAll(r)
		return false, rerr
	}); err != nil {
		cancelHold()
		t.Fatalf("burst interactive job failed: %v", err)
	}
	if st := pool.Stats(); st.HelperProcesses != 2 {
		cancelHold()
		t.Fatalf("expected burst to 2 helpers, got %+v", st)
	}

	cancelHold()
	<-holdDone

	// Idle reaper must reclaim the 2nd burst helper and retain exactly MinWarmProcs=1.
	deadline = time.Now().Add(3 * time.Second)
	settled := false
	for time.Now().Before(deadline) {
		st := pool.Stats()
		if st.HelperProcesses == 1 && st.WarmReady == 1 && st.Busy == 0 {
			settled = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !settled {
		t.Fatalf("expected reap back to MinWarmProcs=1, got %+v", pool.Stats())
	}
	// Hold another 250ms (> 2x IdleReapTimeout) to verify the 1 warm helper is never reaped.
	time.Sleep(250 * time.Millisecond)
	if st := pool.Stats(); st.HelperProcesses != 1 || st.WarmReady != 1 {
		t.Fatalf("expected MinWarmProcs=1 helper preserved across idle windows, got %+v", st)
	}
}

type blockingUntilClosedReader struct {
	ch        chan struct{}
	closeOnce sync.Once
}

func newBlockingUntilClosedReader() *blockingUntilClosedReader {
	return &blockingUntilClosedReader{ch: make(chan struct{})}
}

func (b *blockingUntilClosedReader) Read(_ []byte) (int, error) {
	<-b.ch
	return 0, io.EOF
}

func (b *blockingUntilClosedReader) Close() error {
	b.closeOnce.Do(func() { close(b.ch) })
	return nil
}

func TestRunJobCancelAndIPCErrorDoNotHangOnStuckInputReader(t *testing.T) {
	t.Setenv(envWantGPUPoolMock, "1")
	pool := New(Config{
		HelperBin:      os.Args[0],
		HelperArgs:     []string{"-test.run=^TestGPUPoolMockHelper$", "--"},
		PoolSize:       1,
		StartupTimeout: 5 * time.Second,
		CancelTimeout:  500 * time.Millisecond,
		CacheDir:       filepath.Join(t.TempDir(), "cache"),
		Hardware:       hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := pool.Start(ctx); err != nil {
		t.Fatalf("pool.Start: %v", err)
	}
	defer pool.Close(context.Background())

	// 1. Stuck input.Read during OpCancel must return promptly AND keep helper warm.
	stuck1 := newBlockingUntilClosedReader()
	defer stuck1.Close()

	jobCtx, jobCancel := context.WithCancel(ctx)
	t0 := time.Now()
	err := pool.RunJob(jobCtx, helperwire.JobStartPayload{
		JobID:      "cancel-under-bulk-stuck",
		Mode:       "window_cmaf",
		InputMode:  "demux_stream",
		VideoCodec: "h264",
	}, stuck1, func(r io.Reader) (bool, error) {
		buf := make([]byte, 32)
		_, _ = r.Read(buf)
		jobCancel()
		return false, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel RunJob err = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(t0); elapsed > 2*time.Second {
		t.Fatalf("cancel RunJob blocked for %s on stuck input reader", elapsed)
	}
	if st := pool.Stats(); st.Respawns != 0 || st.FastCancels != 1 {
		t.Fatalf("expected warm fast cancel without respawn, got %+v", st)
	}
	_ = stuck1.Close()

	// 2. Stuck input.Read during helper crash (handleIPCError) must return promptly without hanging.
	stuck2 := newBlockingUntilClosedReader()
	defer stuck2.Close()

	t1 := time.Now()
	err = pool.RunJob(ctx, helperwire.JobStartPayload{
		JobID:      "crash-now-stuck",
		Mode:       "window_cmaf",
		InputMode:  "demux_stream",
		VideoCodec: "h264",
	}, stuck2, func(r io.Reader) (bool, error) {
		_, rerr := io.ReadAll(r)
		return false, rerr
	})
	if err == nil || !strings.Contains(err.Error(), "gpu helper IPC failed") {
		t.Fatalf("crash RunJob err = %v, want gpu helper IPC failed", err)
	}
	if elapsed := time.Since(t1); elapsed > 2*time.Second {
		t.Fatalf("crash RunJob blocked for %s on stuck input reader", elapsed)
	}
	_ = stuck2.Close()
}

func TestRunJobPassesOSFileFDDirectlyForInputModeFD(t *testing.T) {
	t.Setenv(envWantGPUPoolMock, "1")
	pool := New(Config{
		HelperBin:      os.Args[0],
		HelperArgs:     []string{"-test.run=^TestGPUPoolMockHelper$", "--"},
		PoolSize:       1,
		StartupTimeout: 5 * time.Second,
		CancelTimeout:  time.Second,
		CacheDir:       filepath.Join(t.TempDir(), "cache"),
		Hardware:       hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := pool.Start(ctx); err != nil {
		t.Fatalf("pool.Start: %v", err)
	}
	defer pool.Close(context.Background())

	mediaPath := filepath.Join(t.TempDir(), "confined.mkv")
	if err := os.WriteFile(mediaPath, []byte("CONFINED-ROOT-BYTES"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	f, err := os.Open(mediaPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer f.Close()

	var got string
	if err := pool.RunJob(ctx, helperwire.JobStartPayload{
		JobID:      "echo-in-fd",
		Mode:       "window_cmaf",
		InputMode:  "fd",
		InputURL:   "",
		VideoCodec: "h264",
	}, f, func(r io.Reader) (bool, error) {
		b, rerr := io.ReadAll(r)
		got = string(b)
		return false, rerr
	}); err != nil {
		t.Fatalf("RunJob(fd): %v", err)
	}
	if got != "ECHO:fd::CONFINED-ROOT-BYTES" {
		t.Fatalf("RunJob(fd) output = %q, want %q", got, "ECHO:fd::CONFINED-ROOT-BYTES")
	}
}

func TestProbeHardwareWithHelperFallbackToSoftware(t *testing.T) {
	if hw, _ := ProbeHardwareWithHelper(context.Background(), "/nonexistent/goby-media-worker-xyz", hwspec.BackendVAAPI, "/dev/dri/renderD128"); hw.Backend != hwspec.BackendSoftware {
		t.Fatalf("missing helper backend = %q, want software", hw.Backend)
	}
	if hw, _ := ProbeHardwareWithHelper(context.Background(), "", hwspec.BackendSoftware, ""); hw.Backend != hwspec.BackendSoftware {
		t.Fatalf("software backend = %q, want software", hw.Backend)
	}
}

func TestPoolCloseConcurrentWithRetirementAndRespawn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("AF_UNIX socketpair helper pool requires Unix")
	}

	t.Setenv(envWantGPUPoolMock, "1")
	t.Setenv(envGPUPoolMockLog, filepath.Join(t.TempDir(), "close-race.log"))

	for round := 0; round < 6; round++ {
		pool := New(Config{
			HelperBin:          os.Args[0],
			HelperArgs:         []string{"-test.run=^TestGPUPoolMockHelper$", "--"},
			PoolSize:           3,
			MaxJobsPerHelper:   1, // force retirement + respawn on every normal completion
			StartupTimeout:     5 * time.Second,
			CancelTimeout:      2 * time.Second,
			AcquireWait:        500 * time.Millisecond,
			RespawnBaseBackoff: 5 * time.Millisecond,
			RespawnMaxBackoff:  25 * time.Millisecond,
			Hardware:           hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
			Logger:             slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err := pool.Start(context.Background()); err != nil {
			t.Fatalf("round %d pool.Start: %v", round, err)
		}

		var (
			pidMu   sync.Mutex
			seenPID = make(map[int]struct{})
		)
		recordPIDs := func() {
			pidMu.Lock()
			for _, pid := range pool.ActiveHelperPIDs() {
				if pid > 0 {
					seenPID[pid] = struct{}{}
				}
			}
			if pid := pool.LastHelperPID(); pid > 0 {
				seenPID[pid] = struct{}{}
			}
			pidMu.Unlock()
		}
		recordPIDs()

		var jobWG sync.WaitGroup
		for i := 0; i < 6; i++ {
			jobWG.Add(1)
			go func(idx int) {
				defer jobWG.Done()
				jobID := fmt.Sprintf("ok-close-%d-%d", round, idx)
				if idx%3 == 0 {
					jobID = "crash"
				}
				_ = pool.RunJob(context.Background(), helperwire.JobStartPayload{
					JobID:      jobID,
					StreamKey:  fmt.Sprintf("close-stream-%d", idx),
					Mode:       "window_cmaf",
					InputMode:  "local_file",
					VideoCodec: "h264",
				}, nil, func(r io.Reader) (bool, error) {
					_, rerr := io.ReadAll(r)
					return false, rerr
				})
				recordPIDs()
			}(i)
		}

		// Close concurrently while jobs are completing, crashing, retiring, and respawning.
		time.Sleep(time.Duration(round%3) * 10 * time.Millisecond)
		recordPIDs()

		closeCtx, cancelClose := context.WithTimeout(context.Background(), 5*time.Second)
		closeErr := pool.Close(closeCtx)
		cancelClose()
		jobWG.Wait()
		if closeErr != nil {
			t.Fatalf("round %d pool.Close: %v", round, closeErr)
		}

		if rem := pool.ActiveHelperPIDs(); len(rem) != 0 {
			t.Fatalf("round %d helpers still registered after Close: %v", round, rem)
		}
		if st := pool.Stats(); st.HelperProcesses != 0 {
			t.Fatalf("round %d HelperProcesses=%d after Close, want 0", round, st.HelperProcesses)
		}
		for pid := range seenPID {
			if err := syscall.Kill(pid, 0); err == nil {
				t.Fatalf("round %d helper pid %d still alive after Close returned nil", round, pid)
			}
		}
	}
}


