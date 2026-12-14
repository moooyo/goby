package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/storage"
)

type noopTicketMinter struct{}

func (noopTicketMinter) MintAssetTicket(_ ticket.Claims, _ time.Duration) (string, string, error) {
	return "tok", "", nil
}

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

			var spec media.RustProbeSpec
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

			appendLog(fmt.Sprintf("PROBE job=%s regular=%v bytes=%d content=%s",
				spec.JobID, isRegular, len(payload), strings.TrimSpace(string(payload))))

			res := media.RustProbeResult{
				Container:  "mkv",
				DurationMS: 5400_000,
				BitrateBPS: 18_500_000,
				Streams: []media.RustProbeStreamFact{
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
				Chapters: []media.RustProbeChapterFact{
					{StartMS: 0, EndMS: 120_000, Title: "Opening"},
					{StartMS: 120_000, EndMS: 5400_000, Title: "Main Feature"},
				},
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

func (s *stubFallbackProber) Probe(_ context.Context, _ storage.Backend, _ string) (probe.AssetFacts, error) {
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
	prober := media.NewRustMediaProber(pool, fallback)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	facts, err := prober.Probe(ctx, backend, "movies/demo.mkv")
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if fallback.calls.Load() != 0 {
		t.Fatalf("fallback called %d times, want 0", fallback.calls.Load())
	}

	if facts.ProbeSource != media.ProbeSourceRust {
		t.Errorf("ProbeSource = %q, want %q", facts.ProbeSource, media.ProbeSourceRust)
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

	prober := media.NewRustMediaProber(pool, nil)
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
	pNil := media.NewRustMediaProber(nil, fb1)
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
	pDisabled := media.NewRustMediaProber(disabledPool, fb2)
	chapters, err := pDisabled.ProbeChapters(context.Background(), mem, "movies/test.avi")
	if err != nil {
		t.Fatalf("disabled pool ProbeChapters: %v", err)
	}
	if fb2.calls.Load() != 1 || len(chapters) != 1 || chapters[0].Title != "Fallback Chapter" {
		t.Fatalf("disabled pool fallback mismatch: calls=%d chapters=%+v", fb2.calls.Load(), chapters)
	}

	// Case 3: nil pool with nil fallback returns ErrFallbackRequired
	pNoFallback := media.NewRustMediaProber(nil, nil)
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

	prober := media.NewRustMediaProber(pool, fb)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	got, err := prober.Probe(ctx, backend, "movies/exotic.ts")
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if fb.calls.Load() != 1 {
		t.Fatalf("fallback calls = %d, want 1", fb.calls.Load())
	}
	if got.Container != "mpegts" || got.ProbeSource != "ffprobe" || got.DurationMS != 99_000 {
		t.Errorf("unexpected fallback facts: %+v", got)
	}
}

type memOnDemandProbeStore struct {
	mu      sync.Mutex
	details map[int64]*catalog.ItemDetail
}

func (s *memOnDemandProbeStore) ListLibraries(context.Context) ([]catalog.LibraryView, error) {
	return nil, nil
}
func (s *memOnDemandProbeStore) QueryLongTail(context.Context, catalog.UserAccess, catalog.LongTailFilter) ([]catalog.ItemSummary, int, error) {
	return nil, 0, nil
}
func (s *memOnDemandProbeStore) QueryLibraryFallback(context.Context, catalog.UserAccess, int64, catalog.ItemKind, catalog.SortField, bool, int, int) ([]catalog.ItemSummary, int, error) {
	return nil, 0, nil
}
func (s *memOnDemandProbeStore) GetItemDetail(_ context.Context, itemID int64) (*catalog.ItemDetail, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.details[itemID]
	if !ok {
		return nil, catalog.ErrNotFound
	}
	cp := *d
	cp.Versions = make([]catalog.MediaVersion, len(d.Versions))
	for i, v := range d.Versions {
		vc := v
		vc.Assets = make([]catalog.MediaAsset, len(v.Assets))
		for j, a := range v.Assets {
			ac := a
			ac.Streams = append([]catalog.MediaStream(nil), a.Streams...)
			vc.Assets[j] = ac
		}
		cp.Versions[i] = vc
	}
	return &cp, nil
}

func (s *memOnDemandProbeStore) UpdateAssetProbeFacts(_ context.Context, assetID int64, _ int32, facts probe.AssetFacts) (bool, []int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var itemIDs []int64
	for itemID, d := range s.details {
		for vi := range d.Versions {
			for ai := range d.Versions[vi].Assets {
				a := &d.Versions[vi].Assets[ai]
				if a.ID == assetID {
					a.Container = facts.Container
					a.DurationMS = facts.DurationMS
					a.BitrateBPS = facts.BitrateBPS
					a.ProbeSource = facts.ProbeSource
					a.Streams = nil
					for _, st := range facts.Streams {
						a.Streams = append(a.Streams, catalog.MediaStream{
							AssetID:     assetID,
							StreamIndex: int32(st.Index),
							Kind:        st.Kind,
							Codec:       st.Codec,
							Width:       int32(st.Width),
							Height:      int32(st.Height),
							BitDepth:    int16(st.BitDepth),
						})
					}
					itemIDs = append(itemIDs, itemID)
				}
			}
		}
	}
	return len(itemIDs) > 0, itemIDs, nil
}

func (s *memOnDemandProbeStore) MarkAssetProbeFailed(_ context.Context, assetID int64, _ int32) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	updated := false
	for _, d := range s.details {
		for vi := range d.Versions {
			for ai := range d.Versions[vi].Assets {
				a := &d.Versions[vi].Assets[ai]
				if a.ID == assetID && a.ProbeSource == probe.SourcePending {
					a.ProbeSource = probe.SourceFailed
					updated = true
				}
			}
		}
	}
	return updated, nil
}

type funcProber struct {
	fn func(ctx context.Context, backend storage.Backend, relPath string) (probe.AssetFacts, error)
}

func (f funcProber) Probe(ctx context.Context, backend storage.Backend, relPath string) (probe.AssetFacts, error) {
	return f.fn(ctx, backend, relPath)
}

func TestOnDemandProbeSingleflightAndCorruptFailure(t *testing.T) {
	mem := storage.NewMemoryBackend()
	t.Cleanup(func() { _ = mem.Close() })

	store := &memOnDemandProbeStore{
		details: map[int64]*catalog.ItemDetail{
			101: {
				ItemSummary: catalog.ItemSummary{ID: 101, LibraryID: 1, Kind: catalog.KindMovie, Title: "Pending Movie"},
				Versions: []catalog.MediaVersion{{
					ID: 10, ItemID: 101, Label: "default",
					Assets: []catalog.MediaAsset{{
						ID: 1001, LibraryID: 1, RelPath: "pending.mp4", Container: "mp4",
						MediaRevision: 1, Status: "active", ProbeSource: probe.SourcePending,
					}},
				}},
			},
			102: {
				ItemSummary: catalog.ItemSummary{ID: 102, LibraryID: 1, Kind: catalog.KindMovie, Title: "Corrupt Movie"},
				Versions: []catalog.MediaVersion{{
					ID: 11, ItemID: 102, Label: "default",
					Assets: []catalog.MediaAsset{{
						ID: 1002, LibraryID: 1, RelPath: "corrupt.avi", Container: "avi",
						MediaRevision: 1, Status: "active", ProbeSource: probe.SourcePending,
					}},
				}},
			},
		},
	}

	var goodCalls, corruptCalls atomic.Int32
	prober := funcProber{fn: func(_ context.Context, _ storage.Backend, relPath string) (probe.AssetFacts, error) {
		if relPath == "corrupt.avi" {
			corruptCalls.Add(1)
			return probe.AssetFacts{}, errors.New("avformat_open_input failed: Invalid data found")
		}
		goodCalls.Add(1)
		time.Sleep(40 * time.Millisecond)
		return probe.AssetFacts{
			Container:   "mp4",
			DurationMS:  123_000,
			BitrateBPS:  8_000_000,
			ProbeSource: probe.SourceRust,
			Streams: []probe.StreamFacts{
				{Index: 0, Kind: probe.KindVideo, Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10},
			},
		}, nil
	}}

	catSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), store)
	analyzer := media.NewAnalyzer(media.AnalyzerConfig{
		Catalog:   catSvc,
		Prober:    prober,
		ProbeRepo: store,
		TargetResolver: func(_ context.Context, libID int64) (ingest.LibraryTarget, error) {
			return ingest.LibraryTarget{LibraryID: libID, Kind: ingest.LibraryKindMovie, Backend: mem}, nil
		},
	})
	facade := playback.NewSessionFacade(playback.FacadeConfig{
		Catalog:        catSvc,
		Tickets:        noopTicketMinter{},
		OnDemandProber: analyzer.OnDemandProbeItem,
	})

	access := catalog.UserAccess{UserID: 1, AllLibraries: true}
	principal := identity.Principal{
		SessionID: 1,
		User:      identity.User{ID: 1, AllowTranscode: true, AuthGen: 1},
	}
	client := playback.ClientCapability{
		Containers:  []string{"mp4", "mkv"},
		VideoCodecs: []string{"hevc", "h264"},
		AudioCodecs: []string{"aac"},
		MaxWidth:    3840,
		MaxHeight:   2160,
	}

	// 0. Pure catalog browsing (GetDetailStatic) must NEVER trigger origin probing.
	dBrowse, err := catSvc.GetDetailStatic(context.Background(), access, 101)
	if err != nil {
		t.Fatalf("browse GetDetailStatic: %v", err)
	}
	if dBrowse.Versions[0].Assets[0].ProbeSource != probe.SourcePending {
		t.Fatalf("browse GetDetailStatic mutated ProbeSource = %q, want %q", dBrowse.Versions[0].Assets[0].ProbeSource, probe.SourcePending)
	}
	if got := goodCalls.Load(); got != 0 {
		t.Fatalf("browse GetDetailStatic triggered %d origin probes, want 0", got)
	}

	// 1. 8 concurrent playback-startup callers on pending item 101 must coalesce into 1 Probe call.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			planned, err := facade.PlanAllSources(context.Background(), playback.AllSourcesRequest{
				Protocol:  "v1",
				Principal: principal,
				Access:    access,
				ItemID:    101,
				Client:    client,
			})
			if err != nil {
				errs <- err
				return
			}
			a := planned.Detail.Versions[0].Assets[0]
			if a.ProbeSource != probe.SourceRust || a.DurationMS != 123_000 || len(a.Streams) != 1 || a.Streams[0].Codec != "hevc" {
				errs <- fmt.Errorf("unexpected probed asset: %+v", a)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if got := goodCalls.Load(); got != 1 {
		t.Fatalf("expected singleflight to coalesce 8 callers into 1 probe call, got %d", got)
	}

	// Follow-up warm read must hit DetailCache with zero additional probes.
	if _, err := facade.PlanAllSources(context.Background(), playback.AllSourcesRequest{
		Protocol:  "v1",
		Principal: principal,
		Access:    access,
		ItemID:    101,
		Client:    client,
	}); err != nil {
		t.Fatalf("warm PlanAllSources: %v", err)
	}
	if got := goodCalls.Load(); got != 1 {
		t.Fatalf("warm read triggered redundant probe: calls=%d", got)
	}

	// 2. Deterministic corrupt error transitions probe_source -> 'failed' and never re-probes.
	_, _ = facade.PlanAllSources(context.Background(), playback.AllSourcesRequest{
		Protocol:  "v1",
		Principal: principal,
		Access:    access,
		ItemID:    102,
		Client:    client,
	})
	dCorrupt, err := catSvc.GetDetailStatic(context.Background(), access, 102)
	if err != nil {
		t.Fatalf("corrupt GetDetailStatic 1: %v", err)
	}
	if dCorrupt.Versions[0].Assets[0].ProbeSource != probe.SourceFailed {
		t.Fatalf("corrupt ProbeSource = %q, want %q", dCorrupt.Versions[0].Assets[0].ProbeSource, probe.SourceFailed)
	}
	_, _ = facade.PlanAllSources(context.Background(), playback.AllSourcesRequest{
		Protocol:  "v1",
		Principal: principal,
		Access:    access,
		ItemID:    102,
		Client:    client,
	})
	if got := corruptCalls.Load(); got != 1 {
		t.Fatalf("corrupt asset must be probed once then marked failed, got %d calls", got)
	}
}

func TestPG17TwoPhaseColdScanAndOnDemandRustProbe(t *testing.T) {
	dbURL := strings.TrimSpace(os.Getenv("GOBY_PG17_TEST_URL"))
	helperBin := strings.TrimSpace(os.Getenv("GOBY_HELPER_BIN"))
	if dbURL == "" || helperBin == "" {
		t.Skip("set GOBY_PG17_TEST_URL and GOBY_HELPER_BIN to run real PG17 + Rust two-phase probe E2E")
	}
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found in PATH")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	adminPool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	defer adminPool.Close()
	if _, err := adminPool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatalf("reset schema: %v", err)
	}

	mediaRoot := t.TempDir()
	blobDir := t.TempDir()
	movieDir := filepath.Join(mediaRoot, "TwoPhase (2026)")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	mp4Path := filepath.Join(movieDir, "TwoPhase (2026).mp4")
	cmd := exec.CommandContext(ctx, ffmpegBin,
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=24:duration=4",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=4",
		"-c:v", "mpeg4", "-q:v", "6",
		"-c:a", "aac", "-b:a", "96k",
		"-movflags", "+faststart",
		mp4Path,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg synth failed: %v (%s)", err, string(out))
	}
	// Sidecar subtitle ingested during Phase 1 (initially occupies stream_index=0).
	if err := os.WriteFile(filepath.Join(movieDir, "TwoPhase (2026).en.srt"), []byte("1\n00:00:00,000 --> 00:00:02,000\nHello\n"), 0o644); err != nil {
		t.Fatalf("write sidecar srt: %v", err)
	}
	// Corrupt AVI to verify probe_source='failed' transition.
	if err := os.WriteFile(filepath.Join(mediaRoot, "Broken (2026).avi"), []byte("not-a-valid-avi-file-bytes"), 0o644); err != nil {
		t.Fatalf("write corrupt avi: %v", err)
	}

	node, err := NewPGNode(ctx, Config{
		NodeID:             "pg-twophase-test",
		ListenAddr:         "127.0.0.1:0",
		DatabaseURL:        dbURL,
		TicketSecret:       strings.Repeat("t", 32),
		WorkerSharedSecret: strings.Repeat("w", 32),
		MediaRoot:          mediaRoot,
		BlobDir:            blobDir,
		HelperBin:          helperBin,
		SegCacheMaxMB:      32,
	})
	if err != nil {
		t.Fatalf("NewPGNode: %v", err)
	}
	defer func() { _ = node.Close(context.Background()) }()

	if err := node.bgPool.Start(ctx); err != nil {
		t.Fatalf("bgPool.Start: %v", err)
	}

	var libID int64
	if err := adminPool.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('Movies', 'movie', $1) RETURNING id`, mediaRoot).Scan(&libID); err != nil {
		t.Fatalf("insert library: %v", err)
	}
	posixBE, err := storage.NewPOSIXBackend(mediaRoot)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posixBE.Close() }()

	// Phase 1 fast scan: zero sync probing, both assets start as probe_source='pending'.
	stats, err := node.scanner.ScanLibrary(ctx, ingest.LibraryTarget{
		LibraryID: libID,
		Kind:      ingest.LibraryKindMovie,
		Backend:   posixBE,
	})
	if err != nil {
		t.Fatalf("ScanLibrary: %v", err)
	}
	if stats.Upserted != 2 || stats.PendingProbe != 2 || stats.Probed != 0 {
		t.Fatalf("Phase 1 stats = %+v, want Upserted=2 PendingProbe=2 Probed=0", stats)
	}

	var goodItemID, corruptItemID int64
	if err := adminPool.QueryRow(ctx, `SELECT id FROM catalog_items WHERE title = 'TwoPhase'`).Scan(&goodItemID); err != nil {
		t.Fatalf("lookup TwoPhase item: %v", err)
	}
	if err := adminPool.QueryRow(ctx, `SELECT id FROM catalog_items WHERE title = 'Broken'`).Scan(&corruptItemID); err != nil {
		t.Fatalf("lookup Broken item: %v", err)
	}

	// Verify DB really holds probe_source='pending' before first touch.
	var preSrc string
	if err := adminPool.QueryRow(ctx, `SELECT probe_source FROM media_assets WHERE rel_path LIKE '%TwoPhase%'`).Scan(&preSrc); err != nil {
		t.Fatalf("read pre probe_source: %v", err)
	}
	if preSrc != probe.SourcePending {
		t.Fatalf("pre probe_source = %q, want %q", preSrc, probe.SourcePending)
	}

	// Pure browsing GetDetailStatic must leave probe_source='pending' untouched.
	access := catalog.UserAccess{UserID: 1, AllLibraries: true}
	if dBrowse, err := node.catalog.GetDetailStatic(ctx, access, goodItemID); err != nil {
		t.Fatalf("browse GetDetailStatic: %v", err)
	} else if dBrowse.Versions[0].Assets[0].ProbeSource != probe.SourcePending {
		t.Fatalf("browse GetDetailStatic mutated ProbeSource=%q, want pending", dBrowse.Versions[0].Assets[0].ProbeSource)
	}

	// On-demand concurrent playback startup triggers Rust probe.rs, populates video+audio,
	// preserves external sidecar subtitle without stream_index collision, and backfills end_ms.
	principal := identity.Principal{
		SessionID: 1,
		User:      identity.User{ID: 1, AllowTranscode: true, AuthGen: 1},
	}
	client := playback.ClientCapability{
		Containers:  []string{"mp4", "mkv"},
		VideoCodecs: []string{"h264", "mpeg4"},
		AudioCodecs: []string{"aac"},
		MaxWidth:    1920,
		MaxHeight:   1080,
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			planned, err := node.apiV1.PlaybackFacade().PlanAllSources(ctx, playback.AllSourcesRequest{
				Protocol:  "v1",
				Principal: principal,
				Access:    access,
				ItemID:    goodItemID,
				Client:    client,
			})
			if err != nil {
				errs <- err
				return
			}
			a := planned.Detail.Versions[0].Assets[0]
			if a.ProbeSource != probe.SourceRust || a.DurationMS < 3500 {
				errs <- fmt.Errorf("unexpected on-demand probed asset: src=%q dur=%d", a.ProbeSource, a.DurationMS)
				return
			}
			var hasVideo, hasAudio, hasExternalSub bool
			for _, st := range a.Streams {
				if st.Kind == probe.KindVideo && st.Codec == "mpeg4" && st.Width == 640 && st.Height == 360 {
					hasVideo = true
				}
				if st.Kind == probe.KindAudio && st.Codec == "aac" {
					hasAudio = true
				}
				if st.Kind == probe.KindSubtitle && st.IsExternal && st.Language == "en" {
					hasExternalSub = true
				}
			}
			if !hasVideo || !hasAudio || !hasExternalSub {
				errs <- fmt.Errorf("missing expected streams (video=%v audio=%v extSub=%v): %+v", hasVideo, hasAudio, hasExternalSub, a.Streams)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	var segEndMS int64
	if err := adminPool.QueryRow(ctx, `
		SELECT ps.end_ms
		FROM playable_segments ps
		JOIN media_assets ma ON ma.id = ps.asset_id
		WHERE ma.rel_path LIKE '%TwoPhase%'`).Scan(&segEndMS); err != nil {
		t.Fatalf("read playable_segments.end_ms: %v", err)
	}
	if segEndMS < 3500 {
		t.Fatalf("playable_segments.end_ms = %d, want >= 3500 after Rust probe backfill", segEndMS)
	}

	// Corrupt AVI transitions to probe_source='failed' on playback attempt.
	_, _ = node.apiV1.PlaybackFacade().PlanAllSources(ctx, playback.AllSourcesRequest{
		Protocol:  "v1",
		Principal: principal,
		Access:    access,
		ItemID:    corruptItemID,
		Client:    client,
	})
	dCorrupt, err := node.catalog.GetDetailStatic(ctx, access, corruptItemID)
	if err != nil {
		t.Fatalf("GetDetailStatic corrupt: %v", err)
	}
	if dCorrupt.Versions[0].Assets[0].ProbeSource != probe.SourceFailed {
		t.Fatalf("corrupt AVI ProbeSource = %q, want %q", dCorrupt.Versions[0].Assets[0].ProbeSource, probe.SourceFailed)
	}
}
