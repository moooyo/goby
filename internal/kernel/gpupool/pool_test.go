package gpupool

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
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

func runGPUPoolMockHelper() int {
	ctrlPath, dataPath, err := helperwire.ParseSocketFlags(os.Args[1:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "parse socket flags: %v\n", err)
		return 2
	}
	ctrlConn, err := net.Dial("unix", ctrlPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "dial ctrl: %v\n", err)
		return 3
	}
	defer ctrlConn.Close()

	dataConn, err := net.Dial("unix", dataPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "dial data: %v\n", err)
		return 4
	}
	defer dataConn.Close()

	ctrlR := bufio.NewReaderSize(ctrlConn, 64*1024)
	dataR := bufio.NewReaderSize(dataConn, 64*1024)

	var ctrlWMu, dataWMu sync.Mutex
	writeCtrlJSON := func(mt helperwire.MsgType, v any) error {
		ctrlWMu.Lock()
		defer ctrlWMu.Unlock()
		return helperwire.WriteJSON(ctrlConn, mt, v)
	}
	writeCtrlFrame := func(mt helperwire.MsgType, p []byte) error {
		ctrlWMu.Lock()
		defer ctrlWMu.Unlock()
		return helperwire.WriteFrame(ctrlConn, mt, p)
	}
	writeDataFrame := func(mt helperwire.MsgType, p []byte) error {
		dataWMu.Lock()
		defer dataWMu.Unlock()
		return helperwire.WriteFrame(dataConn, mt, p)
	}

	helloFrame, err := helperwire.ReadFrame(ctrlR)
	if err != nil || helloFrame.Type != helperwire.MsgHello {
		return 5
	}
	var hello helperwire.HelloPayload
	if err := helperwire.DecodeJSON(helloFrame, &hello); err != nil {
		return 6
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
	appendLog(fmt.Sprintf("HELLO pid=%d reverse_hwmap=%v", os.Getpid(), hello.VAAPIVulkanReverseHWMap))

	if err := writeCtrlJSON(helperwire.MsgReady, helperwire.ReadyPayload{
		PID:           os.Getpid(),
		HWBackend:     hello.HWBackend,
		HWDevice:      hello.HWDevice,
		HWContextWarm: true,
		LibavVersion:  "gpupool-mock/1.0",
	}); err != nil {
		return 7
	}

	type frameRes struct {
		frame helperwire.Frame
		err   error
	}
	ctrlCh := make(chan frameRes, 32)
	go func() {
		for {
			f, rerr := helperwire.ReadFrame(ctrlR)
			ctrlCh <- frameRes{frame: f, err: rerr}
			if rerr != nil {
				close(ctrlCh)
				return
			}
		}
	}()

	// Dedicated data reader goroutine that drains MsgInputChunk / MsgInputEOF
	// unless paused by a "wedge-" job.
	var pauseData atomic.Bool
	dataEOFCh := make(chan struct{}, 16)
	go func() {
		for {
			for pauseData.Load() {
				time.Sleep(10 * time.Millisecond)
			}
			f, rerr := helperwire.ReadFrame(dataR)
			if rerr != nil {
				return
			}
			if f.Type == helperwire.MsgInputEOF {
				dataEOFCh <- struct{}{}
			}
		}
	}()

	for msg := range ctrlCh {
		if msg.err != nil {
			return 0
		}
		switch msg.frame.Type {
		case helperwire.MsgShutdown:
			return 0
		case helperwire.MsgPing:
			_ = writeCtrlFrame(helperwire.MsgPong, msg.frame.Payload)
		case helperwire.MsgJobCancel:
			// Ignore stale cancel between jobs.
		case helperwire.MsgJobStart:
			var job helperwire.JobStartPayload
			if err := helperwire.DecodeJSON(msg.frame, &job); err != nil {
				_ = writeDataFrame(helperwire.MsgOutputChunk, nil)
				_ = writeCtrlJSON(helperwire.MsgJobError, helperwire.JobErrorPayload{
					Code:    "invalid_job",
					Message: err.Error(),
				})
				continue
			}
			appendLog(fmt.Sprintf("JOB id=%s pid=%d stream_key=%s reverse_hwmap=%v",
				job.JobID, os.Getpid(), job.StreamKey, job.VAAPIVulkanReverseHWMap))

			switch {
			case strings.HasPrefix(job.JobID, "fallback-"):
				if job.InputMode == "demux_stream" {
					<-dataEOFCh
				}
				_ = writeDataFrame(helperwire.MsgOutputChunk, nil)
				_ = writeCtrlJSON(helperwire.MsgJobError, helperwire.JobErrorPayload{
					JobID:      job.JobID,
					Code:       "unsupported",
					Message:    "declined by mock helper",
					FallbackOK: true,
				})

			case strings.HasPrefix(job.JobID, "wedge-"):
				// Pause data reader (so data socket fills) and ignore ctrl cancels.
				pauseData.Store(true)
				_ = writeDataFrame(helperwire.MsgOutputChunk, []byte("CHUNK-0"))
				select {}

			case strings.HasPrefix(job.JobID, "cancel-under-bulk-"):
				// Stream output slowly while data socket receives bulk input chunks;
				// respond immediately to MsgJobCancel on the separate control socket!
				_ = writeDataFrame(helperwire.MsgOutputChunk, []byte("CHUNK-0"))
				canceled := false
				for !canceled {
					select {
					case cm, ok := <-ctrlCh:
						if !ok || cm.err != nil {
							return 0
						}
						switch cm.frame.Type {
						case helperwire.MsgJobCancel:
							canceled = true
						case helperwire.MsgShutdown:
							return 0
						}
					case <-time.After(15 * time.Millisecond):
						_ = writeDataFrame(helperwire.MsgOutputChunk, []byte("CHUNK-MORE"))
					}
				}
				if job.InputMode == "demux_stream" {
					// Drain until host finishes sending MsgInputEOF.
					<-dataEOFCh
				}
				_ = writeDataFrame(helperwire.MsgOutputChunk, nil)
				_ = writeCtrlJSON(helperwire.MsgJobDone, helperwire.JobDonePayload{
					JobID:    job.JobID,
					Canceled: true,
					Frames:   1,
				})

			default:
				if job.InputMode == "demux_stream" {
					<-dataEOFCh
				}
				_ = writeDataFrame(helperwire.MsgOutputChunk, []byte("OUT:"+job.JobID+":"+job.StreamKey))
				_ = writeDataFrame(helperwire.MsgOutputChunk, nil)
				_ = writeCtrlJSON(helperwire.MsgJobDone, helperwire.JobDonePayload{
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
	sockBase := filepath.Join(tmpDir, "sock")

	t.Setenv(envWantGPUPoolMock, "1")
	t.Setenv(envGPUPoolMockLog, logPath)

	pool := New(Config{
		HelperBin:        os.Args[0],
		HelperArgs:       []string{"-test.run=^TestGPUPoolMockHelper$", "--"},
		PoolSize:         poolSize,
		MaxJobsPerHelper: maxJobs,
		StartupTimeout:   5 * time.Second,
		CancelTimeout:    cancelTimeout,
		CacheDir:         cacheDir,
		SocketBaseDir:    sockBase,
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
	if !strings.Contains(logText, "HELLO pid=") || !strings.Contains(logText, "reverse_hwmap=true") {
		t.Fatalf("expected MsgHello with reverse_hwmap=true in log:\n%s", logText)
	}
	if !strings.Contains(logText, "stream_key=asset:10:rev:1:h264:v") || !strings.Contains(logText, "stream_key=asset:99:rev:2:h264:v") {
		t.Fatalf("expected propagated stream_key entries in log:\n%s", logText)
	}

	st := pool.Stats()
	if !st.Enabled || st.JobsServed != 3 || st.WarmReady != 1 || st.Busy != 0 || st.Respawns != 0 {
		t.Fatalf("unexpected pool stats: %+v", st)
	}
}

func TestPoolInstantControlCancelUnderBulkDataTraffic(t *testing.T) {
	pool, _ := newMockPool(t, 1, 256, false, time.Second)
	initialPID := pool.ActiveHelperPIDs()[0]

	// Large synthetic input stream pumping continuously on the data socket.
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

func TestPoolSocketDirectoryCleanedUpOnClose(t *testing.T) {
	tmpDir := t.TempDir()
	sockBase := filepath.Join(tmpDir, "socks")
	t.Setenv(envWantGPUPoolMock, "1")

	pool := New(Config{
		HelperBin:      os.Args[0],
		HelperArgs:     []string{"-test.run=^TestGPUPoolMockHelper$", "--"},
		PoolSize:       1,
		StartupTimeout: 5 * time.Second,
		CancelTimeout:  time.Second,
		CacheDir:       filepath.Join(tmpDir, "cache"),
		SocketBaseDir:  sockBase,
		Hardware:       testVAAPIMatrix(false),
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err := pool.Start(context.Background()); err != nil {
		t.Fatalf("pool.Start: %v", err)
	}
	if err := pool.Close(context.Background()); err != nil {
		t.Fatalf("pool.Close: %v", err)
	}
	entries, err := os.ReadDir(sockBase)
	if err == nil && len(entries) > 0 {
		t.Fatalf("expected socket directory entries cleaned up after Close, found %d", len(entries))
	}
}
