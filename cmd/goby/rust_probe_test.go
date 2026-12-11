package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	envWantRustProbeMock = "GO_WANT_RUST_PROBE_MOCK"
	envRustProbeMockMode = "GO_RUST_PROBE_MOCK_MODE"
	envRustProbeMockLog  = "GO_RUST_PROBE_MOCK_LOG"
)

func TestRustProbeMockHelper(t *testing.T) {
	if os.Getenv(envWantRustProbeMock) != "1" {
		return
	}
	os.Exit(runRustProbeMockHelper())
}

func runRustProbeMockHelper() int {
	conn, err := helperwire.OpenInheritedConn()
	if err != nil {
		fmt.Fprintf(os.Stderr, "rust probe mock: open inherited conn: %v\n", err)
		return 2
	}
	defer func() { _ = conn.Close() }()

	closeAll := func(files []*os.File) {
		for _, f := range files {
			if f != nil {
				_ = f.Close()
			}
		}
	}

	hello, fds, err := conn.RecvMessage()
	closeAll(fds)
	if err != nil || hello.Op != helperwire.OpHello {
		return 3
	}

	logPath := os.Getenv(envRustProbeMockLog)
	appendLog := func(line string) {
		if logPath == "" {
			return
		}
		if f, oerr := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); oerr == nil {
			_, _ = fmt.Fprintln(f, line)
			_ = f.Close()
		}
	}

	if err := conn.Send(helperwire.Message{
		Op:            helperwire.OpReady,
		PID:           os.Getpid(),
		HWBackend:     hello.HWBackend,
		HWContextWarm: true,
		LibavVersion:  "rust-probe-mock/1.0",
		SupportedJobs: []string{helperwire.JobKindProbe},
	}); err != nil {
		return 4
	}

	for {
		msg, rxFDs, rerr := conn.RecvMessage()
		if rerr != nil {
			closeAll(rxFDs)
			return 0
		}
		switch msg.Op {
		case helperwire.OpShutdown:
			closeAll(rxFDs)
			return 0
		case helperwire.OpPing:
			closeAll(rxFDs)
			_ = conn.Send(helperwire.Message{Op: helperwire.OpPong})
		case helperwire.OpCancel:
			closeAll(rxFDs)
		case helperwire.OpRun:
			var inFD *os.File
			for i, role := range msg.FDs {
				if i < len(rxFDs) && role == helperwire.FDRoleIn {
					inFD = rxFDs[i]
				} else if i < len(rxFDs) && rxFDs[i] != nil {
					_ = rxFDs[i].Close()
				}
			}

			var spec rustProbeSpec
			_ = json.Unmarshal(msg.Spec, &spec)

			if os.Getenv(envRustProbeMockMode) == "fallback" {
				if inFD != nil {
					_ = inFD.Close()
				}
				_ = conn.Send(helperwire.Message{
					Op:         helperwire.OpErr,
					ID:         msg.ID,
					JobID:      spec.JobID,
					Code:       "unsupported_container",
					Message:    "mock declined probe",
					FallbackOK: true,
				})
				continue
			}

			if inFD == nil {
				_ = conn.Send(helperwire.Message{
					Op:      helperwire.OpErr,
					ID:      msg.ID,
					JobID:   spec.JobID,
					Code:    "missing_fd",
					Message: "probe requires attached in fd",
				})
				continue
			}

			info, statErr := inFD.Stat()
			isRegular := statErr == nil && info.Mode().IsRegular()
			var payload []byte
			if isRegular {
				buf := make([]byte, info.Size())
				n, _ := inFD.ReadAt(buf, 0)
				payload = buf[:n]
			} else {
				payload, _ = io.ReadAll(inFD)
			}
			_ = inFD.Close()

			appendLog(fmt.Sprintf("PROBE job=%s regular=%v bytes=%d content=%s scan_reorder=%v",
				spec.JobID, isRegular, len(payload), strings.TrimSpace(string(payload)), spec.ScanReorderDepth))

			reorderDepth := 0
			if spec.ScanReorderDepth {
				reorderDepth = 2
			}
			res := rustProbeResult{
				Container:  "mkv",
				DurationMS: 5400_000,
				BitrateBPS: 18_500_000,
				Streams: []rustProbeStreamFact{
					{
						StreamIndex:   0,
						Kind:          "video",
						Codec:         "hevc",
						Profile:       "Main 10",
						BitDepth:      10,
						Chroma:        "4:2:0",
						Width:         3840,
						Height:        2160,
						ColorSpace:    "bt2020nc",
						ColorTransfer: "smpte2084",
						DVProfile:     8,
						Interlaced:    false,
						Language:      "und",
						Title:         "4K HDR10/DV",
						IsDefault:     true,
					},
					{
						StreamIndex:   1,
						Kind:          "audio",
						Codec:         "eac3",
						Channels:      6,
						ChannelLayout: "5.1(side)",
						SampleRate:    48000,
						Language:      "eng",
						Title:         "English 5.1",
						IsDefault:     true,
					},
					{
						StreamIndex: 2,
						Kind:        "subtitle",
						Codec:       "pgs",
						Language:    "zho",
						Title:       "Chinese Forced",
						IsForced:    true,
					},
				},
				Chapters: []rustProbeChapterFact{
					{StartMS: 0, EndMS: 120_000, Title: "Opening"},
					{StartMS: 120_000, EndMS: 5400_000, Title: "Main Feature"},
				},
				MaxVideoReorderDepth: reorderDepth,
			}
			resBytes, _ := json.Marshal(res)
			_ = conn.Send(helperwire.Message{
				Op:     helperwire.OpDone,
				ID:     msg.ID,
				JobID:  spec.JobID,
				Result: resBytes,
			})
		}
	}
}

type stubFallbackProber struct {
	calls atomic.Int32
	facts probe.AssetFacts
	err   error
}

func (s *stubFallbackProber) ProbeFallback(_ context.Context, _ storage.Backend, _ string) (probe.AssetFacts, error) {
	s.calls.Add(1)
	return s.facts, s.err
}

func newRustProbeMockPool(t *testing.T, mode string) (*gpupool.Pool, string) {
	t.Helper()
	tmpDir := t.TempDir()
	logPath := filepath.Join(tmpDir, "probe-mock.log")
	cacheDir := filepath.Join(tmpDir, "cache")

	t.Setenv(envWantRustProbeMock, "1")
	t.Setenv(envRustProbeMockMode, mode)
	t.Setenv(envRustProbeMockLog, logPath)

	pool := gpupool.New(gpupool.Config{
		HelperBin:      os.Args[0],
		HelperArgs:     []string{"-test.run=^TestRustProbeMockHelper$"},
		Lane:           helperwire.LaneBackground,
		PoolSize:       1,
		StartupTimeout: 5 * time.Second,
		CancelTimeout:  1 * time.Second,
		CacheDir:       cacheDir,
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := pool.Start(ctx); err != nil {
		t.Fatalf("pool.Start: %v", err)
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer closeCancel()
		_ = pool.Close(closeCtx)
	})
	return pool, logPath
}

func TestRustProbe_ZeroCopyPOSIXAndChapters(t *testing.T) {
	pool, logPath := newRustProbeMockPool(t, "ok")

	rootDir := t.TempDir()
	movieDir := filepath.Join(rootDir, "movies")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	const fixtureContent = "RUST-PROBE-ZERO-COPY-PAYLOAD"
	if err := os.WriteFile(filepath.Join(movieDir, "demo.mkv"), []byte(fixtureContent), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	backend, err := storage.NewPOSIXBackend(rootDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	t.Cleanup(func() { _ = backend.Close() })

	fallback := &stubFallbackProber{}
	prober := newRustMediaProber(pool, fallback)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	facts, reorderDepth, err := prober.ProbeWithReorderDepth(ctx, backend, "movies/demo.mkv")
	if err != nil {
		t.Fatalf("ProbeWithReorderDepth: %v", err)
	}
	if fallback.calls.Load() != 0 {
		t.Fatalf("fallback called %d times, want 0", fallback.calls.Load())
	}

	if facts.ProbeSource != probeSourceRust {
		t.Errorf("ProbeSource = %q, want %q", facts.ProbeSource, probeSourceRust)
	}
	if facts.Container != "mkv" {
		t.Errorf("Container = %q, want mkv", facts.Container)
	}
	if facts.DurationMS != 5400_000 {
		t.Errorf("DurationMS = %d, want 5400000", facts.DurationMS)
	}
	if facts.BitrateBPS != 18_500_000 {
		t.Errorf("BitrateBPS = %d, want 18500000", facts.BitrateBPS)
	}
	if reorderDepth != 2 {
		t.Errorf("reorderDepth = %d, want 2", reorderDepth)
	}

	if len(facts.Streams) != 3 {
		t.Fatalf("len(Streams) = %d, want 3", len(facts.Streams))
	}
	v := facts.Streams[0]
	if v.Kind != probe.KindVideo || v.Codec != "hevc" || v.Profile != "Main 10" ||
		v.BitDepth != 10 || v.Chroma != "4:2:0" || v.Width != 3840 || v.Height != 2160 ||
		v.ColorSpace != "bt2020nc" || v.ColorTransfer != "smpte2084" || v.DVProfile != 8 ||
		v.Language != "" || !v.IsDefault {
		t.Errorf("unexpected video stream facts: %+v", v)
	}
	a := facts.Streams[1]
	if a.Kind != probe.KindAudio || a.Codec != "eac3" || a.Channels != 6 ||
		a.ChannelLayout != "5.1(side)" || a.SampleRate != 48000 || a.Language != "eng" || !a.IsDefault {
		t.Errorf("unexpected audio stream facts: %+v", a)
	}
	s := facts.Streams[2]
	if s.Kind != probe.KindSubtitle || s.Codec != "pgs" || s.Language != "zho" || !s.IsForced {
		t.Errorf("unexpected subtitle stream facts: %+v", s)
	}

	chapters, err := prober.ProbeChapters(ctx, backend, "movies/demo.mkv")
	if err != nil {
		t.Fatalf("ProbeChapters: %v", err)
	}
	if len(chapters) != 2 {
		t.Fatalf("len(Chapters) = %d, want 2", len(chapters))
	}
	if chapters[0].StartMS != 0 || chapters[0].EndMS != 120_000 || chapters[0].Title != "Opening" {
		t.Errorf("unexpected chapter[0]: %+v", chapters[0])
	}
	if chapters[1].StartMS != 120_000 || chapters[1].EndMS != 5400_000 || chapters[1].Title != "Main Feature" {
		t.Errorf("unexpected chapter[1]: %+v", chapters[1])
	}

	// Verify the mock helper received a regular file fd via SCM_RIGHTS and read its bytes via pread.
	logBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read mock log: %v", err)
	}
	logText := string(logBytes)
	if !strings.Contains(logText, "regular=true") {
		t.Errorf("expected zero-copy regular file fd in mock log, got:\n%s", logText)
	}
	if !strings.Contains(logText, "content="+fixtureContent) {
		t.Errorf("expected fixture content in mock log, got:\n%s", logText)
	}
}

func TestRustProbe_StreamingNonPOSIXBackend(t *testing.T) {
	pool, logPath := newRustProbeMockPool(t, "ok")

	const payload = "MEMORY-BACKEND-STREAM-PAYLOAD"
	mem, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"shows/ep01.webm": []byte(payload),
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}

	prober := newRustMediaProber(pool, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	facts, err := prober.Probe(ctx, mem, "shows/ep01.webm")
	if err != nil {
		t.Fatalf("Probe(MemoryBackend): %v", err)
	}
	if facts.Container != "mkv" && facts.Container != "webm" {
		t.Errorf("Container = %q, want mkv or webm", facts.Container)
	}

	logBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read mock log: %v", err)
	}
	logText := string(logBytes)
	if !strings.Contains(logText, "regular=false") || !strings.Contains(logText, "content="+payload) {
		t.Errorf("expected pipe-streamed payload in mock log, got:\n%s", logText)
	}
}

func TestRustProbe_FallbackWhenPoolDisabledOrNil(t *testing.T) {
	mem, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"movies/test.avi": []byte("AVI-BYTES"),
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	want := probe.AssetFacts{
		Container:   "avi",
		DurationMS:  42_000,
		ProbeSource: "ffprobe",
		Chapters: []probe.ChapterFacts{
			{StartMS: 0, EndMS: 42_000, Title: "Fallback Chapter"},
		},
	}

	// Case 1: nil pool
	fb1 := &stubFallbackProber{facts: want}
	pNil := newRustMediaProber(nil, fb1)
	got, err := pNil.Probe(context.Background(), mem, "movies/test.avi")
	if err != nil {
		t.Fatalf("nil pool Probe: %v", err)
	}
	if fb1.calls.Load() != 1 || got.ProbeSource != "ffprobe" || got.DurationMS != 42_000 {
		t.Fatalf("nil pool fallback mismatch: calls=%d got=%+v", fb1.calls.Load(), got)
	}

	// Case 2: disabled pool (empty HelperBin)
	disabledPool := gpupool.New(gpupool.Config{
		Lane:   helperwire.LaneBackground,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	fb2 := &stubFallbackProber{facts: want}
	pDisabled := newRustMediaProber(disabledPool, fb2)
	chapters, err := pDisabled.ProbeChapters(context.Background(), mem, "movies/test.avi")
	if err != nil {
		t.Fatalf("disabled pool ProbeChapters: %v", err)
	}
	if fb2.calls.Load() != 1 || len(chapters) != 1 || chapters[0].Title != "Fallback Chapter" {
		t.Fatalf("disabled pool fallback mismatch: calls=%d chapters=%+v", fb2.calls.Load(), chapters)
	}

	// Case 3: nil pool with nil fallback returns ErrFallbackRequired
	pNoFallback := newRustMediaProber(nil, nil)
	_, err = pNoFallback.Probe(context.Background(), mem, "movies/test.avi")
	if !errors.Is(err, gpupool.ErrFallbackRequired) {
		t.Fatalf("expected ErrFallbackRequired, got %v", err)
	}
}

func TestRustProbe_FallbackOnHelperDeclined(t *testing.T) {
	pool, _ := newRustProbeMockPool(t, "fallback")

	rootDir := t.TempDir()
	movieDir := filepath.Join(rootDir, "movies")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(movieDir, "exotic.ts"), []byte("TS-BYTES"), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	backend, err := storage.NewPOSIXBackend(rootDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	t.Cleanup(func() { _ = backend.Close() })

	fb := &stubFallbackProber{
		facts: probe.AssetFacts{
			Container:   "mpegts",
			DurationMS:  99_000,
			ProbeSource: "ffprobe",
		},
	}

	prober := newRustMediaProber(pool, fb)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	got, err := prober.ProbeFallback(ctx, backend, "movies/exotic.ts")
	if err != nil {
		t.Fatalf("ProbeFallback: %v", err)
	}
	if fb.calls.Load() != 1 {
		t.Fatalf("fallback calls = %d, want 1", fb.calls.Load())
	}
	if got.Container != "mpegts" || got.ProbeSource != "ffprobe" || got.DurationMS != 99_000 {
		t.Errorf("unexpected fallback facts: %+v", got)
	}
}
