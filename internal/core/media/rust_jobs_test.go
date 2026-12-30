package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/hwspec"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/netguard"
	"github.com/moooyo/goby/internal/platform/storage"
)

func TestReadBoundedWorkerOutput(t *testing.T) {
	if maxRustBufferedOutputBytes != 64<<20 {
		t.Fatalf("maxRustBufferedOutputBytes = %d, want %d", maxRustBufferedOutputBytes, 64<<20)
	}

	var okBuf bytes.Buffer
	want := bytes.Repeat([]byte("A"), 1024)
	if err := readBoundedWorkerOutput(&okBuf, bytes.NewReader(want), 1024, "resize_image"); err != nil {
		t.Fatalf("exact-limit read failed: %v", err)
	}
	if !bytes.Equal(okBuf.Bytes(), want) {
		t.Fatal("exact-limit payload mismatch")
	}

	var overBuf bytes.Buffer
	oversized := bytes.Repeat([]byte("B"), 1025)
	err := readBoundedWorkerOutput(&overBuf, bytes.NewReader(oversized), 1024, "subset_font")
	if err == nil || !strings.Contains(err.Error(), "subset_font output exceeds 1024 bytes") {
		t.Fatalf("oversized read err = %v, want limit error", err)
	}
	if overBuf.Len() != 1025 {
		t.Fatalf("LimitReader read %d bytes, want bounded limit+1 (1025)", overBuf.Len())
	}
}

func TestResolveIndexTrackSelectionIncludesMP4RawWasmAudio(t *testing.T) {
	asset := AssetMeta{
		Container: "mp4",
		RelPath:   "movies/bluray.mp4",
		Video:     &VideoTrackMeta{Index: 0, Codec: "hevc"},
		AudioTracks: []TrackMeta{
			{Index: 1, Codec: "truehd"},
			{Index: 2, Codec: "dts"},
			{Index: 3, Codec: "mlp"},
			{Index: 4, Codec: "aac"},
			{Index: 5, Codec: "ac-3"},
			{Index: 6, Codec: "mp3"},
		},
	}
	vidIdx, audioIdxs := ResolveIndexTrackSelection(asset)
	if vidIdx != 0 {
		t.Fatalf("videoIdx = %d, want 0", vidIdx)
	}
	want := []int{1, 2, 3, 4, 5}
	if !slices.Equal(audioIdxs, want) {
		t.Fatalf("MP4 audioIdxs = %v, want %v (includes TrueHD/DTS/MLP WASM raw audio)", audioIdxs, want)
	}
}

type noopEmbeddedSubStore struct{}

func (noopEmbeddedSubStore) ReplaceSidecarSubtitles(context.Context, int64, int32, string, []ExternalSubtitleRecord) (bool, error) {
	return false, nil
}

func (noopEmbeddedSubStore) SetEmbeddedSubtitleBlobAndCodec(context.Context, int64, int32, int, string, string) error {
	return nil
}

func TestExtractEmbeddedSubtitlesReturnsTransientErrors(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		transient bool
	}{
		{"pool_busy", gpupool.ErrPoolBusy, true},
		{"helper_unavailable", gpupool.ErrHelperUnavailable, true},
		{"deadline_exceeded", context.DeadlineExceeded, true},
		{"canceled", context.Canceled, true},
		{"job_unsupported", gpupool.JobError{Code: "unsupported", Message: "bad stream"}, false},
	} {
		if got := isTransientSubtitleExtractError(tc.err); got != tc.transient {
			t.Errorf("isTransientSubtitleExtractError(%s) = %v, want %v", tc.name, got, tc.transient)
		}
	}

	// End-to-end: a closed/unavailable pool returns ErrHelperUnavailable instead of (false, nil).
	pool := gpupool.New(gpupool.Config{HelperBin: "/nonexistent/goby-cpu-worker", PoolSize: 1})
	_ = pool.Close(context.Background())

	dir := t.TempDir()
	backend, err := storage.NewPOSIXBackend(dir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer backend.Close()
	if err := os.WriteFile(filepath.Join(dir, "clip.mkv"), []byte("stub"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	pipe := NewSubtitlePipeline(SubtitlePipelineConfig{
		Blobs:  blob.NewMemoryStore(),
		BGPool: pool,
	})
	_, err = pipe.ExtractEmbeddedSubtitles(
		context.Background(),
		backend,
		ingest.SubtitleExtractPayload{
			AssetID:               42,
			MediaRevision:         1,
			RelPath:               "clip.mkv",
			EmbeddedStreamIndices: []int{2},
		},
		noopEmbeddedSubStore{},
		1<<20,
	)
	if !errors.Is(err, gpupool.ErrHelperUnavailable) {
		t.Fatalf("ExtractEmbeddedSubtitles on closed pool err = %v, want ErrHelperUnavailable", err)
	}
}

type stubMetaResolverForFonts struct {
	meta AssetMeta
}

func (r *stubMetaResolverForFonts) ResolveAsset(_ context.Context, assetID int64) (AssetMeta, storage.Backend, error) {
	if assetID != r.meta.AssetID {
		return AssetMeta{}, nil, ErrAssetNotFound
	}
	return r.meta, nil, nil
}

func (r *stubMetaResolverForFonts) ResolveAssetMeta(_ context.Context, assetID int64) (AssetMeta, error) {
	if assetID != r.meta.AssetID {
		return AssetMeta{}, ErrAssetNotFound
	}
	return r.meta, nil
}

type stubFontCheckerSubStore struct {
	noopEmbeddedSubStore
	hasFonts bool
	calls    int
}

func (s *stubFontCheckerSubStore) HasFontAttachments(_ context.Context, _ int64) (bool, error) {
	s.calls++
	return s.hasFonts, nil
}

func TestSubtitlePipelineAssetHasFontAttachments(t *testing.T) {
	ctx := context.Background()

	// 1. AssetMetaResolver fast path detects existing font attachment without hitting DB.
	subStore := &stubFontCheckerSubStore{hasFonts: false}
	pipeWithFont := NewSubtitlePipeline(SubtitlePipelineConfig{
		AssetResolver: &stubMetaResolverForFonts{
			meta: AssetMeta{
				AssetID: 42,
				Attachments: []AttachmentMeta{
					{Filename: "NotoSans.ttf", MimeType: "font/ttf", BlobKey: strings.Repeat("a", 64)},
				},
			},
		},
	})
	if !pipeWithFont.assetHasFontAttachments(ctx, 42, subStore) {
		t.Fatal("expected assetHasFontAttachments=true when AssetMetaResolver has font attachment")
	}
	if subStore.calls != 0 {
		t.Fatalf("expected 0 fallback HasFontAttachments calls on AssetMetaResolver hit, got %d", subStore.calls)
	}

	// 2. Non-font attachment (trickplay.bif) does NOT suppress font extraction.
	pipeOnlyBIF := NewSubtitlePipeline(SubtitlePipelineConfig{
		AssetResolver: &stubMetaResolverForFonts{
			meta: AssetMeta{
				AssetID: 43,
				Attachments: []AttachmentMeta{
					{Filename: TrickplayBIFFilename, MimeType: ContentTypeBIF, BlobKey: strings.Repeat("b", 64)},
				},
			},
		},
	})
	if pipeOnlyBIF.assetHasFontAttachments(ctx, 43, subStore) {
		t.Fatal("trickplay.bif must not count as a font attachment")
	}

	// 3. Fallback HasFontAttachments checker is consulted when AssetResolver is absent.
	checkerTrue := &stubFontCheckerSubStore{hasFonts: true}
	pipeFallback := NewSubtitlePipeline(SubtitlePipelineConfig{})
	if !pipeFallback.assetHasFontAttachments(ctx, 44, checkerTrue) || checkerTrue.calls != 1 {
		t.Fatalf("expected fallback HasFontAttachments=true with 1 call, got calls=%d", checkerTrue.calls)
	}
}

const envWantSubExtractMock = "GO_WANT_SUB_EXTRACT_MOCK"

func TestSubExtractMockHelper(t *testing.T) {
	if os.Getenv(envWantSubExtractMock) != "1" {
		return
	}
	conn, err := helperwire.OpenInheritedConn()
	if err != nil {
		os.Exit(2)
	}
	defer conn.Close()
	hello, fds, err := conn.RecvMessage()
	for _, f := range fds {
		_ = f.Close()
	}
	if err != nil || hello.Op != helperwire.OpHello {
		os.Exit(3)
	}
	_ = conn.Send(helperwire.Message{
		Op:            helperwire.OpReady,
		PID:           os.Getpid(),
		HWBackend:     "software",
		SupportedJobs: []string{helperwire.JobKindExtractSubs},
	})
	logPath := os.Getenv("GO_SUB_EXTRACT_MOCK_LOG")
	for {
		msg, rxFDs, rerr := conn.RecvMessage()
		if rerr != nil || msg.Op == helperwire.OpShutdown {
			os.Exit(0)
		}
		if msg.Op != helperwire.OpRun {
			for _, f := range rxFDs {
				_ = f.Close()
			}
			continue
		}
		var outFD *os.File
		for i, role := range msg.FDs {
			if i >= len(rxFDs) {
				break
			}
			if role == helperwire.FDRoleOut {
				outFD = rxFDs[i]
			} else {
				_ = rxFDs[i].Close()
			}
		}
		var spec helperwire.ExtractSubsSpec
		_ = json.Unmarshal(msg.Spec, &spec)
		if logPath != "" {
			f, _ := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
			if f != nil {
				_, _ = fmt.Fprintf(f, "extract_attachments=%v input_mode=%s\n", spec.ExtractAttachments, spec.InputMode)
				_ = f.Close()
			}
		}
		if spec.InputMode == "range_url" && spec.InputURL != "" {
			req, _ := http.NewRequest(http.MethodGet, spec.InputURL, nil)
			req.Header.Set("Range", "bytes=0-")
			if resp, gerr := http.DefaultClient.Do(req); gerr == nil && resp != nil {
				var buf [4096]byte
				_, _ = io.ReadFull(resp.Body, buf[:])
				_ = resp.Body.Close()
			}
		}
		if outFD != nil {
			_ = outFD.Close()
		}
		_ = conn.Send(helperwire.Message{Op: helperwire.OpDone, ID: msg.ID})
	}
}

func TestRunExtractSubtitlesUsesChunkedRemoteRangeAndSkipsExistingFonts(t *testing.T) {
	ctx := context.Background()
	payload := bytes.Repeat([]byte("M"), 2<<20) // 2 MiB remote MKV

	var (
		mu             sync.Mutex
		upstreamRanges []string
	)
	davSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Accept-Ranges", "bytes")
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			return
		}
		rng := r.Header.Get("Range")
		mu.Lock()
		upstreamRanges = append(upstreamRanges, rng)
		mu.Unlock()
		start, end, ok := ParseSingleByteRange(rng, int64(len(payload)))
		if !ok {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		slice := payload[start : end+1]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(slice)
	}))
	defer davSrv.Close()

	davBackend, err := storage.NewWebDAVBackend(storage.WebDAVConfig{
		BaseURL:      davSrv.URL,
		NetguardOpts: &netguard.Options{AllowLoopback: true, AllowPrivate: true},
	})
	if err != nil {
		t.Fatalf("NewWebDAVBackend: %v", err)
	}
	defer func() { _ = davBackend.Close() }()

	tmpDir := t.TempDir()
	logPath := filepath.Join(tmpDir, "calls.log")
	wrapper := filepath.Join(tmpDir, "mock-sub-extract.sh")
	script := fmt.Sprintf("#!/bin/sh\n%s=1 GO_SUB_EXTRACT_MOCK_LOG=%q exec %q -test.run=^TestSubExtractMockHelper$\n",
		envWantSubExtractMock, logPath, os.Args[0])
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	pool := gpupool.New(gpupool.Config{
		HelperBin:      wrapper,
		PoolSize:       1,
		StartupTimeout: 5 * time.Second,
		CancelTimeout:  2 * time.Second,
		AcquireWait:    3 * time.Second,
		CacheDir:       t.TempDir(),
		Hardware:       hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
	})
	if err := pool.Start(ctx); err != nil {
		t.Fatalf("pool.Start: %v", err)
	}
	defer func() { _ = pool.Close(context.Background()) }()

	proxy := new(LoopbackRangeProxy)
	defer func() { _ = proxy.Close() }()

	// 1. Asset WITH existing font attachment -> extract_attachments=false AND chunked 256 KiB upstream Range!
	pipeHasFonts := NewSubtitlePipeline(SubtitlePipelineConfig{
		Blobs:      blob.NewMemoryStore(),
		BGPool:     pool,
		RangeProxy: proxy,
		AssetResolver: &stubMetaResolverForFonts{
			meta: AssetMeta{
				AssetID: 501,
				Attachments: []AttachmentMeta{
					{Filename: "Main.ttf", MimeType: "font/ttf", BlobKey: strings.Repeat("a", 64)},
				},
			},
		},
	})
	if _, err := pipeHasFonts.ExtractEmbeddedSubtitles(ctx, davBackend, ingest.SubtitleExtractPayload{
		AssetID:               501,
		MediaRevision:         1,
		RelPath:               "anime.mkv",
		EmbeddedStreamIndices: []int{2},
	}, noopEmbeddedSubStore{}, 8<<20); err != nil {
		t.Fatalf("ExtractEmbeddedSubtitles(hasFonts): %v", err)
	}

	// 2. Asset WITHOUT existing font attachments -> extract_attachments=true.
	pipeNoFonts := NewSubtitlePipeline(SubtitlePipelineConfig{
		Blobs:      blob.NewMemoryStore(),
		BGPool:     pool,
		RangeProxy: proxy,
	})
	if _, err := pipeNoFonts.ExtractEmbeddedSubtitles(ctx, davBackend, ingest.SubtitleExtractPayload{
		AssetID:               502,
		MediaRevision:         1,
		RelPath:               "anime.mkv",
		EmbeddedStreamIndices: []int{2},
	}, noopEmbeddedSubStore{}, 8<<20); err != nil {
		t.Fatalf("ExtractEmbeddedSubtitles(noFonts): %v", err)
	}

	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read mock log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawLog)), "\n")
	if len(lines) != 2 ||
		lines[0] != "extract_attachments=false input_mode=range_url" ||
		lines[1] != "extract_attachments=true input_mode=range_url" {
		t.Fatalf("unexpected extract_subs wire specs: %v", lines)
	}

	mu.Lock()
	gotRanges := append([]string(nil), upstreamRanges...)
	mu.Unlock()
	wantFirst := fmt.Sprintf("bytes=0-%d", DefaultRemoteRandomSeekChunkBytes-1)
	if len(gotRanges) == 0 {
		t.Fatal("expected upstream chunked Range request from mock worker")
	}
	if gotRanges[0] != wantFirst {
		t.Fatalf("first upstream Range = %q, want %q (all=%v)", gotRanges[0], wantFirst, gotRanges)
	}
	for _, r := range gotRanges {
		start, end, ok := ParseSingleByteRange(r, int64(len(payload)))
		if !ok || strings.HasSuffix(r, "-") || end-start+1 > DefaultRemoteRandomSeekChunkBytes {
			t.Fatalf("upstream Range = %q exceeds bounded chunk %d B (all=%v)", r, DefaultRemoteRandomSeekChunkBytes, gotRanges)
		}
	}
}
