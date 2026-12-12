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
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/ffmpeg"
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
	appendLog(fmt.Sprintf("HELLO pid=%d lane=%s reverse_hwmap=%v max_jobs=%d", os.Getpid(), hello.Lane, hello.VAAPIVulkanReverseHWMap, hello.MaxConcurrentJobs))

	if hello.MaxConcurrentJobs > 1 {
		return runMultiSessionMockHelper(conn, hello, appendLog)
	}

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
			appendLog(fmt.Sprintf("JOB id=%s pid=%d lane=%s stream_key=%s reverse_hwmap=%v has_in=%v",
				job.JobID, os.Getpid(), hello.Lane, job.StreamKey, job.VAAPIVulkanReverseHWMap, inFD != nil))

			switch {
			case strings.HasPrefix(job.JobID, "fallback-"):
				closeJobFDs()
				_ = conn.Send(helperwire.Message{
					Op:         helperwire.OpErr,
					ID:         item.msg.ID,
					JobID:      job.JobID,
					Code:       "unsupported",
					Message:    "declined by mock helper",
					FallbackOK: true,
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

func testVAAPIMatrix(reverseHWMap bool) ffmpeg.HardwareMatrix {
	return ffmpeg.HardwareMatrix{
		Backend:    ffmpeg.BackendVAAPI,
		DevicePath: "/dev/dri/renderD128",
		Decode:     []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8, Chroma: []string{ffmpeg.Chroma420}}},
		Encode:     []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8, Chroma: []string{ffmpeg.Chroma420}}},
		Filters: ffmpeg.FilterCap{
			ScaleVAAPI:              true,
			VulkanLibplacebo:        true,
			VAAPIVulkanReverseHWMap: reverseHWMap,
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
			JobID:                   jobID,
			StreamKey:               streamKey,
			Mode:                    "window_cmaf",
			InputMode:               "demux_stream",
			VideoStreamIndex:        0,
			AudioStreamIndex:        -1,
			VideoCodec:              "h264",
			SourceCodec:             "h264",
			SourceBitDepth:          8,
			TargetBitDepth:          8,
			VAAPIVulkanReverseHWMap: true,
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
	if !strings.Contains(logText, "HELLO pid=") || !strings.Contains(logText, "lane=interactive") || !strings.Contains(logText, "reverse_hwmap=true") {
		t.Fatalf("expected OpHello with lane=interactive & reverse_hwmap=true in log:\n%s", logText)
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

func TestPoolFallbackWhenHelperAbsentOrDeclines(t *testing.T) {
	t.Run("helper binary absent returns ErrFallbackRequired without touching input", func(t *testing.T) {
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
		if !errors.Is(err, ErrFallbackRequired) {
			t.Fatalf("err = %v, want ErrFallbackRequired", err)
		}
		if in.Len() != len("must-not-be-read") {
			t.Fatalf("input reader was consumed before fallback: remaining=%d", in.Len())
		}
	})

	t.Run("range_url helper FallbackOK returns ErrFallbackRequired and keeps helper warm", func(t *testing.T) {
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
		if !errors.Is(err, ErrFallbackRequired) {
			t.Fatalf("err = %v, want ErrFallbackRequired", err)
		}
		st := pool.Stats()
		if st.FallbackJobs != 1 || st.WarmReady != 1 || st.Respawns != 0 {
			t.Fatalf("expected warm helper retained after FallbackOK, got %+v", st)
		}
	})
}

func TestDualLaneEngineIsolation(t *testing.T) {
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

	engine := NewDualLaneEngine(DualLaneConfig{
		Interactive: baseCfg,
		Background:  baseCfg,
	})
	startCtx, startCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer startCancel()
	if err := engine.Start(startCtx); err != nil {
		t.Fatalf("engine.Start: %v", err)
	}
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		_ = engine.Close(closeCtx)
	}()

	st := engine.Stats()
	if st.Interactive.Lane != helperwire.LaneInteractive || st.Interactive.WarmReady != 1 ||
		st.Background.Lane != helperwire.LaneBackground || st.Background.WarmReady != 1 {
		t.Fatalf("unexpected initial dual-lane stats: %+v", st)
	}

	// Occupy the single background helper with a blocking job.
	bgCtx, bgCancel := context.WithCancel(context.Background())
	bgDone := make(chan error, 1)
	go func() {
		_, err := engine.Background().RunJobWithFDs(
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
		if engine.Background().Stats().Busy == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if engine.Background().Stats().Busy != 1 {
		bgCancel()
		t.Fatalf("expected background lane to be busy, stats=%+v", engine.Background().Stats())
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

	resRaw, err := engine.Interactive().RunJobWithFDs(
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

	finalStats := engine.Stats()
	if finalStats.Interactive.JobsServed != 1 || finalStats.Background.FastCancels != 1 || finalStats.Background.WarmReady != 1 {
		t.Fatalf("unexpected final dual-lane stats: %+v", finalStats)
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
		if st.JobsServed != 2 || st.FallbackJobs != 0 {
			t.Fatalf("expected 2 warm jobs and 0 fallbacks, got %+v", st)
		}
	})

	t.Run("short AcquireWait falls back when single helper stays busy", func(t *testing.T) {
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
		if !errors.Is(err2, ErrFallbackRequired) {
			t.Fatalf("expected ErrFallbackRequired with 20ms AcquireWait, got: %v", err2)
		}
		if err1 := <-firstDone; err1 != nil {
			t.Fatalf("first RunJob failed: %v", err1)
		}
		if st := pool.Stats(); st.FallbackJobs != 1 || st.JobsServed != 1 {
			t.Fatalf("expected 1 served and 1 fallback, got %+v", st)
		}
	})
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
		hw      ffmpeg.HardwareMatrix
		ready   *helperwire.ReadyPayload
		want    bool
	}{
		{
			name:    "interlaced software",
			payload: baseInterlaced,
			hw:      ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware},
			want:    true,
		},
		{
			name:    "interlaced vaapi without external filter graph",
			payload: baseInterlaced,
			hw:      testVAAPIMatrix(false),
			ready:   &helperwire.ReadyPayload{HWBackend: ffmpeg.BackendVAAPI, HWContextWarm: true},
			want:    true,
		},
		{
			name: "interlaced vaapi supported when external filter graph has yadif",
			payload: func() helperwire.JobStartPayload {
				p := baseInterlaced
				p.FilterGraph = "yadif=0:-1:1"
				return p
			}(),
			hw:   testVAAPIMatrix(false),
			want: true,
		},
		{
			name:    "interlaced vaapi with VulkanYadif enabled stays supported without Vulkan filter",
			payload: baseInterlaced,
			hw: func() ffmpeg.HardwareMatrix {
				m := testVAAPIMatrix(false)
				m.Filters.VulkanYadif = true
				return m
			}(),
			ready: &helperwire.ReadyPayload{HWBackend: ffmpeg.BackendVAAPI, HWContextWarm: true},
			want:  true,
		},
		{
			name: "interlaced HDR10 with explicit Vulkan filter rejected",
			payload: func() helperwire.JobStartPayload {
				p := baseInterlaced
				p.SourceHDR = ffmpeg.HDR10
				p.FilterBackend = ffmpeg.BackendVulkan
				return p
			}(),
			hw:    testVAAPIMatrix(false),
			ready: &helperwire.ReadyPayload{HWBackend: ffmpeg.BackendVAAPI, HWContextWarm: true},
			want:  false,
		},
		{
			name: "bitmap overlay filter graph rejected",
			payload: func() helperwire.JobStartPayload {
				p := baseInterlaced
				p.FilterGraph = "overlay=0:0"
				return p
			}(),
			hw:   testVAAPIMatrix(false),
			want: false,
		},
		{
			name: "bitmap PGS burn subtitle codec rejected",
			payload: func() helperwire.JobStartPayload {
				p := baseInterlaced
				p.SourceInterlaced = false
				p.BurnSubtitleCodec = "pgs"
				return p
			}(),
			hw:   testVAAPIMatrix(false),
			want: false,
		},
		{
			name: "interlaced cuda",
			payload: func() helperwire.JobStartPayload {
				p := baseInterlaced
				p.DecodeBackend = ffmpeg.BackendCUDA
				p.FilterBackend = ffmpeg.BackendCUDA
				p.EncodeBackend = ffmpeg.BackendNVENC
				return p
			}(),
			hw:    ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendCUDA},
			ready: &helperwire.ReadyPayload{HWBackend: ffmpeg.BackendCUDA, HWContextWarm: true},
			want:  true,
		},
		{
			name: "interlaced qsv",
			payload: func() helperwire.JobStartPayload {
				p := baseInterlaced
				p.DecodeBackend = ffmpeg.BackendQSV
				p.FilterBackend = ffmpeg.BackendQSV
				p.EncodeBackend = ffmpeg.BackendQSV
				return p
			}(),
			hw:    ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendQSV},
			ready: &helperwire.ReadyPayload{HWBackend: ffmpeg.BackendQSV, HWContextWarm: true},
			want:  true,
		},
		{
			name: "interlaced videotoolbox h264",
			payload: func() helperwire.JobStartPayload {
				p := baseInterlaced
				p.DecodeBackend = ffmpeg.BackendVideoToolbox
				p.EncodeBackend = ffmpeg.BackendVideoToolbox
				return p
			}(),
			hw:    ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendVideoToolbox},
			ready: &helperwire.ReadyPayload{HWBackend: ffmpeg.BackendVideoToolbox, HWContextWarm: true},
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
			hw: ffmpeg.HardwareMatrix{
				Backend: ffmpeg.BackendVideoToolbox,
				Decode:  []ffmpeg.CodecCap{{Codec: "hevc", MaxBitDepth: 10, Chroma: []string{ffmpeg.Chroma420}}},
				Encode:  []ffmpeg.CodecCap{{Codec: "hevc", MaxBitDepth: 10}},
			},
			ready: &helperwire.ReadyPayload{HWBackend: ffmpeg.BackendVideoToolbox, HWContextWarm: true},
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
			hw:   ffmpeg.HardwareMatrix{Backend: "videotoolbox"},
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
			hw:    ffmpeg.HardwareMatrix{Backend: "videotoolbox"},
			ready: &helperwire.ReadyPayload{HWBackend: ffmpeg.BackendVAAPI, HWContextWarm: true},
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
	if !p.addIdleHelper(h1) || !p.addIdleHelper(h2) || !p.addIdleHelper(h3) {
		t.Fatalf("failed to seed idle helpers")
	}

	// 1. Cold acquisitions bind distinct streams to cold helpers without eviction.
	a, ok := p.acquireSlotForStream(ctx, "stream-A")
	if !ok || a.helper.pid != 101 {
		t.Fatalf("stream-A cold acquire got slot=%v ok=%v, want 101", a, ok)
	}
	p.releaseSlot(a, false, false)

	b, ok := p.acquireSlotForStream(ctx, "stream-B")
	if !ok || b.helper.pid != 102 {
		t.Fatalf("stream-B cold acquire got slot=%v ok=%v, want 102", b, ok)
	}
	p.releaseSlot(b, false, false)

	c, ok := p.acquireSlotForStream(ctx, "stream-C")
	if !ok || c.helper.pid != 103 {
		t.Fatalf("stream-C cold acquire got slot=%v ok=%v, want 103", c, ok)
	}
	p.releaseSlot(c, false, false)

	// 2. Re-acquiring stream-A must hit h1 (exact affinity), moving h1 to MRU tail.
	a2, ok := p.acquireSlotForStream(ctx, "stream-A")
	if !ok || a2.helper.pid != 101 {
		t.Fatalf("stream-A affinity hit got pid=%d ok=%v, want 101", a2.helper.pid, ok)
	}
	p.releaseSlot(a2, false, false)

	// Idle LRU order is now: [h2 (stream-B, oldest), h3 (stream-C), h1 (stream-A, MRU)].
	// 3. A new stream-D must evict LRU h2 (stream-B), preserving h3 and h1.
	d, ok := p.acquireSlotForStream(ctx, "stream-D")
	if !ok || d.helper.pid != 102 {
		t.Fatalf("stream-D LRU eviction got pid=%d ok=%v, want 102 (oldest)", d.helper.pid, ok)
	}
	p.releaseSlot(d, false, false)

	// 4. Affinity grace wait: while stream-A is busy on h1 (simulating OpCancel in
	// flight), a concurrent seek for stream-A waits briefly for h1 instead of
	// stealing h3 or h2.
	aBusy, ok := p.acquireSlotForStream(ctx, "stream-A")
	if !ok || aBusy.helper.pid != 101 {
		t.Fatalf("stream-A busy acquire got pid=%d, want 101", aBusy.helper.pid)
	}
	go func() {
		time.Sleep(3 * time.Millisecond)
		p.releaseSlot(aBusy, false, false)
	}()
	aNext, ok := p.acquireSlotForStream(ctx, "stream-A")
	if !ok || aNext.helper.pid != 101 {
		t.Fatalf("stream-A grace-wait acquire got pid=%d ok=%v, want 101", aNext.helper.pid, ok)
	}
	p.releaseSlot(aNext, false, false)

	st := p.Stats()
	if st.SessionHits != 3 {
		t.Fatalf("SessionHits=%d want 3", st.SessionHits)
	}
	if st.SessionMisses != 4 {
		t.Fatalf("SessionMisses=%d want 4", st.SessionMisses)
	}
}

func runMultiSessionMockHelper(conn *helperwire.Conn, hello helperwire.Message, appendLog func(string)) int {
	if err := conn.Send(helperwire.Message{
		Op:                helperwire.OpReady,
		PID:               os.Getpid(),
		HWBackend:         hello.HWBackend,
		HWDevice:          hello.HWDevice,
		HWContextWarm:     true,
		LibavVersion:      "gpupool-mock/multisession",
		SupportedJobs:     []string{helperwire.JobKindTranscode, helperwire.JobKindProbe},
		MaxConcurrentJobs: hello.MaxConcurrentJobs,
	}); err != nil {
		return 7
	}

	var (
		mu      sync.Mutex
		cancels = make(map[uint64]chan struct{})
		wg      sync.WaitGroup
	)
	cancelAll := func() {
		mu.Lock()
		for id, ch := range cancels {
			close(ch)
			delete(cancels, id)
		}
		mu.Unlock()
	}

	for {
		msg, fds, err := conn.RecvMessage()
		if err != nil {
			closeFiles(fds)
			cancelAll()
			wg.Wait()
			return 0
		}
		switch msg.Op {
		case helperwire.OpShutdown:
			closeFiles(fds)
			cancelAll()
			wg.Wait()
			return 0
		case helperwire.OpPing:
			closeFiles(fds)
			_ = conn.Send(helperwire.Message{Op: helperwire.OpPong})
		case helperwire.OpCancel:
			closeFiles(fds)
			mu.Lock()
			if msg.ID == 0 {
				for id, ch := range cancels {
					close(ch)
					delete(cancels, id)
				}
			} else if ch, ok := cancels[msg.ID]; ok {
				close(ch)
				delete(cancels, msg.ID)
			}
			mu.Unlock()
		case helperwire.OpRun:
			inFD, outFD := mapFDsByRole(msg.FDs, fds)
			cancelCh := make(chan struct{})
			mu.Lock()
			cancels[msg.ID] = cancelCh
			mu.Unlock()

			wg.Add(1)
			go func(m helperwire.Message, inF, outF *os.File, cCh chan struct{}) {
				defer wg.Done()
				defer func() {
					if inF != nil {
						_ = inF.Close()
					}
					if outF != nil {
						_ = outF.Close()
					}
					mu.Lock()
					delete(cancels, m.ID)
					mu.Unlock()
				}()

				var payload helperwire.JobStartPayload
				_ = json.Unmarshal(m.Spec, &payload)
				appendLog(fmt.Sprintf("RUN pid=%d id=%d job=%s", os.Getpid(), m.ID, payload.JobID))

				switch {
				case payload.JobID == "crash":
					os.Exit(99)
				case payload.JobID == "hold-until-cancel":
					<-cCh
					_ = conn.Send(helperwire.Message{Op: helperwire.OpDone, ID: m.ID, JobID: payload.JobID, Canceled: true})
				case strings.HasPrefix(payload.JobID, "sleep-"):
					select {
					case <-time.After(120 * time.Millisecond):
						if outF != nil {
							_, _ = outF.Write([]byte("ok:" + payload.JobID))
						}
						_ = outF.Close()
						outF = nil
						_ = conn.Send(helperwire.Message{Op: helperwire.OpDone, ID: m.ID, JobID: payload.JobID, Frames: 1})
					case <-cCh:
						_ = conn.Send(helperwire.Message{Op: helperwire.OpDone, ID: m.ID, JobID: payload.JobID, Canceled: true})
					}
				default:
					if outF != nil {
						_, _ = outF.Write([]byte("ok:" + payload.JobID))
					}
					_ = outF.Close()
					outF = nil
					_ = conn.Send(helperwire.Message{Op: helperwire.OpDone, ID: m.ID, JobID: payload.JobID, Frames: 1})
				}
			}(msg, inFD, outFD, cancelCh)
		default:
			closeFiles(fds)
		}
	}
}

func TestPoolMultiSessionSharedProcessConcurrencyCancelDrainAndCrash(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socketpair helper test")
	}

	logPath := filepath.Join(t.TempDir(), "multisession.log")
	t.Setenv(envWantGPUPoolMock, "1")
	t.Setenv(envGPUPoolMockLog, logPath)

	// Single helper process hosting 4 concurrent shared-GPU sessions.
	pool := New(Config{
		HelperBin:          os.Args[0],
		HelperArgs:         []string{"-test.run=TestGPUPoolMockHelper"},
		PoolSize:           1,
		SessionsPerHelper:  4,
		MaxJobsPerHelper:   6,
		StartupTimeout:     5 * time.Second,
		CancelTimeout:      2 * time.Second,
		AcquireWait:        2 * time.Second,
		RespawnBaseBackoff: 10 * time.Millisecond,
		RespawnMaxBackoff:  50 * time.Millisecond,
		Hardware:           ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware},
		Logger:             slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err := pool.Start(context.Background()); err != nil {
		t.Fatalf("pool.Start: %v", err)
	}
	defer func() { _ = pool.Close(context.Background()) }()

	st := pool.Stats()
	if st.HelperProcesses != 1 || st.SessionsPerHelper != 4 || st.PoolSize != 4 || st.WarmReady != 4 {
		t.Fatalf("initial multi-session stats = %+v, want procs=1 sessions=4 pool=4 warm=4", st)
	}
	initialPID := pool.ActiveHelperPIDs()[0]

	// 1. Run 4 jobs concurrently on the EXACT SAME single helper PID.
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
		t.Fatalf("4 concurrent jobs on 1 multi-session helper took %s, expected parallel execution (<420ms)", elapsed)
	}
	if gotPIDs := pool.ActiveHelperPIDs(); len(gotPIDs) != 1 || gotPIDs[0] != initialPID {
		t.Fatalf("expected single helper PID %d, got %v", initialPID, gotPIDs)
	}

	// 2. Per-job isolated cancel: cancel job A while sibling job B finishes cleanly
	// on the SAME helper PID, and hitting MaxJobsPerHelper=6 gracefully drains B
	// before respawning 1 replacement helper process.
	cancelCtx, cancelA := context.WithCancel(context.Background())
	aDone := make(chan error, 1)
	go func() {
		aDone <- pool.RunJob(cancelCtx, helperwire.JobStartPayload{
			JobID:      "hold-until-cancel",
			Mode:       "window_cmaf",
			InputMode:  "local_file",
			VideoCodec: "h264",
		}, nil, func(r io.Reader) (bool, error) {
			_, rerr := io.ReadAll(r)
			return false, rerr
		})
	}()

	bDone := make(chan error, 1)
	go func() {
		var got string
		err := pool.RunJob(context.Background(), helperwire.JobStartPayload{
			JobID:      "sleep-sibling",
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
		bDone <- err
	}()

	time.Sleep(25 * time.Millisecond)
	cancelA()

	if err := <-aDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled job A err = %v, want context.Canceled", err)
	}
	if err := <-bDone; err != nil {
		t.Fatalf("sibling job B must survive job A cancel + graceful drain, got err = %v", err)
	}

	// Wait for graceful MaxJobsPerHelper=6 recycle to respawn 1 new helper with 4 slots.
	deadline := time.Now().Add(3 * time.Second)
	var recycledPID int
	for time.Now().Before(deadline) {
		cur := pool.Stats()
		pids := pool.ActiveHelperPIDs()
		if cur.Busy == 0 && cur.WarmReady == 4 && cur.HelperProcesses == 1 && cur.Respawns == 1 && len(pids) == 1 && pids[0] != initialPID {
			recycledPID = pids[0]
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if recycledPID == 0 {
		t.Fatalf("graceful multi-session recycle did not complete cleanly: stats=%+v pids=%v", pool.Stats(), pool.ActiveHelperPIDs())
	}

	// 3. Sudden crash with 2 jobs in flight must trigger ONLY ONE respawn (not 2).
	holdDone := make(chan error, 1)
	go func() {
		holdDone <- pool.RunJob(context.Background(), helperwire.JobStartPayload{
			JobID:      "hold-until-cancel",
			Mode:       "window_cmaf",
			InputMode:  "local_file",
			VideoCodec: "h264",
		}, nil, func(r io.Reader) (bool, error) {
			_, rerr := io.ReadAll(r)
			return false, rerr
		})
	}()
	time.Sleep(25 * time.Millisecond)

	crashErr := pool.RunJob(context.Background(), helperwire.JobStartPayload{
		JobID:      "crash",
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
	if err := <-holdDone; err == nil {
		t.Fatal("expected sibling in-flight job to observe helper crash EOF")
	}

	deadline = time.Now().Add(3 * time.Second)
	recovered := false
	for time.Now().Before(deadline) {
		cur := pool.Stats()
		pids := pool.ActiveHelperPIDs()
		if cur.Busy == 0 && cur.WarmReady == 4 && cur.HelperProcesses == 1 && cur.Respawns == 2 && len(pids) == 1 && pids[0] != recycledPID {
			recovered = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !recovered {
		t.Fatalf("multi-session crash recovery did not respawn exactly once: stats=%+v pids=%v", pool.Stats(), pool.ActiveHelperPIDs())
	}
}

func TestPoolShadowSpawnRecyclingNoBlackout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("AF_UNIX socketpair helper pool requires Unix")
	}

	logPath := filepath.Join(t.TempDir(), "shadow-spawn.log")
	t.Setenv(envWantGPUPoolMock, "1")
	t.Setenv(envGPUPoolMockLog, logPath)

	// 1x2 helper pool with MaxJobsPerHelper=1: as soon as one slot finishes while
	// the sibling slot is still busy, a shadow replacement must spawn immediately
	// before the busy job finishes (zero pool blackout, and exactly 1 respawn).
	pool := New(Config{
		HelperBin:          os.Args[0],
		HelperArgs:         []string{"-test.run=TestGPUPoolMockHelper"},
		PoolSize:           1,
		SessionsPerHelper:  2,
		MaxJobsPerHelper:   1,
		StartupTimeout:     5 * time.Second,
		CancelTimeout:      2 * time.Second,
		AcquireWait:        2 * time.Second,
		RespawnBaseBackoff: 10 * time.Millisecond,
		RespawnMaxBackoff:  50 * time.Millisecond,
		Hardware:           ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware},
		Logger:             slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err := pool.Start(context.Background()); err != nil {
		t.Fatalf("pool.Start: %v", err)
	}
	defer func() { _ = pool.Close(context.Background()) }()

	initialPIDs := pool.ActiveHelperPIDs()
	if len(initialPIDs) != 1 {
		t.Fatalf("expected 1 initial helper PID, got %v", initialPIDs)
	}
	initialPID := initialPIDs[0]

	// Occupy slot 0 with a long-running job until explicitly canceled.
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

	// Wait until slot 0 is actively busy on initialPID.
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

	// Run a quick job on slot 1 of the SAME helper; completing it hits MaxJobsPerHelper=1
	// while the held job is still active on slot 0.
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

	// Shadow-spawn MUST bring a brand-new helper online into idleList BEFORE
	// hold-until-cancel finishes (zero blackout).
	var shadowPID int
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st := pool.Stats()
		pids := pool.ActiveHelperPIDs()
		if st.WarmReady == 2 && st.Respawns == 1 {
			for _, pid := range pids {
				if pid != initialPID {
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
		t.Fatalf("shadow replacement helper did not become ready while old helper was draining: stats=%+v pids=%v initialPID=%d",
			pool.Stats(), pool.ActiveHelperPIDs(), initialPID)
	}

	// Run a fresh job WHILE hold-until-cancel is STILL running on initialPID;
	// it must execute on shadowPID without blocking or failing.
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
		t.Fatalf("job on shadow helper failed while old helper still draining: %v", err)
	}
	if got := pool.LastHelperPID(); got != shadowPID {
		t.Fatalf("expected new job to run on shadow PID %d, ran on PID %d", shadowPID, got)
	}

	// Now cancel the held job on initialPID. Old helper must retire cleanly without
	// triggering a duplicate respawn for initialPID (note: shadowPID itself has now
	// served 1 job == MaxJobsPerHelper so it will recycle once to a 3rd PID,
	// meaning total Respawns == 2, NOT 3!).
	cancelHold()
	if err := <-holdDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("held job err = %v, want context.Canceled", err)
	}

	deadline = time.Now().Add(3 * time.Second)
	drained := false
	for time.Now().Before(deadline) {
		st := pool.Stats()
		pids := pool.ActiveHelperPIDs()
		hasOld := false
		for _, pid := range pids {
			if pid == initialPID {
				hasOld = true
			}
		}
		if !hasOld && st.Busy == 0 && st.HelperProcesses == 1 && st.WarmReady == 2 {
			if st.Respawns != 2 {
				t.Fatalf("expected exactly 2 respawns (1 for initialPID shadow + 1 for shadowPID after serving its job), got %d", st.Respawns)
			}
			drained = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !drained {
		t.Fatalf("draining initial helper did not retire cleanly: stats=%+v pids=%v initialPID=%d",
			pool.Stats(), pool.ActiveHelperPIDs(), initialPID)
	}
}

func TestShardSlots(t *testing.T) {
	cases := []struct {
		total, maxPer int
		wantP, wantS  int
	}{
		{1, 4, 1, 1},
		{2, 4, 1, 2},
		{4, 4, 1, 4},
		{6, 4, 2, 3},
		{8, 4, 2, 4},
		{16, 4, 4, 4},
		{4, 1, 4, 1},
		{4, 0, 4, 1},
		{0, 0, 2, 1},
	}
	for _, tc := range cases {
		p, s := ShardSlots(tc.total, tc.maxPer)
		if p != tc.wantP || s != tc.wantS {
			t.Fatalf("ShardSlots(%d, %d) = (%d, %d), want (%d, %d)", tc.total, tc.maxPer, p, s, tc.wantP, tc.wantS)
		}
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
		SessionsPerHelper: 1,
		StartupTimeout:    5 * time.Second,
		CancelTimeout:     2 * time.Second,
		AcquireWait:       3 * time.Second,
		Hardware:          ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware},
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
		SessionsPerHelper: 1,
		StartupTimeout:    5 * time.Second,
		CancelTimeout:     2 * time.Second,
		AcquireWait:       3 * time.Second,
		Hardware:          ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware},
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
		Hardware:       ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware},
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
		Hardware:       ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware},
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

