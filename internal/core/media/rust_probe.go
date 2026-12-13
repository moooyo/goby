package media

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	ProbeSourceRust       = probe.SourceRust
	DefaultRustProbeLimit = 30 * time.Second
	MaxRustProbePipeBytes = 16 << 20
)

// RustProbeSpec mirrors cmd/goby-gpu-helper/src/probe.rs ProbeSpec.
type RustProbeSpec struct {
	JobID            string `json:"job_id,omitempty"`
	InputURL         string `json:"input_url,omitempty"`
	InputFormat      string `json:"input_format,omitempty"`
	ScanReorderDepth bool   `json:"scan_reorder_depth,omitempty"`
}

// RustProbeStreamFact mirrors cmd/goby-gpu-helper/src/probe.rs ProbeStreamFact.
type RustProbeStreamFact struct {
	StreamIndex   int     `json:"stream_index"`
	Kind          string  `json:"kind"`
	Codec         string  `json:"codec"`
	Profile       string  `json:"profile"`
	CodecLevel    int     `json:"codec_level"`
	BitDepth      int     `json:"bit_depth"`
	Chroma        string  `json:"chroma"`
	Width         int     `json:"width"`
	Height        int     `json:"height"`
	BitrateBPS    int64   `json:"bitrate_bps"`
	FrameRate     float32 `json:"frame_rate"`
	ColorSpace    string  `json:"color_space"`
	ColorTransfer string  `json:"color_transfer"`
	DVProfile     int     `json:"dv_profile"`
	DVBLCompatID  int     `json:"dv_bl_compat_id,omitempty"`
	DVELPresent   bool    `json:"dv_el_present,omitempty"`
	HDR10Plus     bool    `json:"hdr10_plus,omitempty"`
	IsVFR         bool    `json:"is_vfr,omitempty"`
	Interlaced    bool    `json:"interlaced"`
	Channels      int     `json:"channels"`
	ChannelLayout string  `json:"channel_layout"`
	SampleRate    int     `json:"sample_rate"`
	Language      string  `json:"language"`
	Title         string  `json:"title"`
	IsDefault     bool    `json:"is_default"`
	IsForced      bool    `json:"is_forced"`
}

// RustProbeChapterFact mirrors cmd/goby-gpu-helper/src/probe.rs ProbeChapterFact.
type RustProbeChapterFact struct {
	StartMS int64  `json:"start_ms"`
	EndMS   int64  `json:"end_ms"`
	Title   string `json:"title"`
}

// RustProbeResult mirrors cmd/goby-gpu-helper/src/probe.rs ProbeResult.
type RustProbeResult struct {
	Container            string                 `json:"container"`
	DurationMS           int64                  `json:"duration_ms"`
	BitrateBPS           int64                  `json:"bitrate_bps"`
	Streams              []RustProbeStreamFact  `json:"streams"`
	Chapters             []RustProbeChapterFact `json:"chapters"`
	MaxVideoReorderDepth int                    `json:"max_video_reorder_depth"`
}

// RustMediaProber executes zero-fork libavformat media probing on a resident
// background gpupool.Pool via SCM_RIGHTS file descriptor passing, optionally
// delegating to a test fallback prober when the pool is disabled or declines a
// job with gpupool.ErrFallbackRequired.
type RustMediaProber struct {
	pool     *gpupool.Pool
	fallback ingest.Prober
	timeout  time.Duration
}

var _ ingest.Prober = (*RustMediaProber)(nil)

// NewRustMediaProber constructs a RustMediaProber backed by pool with an
// optional fallback prober.
func NewRustMediaProber(pool *gpupool.Pool, fallback ingest.Prober) *RustMediaProber {
	return &RustMediaProber{
		pool:     pool,
		fallback: fallback,
		timeout:  DefaultRustProbeLimit,
	}
}

// SetTimeout overrides the per-probe timeout duration.
func (p *RustMediaProber) SetTimeout(d time.Duration) {
	if p != nil {
		p.timeout = d
	}
}

// Probe extracts container, elementary stream, and chapter facts for relPath
// using the resident Rust helper pool, falling back to p.fallback when needed.
func (p *RustMediaProber) Probe(ctx context.Context, backend storage.Backend, relPath string) (probe.AssetFacts, error) {
	if backend == nil {
		return probe.AssetFacts{}, fmt.Errorf("rust_probe: nil storage backend")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	timeout := DefaultRustProbeLimit
	if p != nil && p.timeout > 0 {
		timeout = p.timeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	spec := RustProbeSpec{
		JobID: "probe:" + relPath,
	}

	// Validate path confinement before checking pool availability so escaping
	// symlinks are always rejected with storage.ErrOutsideRoot.
	var (
		inFile      *os.File
		inputReader io.Reader
		closer      io.Closer
		closeProxy  func()
		err         error
	)
	useRangeProxy := false
	if storage.BackendProfile(backend) == storage.ProfileRemoteObject {
		useRangeProxy = true
	} else if _, isSeekable := backend.(storage.SeekableOpener); !isSeekable {
		if st, statErr := backend.Stat(runCtx, relPath); statErr == nil && st.Size > MaxRustProbePipeBytes {
			useRangeProxy = true
		}
	}

	if useRangeProxy {
		var rangeURL string
		rangeURL, _, closeProxy, err = OpenRangeProxy(runCtx, backend, relPath)
		if err != nil {
			return probe.AssetFacts{}, fmt.Errorf("rust_probe: open range proxy %s: %w", relPath, err)
		}
		defer closeProxy()
		spec.InputURL = rangeURL
	} else {
		inFile, inputReader, closer, err = OpenProbeInput(runCtx, backend, relPath)
		if err != nil {
			return probe.AssetFacts{}, fmt.Errorf("rust_probe: open %s: %w", relPath, err)
		}
		if closer != nil {
			defer func() { _ = closer.Close() }()
		}
	}

	if p == nil || p.pool == nil {
		return p.delegateFallback(ctx, backend, relPath, gpupool.FallbackError{Reason: "rust probe pool unavailable"})
	}

	rawResult, err := p.pool.RunJobWithFDs(
		runCtx,
		helperwire.JobKindProbe,
		spec,
		inFile,
		inputReader,
		false,
		nil,
	)
	if err != nil {
		if errors.Is(err, gpupool.ErrFallbackRequired) {
			return p.delegateFallback(ctx, backend, relPath, err)
		}
		return probe.AssetFacts{}, fmt.Errorf("rust_probe: %s: %w", relPath, err)
	}

	facts, _, err := DecodeRustProbeResult(rawResult, ingest.ContainerHint(relPath))
	if err != nil {
		return probe.AssetFacts{}, fmt.Errorf("rust_probe: decode %s: %w", relPath, err)
	}
	return facts, nil
}

// ProbeChapters extracts container chapter markers for relPath.
func (p *RustMediaProber) ProbeChapters(ctx context.Context, backend storage.Backend, relPath string) ([]probe.ChapterFacts, error) {
	facts, err := p.Probe(ctx, backend, relPath)
	if err != nil {
		return nil, err
	}
	return facts.Chapters, nil
}

func (p *RustMediaProber) delegateFallback(
	ctx context.Context,
	backend storage.Backend,
	relPath string,
	origErr error,
) (probe.AssetFacts, error) {
	if p != nil && p.fallback != nil {
		return p.fallback.Probe(ctx, backend, relPath)
	}
	return probe.AssetFacts{}, origErr
}

// OpenProbeInput obtains a read-only *os.File for zero-copy SCM_RIGHTS pread
// when backed by POSIX/SeekableOpener storage, or a bounded streaming io.Reader
// for non-POSIX backends (e.g. MemoryBackend, S3).
func OpenProbeInput(
	ctx context.Context,
	backend storage.Backend,
	relPath string,
) (inFile *os.File, input io.Reader, closer io.Closer, err error) {
	if so, ok := backend.(storage.SeekableOpener); ok {
		rsc, _, openErr := so.OpenSeekable(ctx, relPath)
		if openErr != nil {
			return nil, nil, nil, openErr
		}
		if f, ok := rsc.(*os.File); ok {
			return f, nil, f, nil
		}
		_ = rsc.Close()
	}

	if inputPath, pathErr := storage.ResolvePOSIXPath(backend, relPath); pathErr != nil {
		return nil, nil, nil, pathErr
	} else if inputPath != "" {
		f, openErr := os.Open(inputPath)
		if openErr != nil {
			return nil, nil, nil, openErr
		}
		return f, nil, f, nil
	}

	rc, openErr := backend.OpenRange(ctx, relPath, 0, MaxRustProbePipeBytes)
	if openErr != nil {
		return nil, nil, nil, openErr
	}
	return nil, rc, rc, nil
}

// NormalizeProbeContainer maps libavformat comma-separated format names into
// canonical Goby container identifiers.
func NormalizeProbeContainer(raw, hint string) string {
	for _, token := range strings.Split(strings.ToLower(strings.TrimSpace(raw)), ",") {
		switch strings.TrimSpace(token) {
		case "matroska", "mkv":
			return "mkv"
		case "webm":
			return "webm"
		case "mp4", "m4v", "m4a", "mov":
			if strings.EqualFold(hint, "mov") {
				return "mov"
			}
			return "mp4"
		case "mpegts":
			return "mpegts"
		case "avi":
			return "avi"
		case "flac":
			return "flac"
		case "ogg":
			return "ogg"
		case "mp3":
			return "mp3"
		}
	}
	if h := strings.ToLower(strings.TrimSpace(hint)); h != "" {
		return h
	}
	return strings.ToLower(strings.TrimSpace(raw))
}

// DecodeRustProbeResult parses the JSON ProbeResult payload returned by the
// resident Rust helper into canonical probe.AssetFacts and video reorder depth.
func DecodeRustProbeResult(raw json.RawMessage, containerHint string) (probe.AssetFacts, int, error) {
	if len(raw) == 0 {
		return probe.AssetFacts{}, 0, errors.New("empty probe result payload")
	}
	var doc RustProbeResult
	if err := json.Unmarshal(raw, &doc); err != nil {
		return probe.AssetFacts{}, 0, err
	}

	container := NormalizeProbeContainer(doc.Container, containerHint)
	durationMS := max(doc.DurationMS, int64(0))
	bitrateBPS := max(doc.BitrateBPS, int64(0))

	facts := probe.AssetFacts{
		Container:   container,
		DurationMS:  durationMS,
		BitrateBPS:  bitrateBPS,
		ProbeSource: ProbeSourceRust,
	}

	for _, st := range doc.Streams {
		var kind string
		switch strings.ToLower(strings.TrimSpace(st.Kind)) {
		case probe.KindVideo:
			kind = probe.KindVideo
		case probe.KindAudio:
			kind = probe.KindAudio
		case probe.KindSubtitle:
			kind = probe.KindSubtitle
		default:
			continue
		}

		lang := strings.ToLower(strings.TrimSpace(st.Language))
		if lang == "und" {
			lang = ""
		}

		facts.Streams = append(facts.Streams, probe.StreamFacts{
			Index:         st.StreamIndex,
			Kind:          kind,
			Codec:         strings.ToLower(strings.TrimSpace(st.Codec)),
			Profile:       strings.TrimSpace(st.Profile),
			CodecLevel:    max(st.CodecLevel, 0),
			BitDepth:      st.BitDepth,
			Chroma:        strings.TrimSpace(st.Chroma),
			Width:         st.Width,
			Height:        st.Height,
			BitrateBPS:    max(st.BitrateBPS, int64(0)),
			FrameRate:     max(st.FrameRate, float32(0)),
			ColorSpace:    strings.ToLower(strings.TrimSpace(st.ColorSpace)),
			ColorTransfer: strings.ToLower(strings.TrimSpace(st.ColorTransfer)),
			DVProfile:     st.DVProfile,
			DVBLCompatID:  st.DVBLCompatID,
			DVELPresent:   kind == probe.KindVideo && st.DVELPresent,
			HDR10Plus:     kind == probe.KindVideo && st.HDR10Plus,
			IsVFR:         kind == probe.KindVideo && st.IsVFR,
			Interlaced:    kind == probe.KindVideo && st.Interlaced,
			Channels:      st.Channels,
			ChannelLayout: strings.TrimSpace(st.ChannelLayout),
			SampleRate:    st.SampleRate,
			Language:      lang,
			Title:         strings.TrimSpace(st.Title),
			IsDefault:     st.IsDefault,
			IsForced:      st.IsForced,
		})
	}

	for _, ch := range doc.Chapters {
		startMS := max(ch.StartMS, int64(0))
		endMS := max(ch.EndMS, startMS)
		facts.Chapters = append(facts.Chapters, probe.ChapterFacts{
			StartMS: startMS,
			EndMS:   endMS,
			Title:   strings.TrimSpace(ch.Title),
		})
	}

	reorderDepth := max(doc.MaxVideoReorderDepth, 0)
	return facts, reorderDepth, nil
}
