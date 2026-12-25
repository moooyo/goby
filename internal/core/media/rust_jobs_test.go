package media

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/platform/blob"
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
