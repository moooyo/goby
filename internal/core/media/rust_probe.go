package media

import (
	"bytes"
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

// Wire types generated from internal/kernel/helperwire/schema.json.
type (
	RustProbeSpec        = helperwire.ProbeSpec
	RustProbeStreamFact  = helperwire.ProbeStreamFact
	RustProbeChapterFact = helperwire.ProbeChapterFact
	RustProbeResult      = helperwire.ProbeResult
)

// RustMediaProber executes zero-fork libavformat media probing on a resident
// background gpupool.Pool via SCM_RIGHTS file descriptor passing, optionally
// delegating to a test fallback prober when the pool is unavailable or declines
// an unsupported container.
type RustMediaProber struct {
	pool     *gpupool.Pool
	proxy    *LoopbackRangeProxy
	fallback ingest.Prober
	timeout  time.Duration
}

var _ ingest.Prober = (*RustMediaProber)(nil)

// NewRustMediaProber constructs a RustMediaProber backed by pool with an
// optional fallback prober.
func NewRustMediaProber(pool *gpupool.Pool, proxy *LoopbackRangeProxy, fallback ingest.Prober) *RustMediaProber {
	return &RustMediaProber{
		pool:     pool,
		proxy:    proxy,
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
	facts, _, _, err := p.probeInternal(ctx, backend, relPath, false)
	return facts, err
}

// ProbeWithAttachments probes container metadata and, when the container has an
// embedded ASS/SSA subtitle track plus embedded font attachments, emits those
// attachments inline during the same libavformat open so callers do not re-read
// MKV attachment payloads from storage a second time. fontsHandled reports
// whether the Rust helper evaluated inline attachment extraction.
func (p *RustMediaProber) ProbeWithAttachments(
	ctx context.Context,
	backend storage.Backend,
	relPath string,
) (probe.AssetFacts, []ExtractedFont, bool, error) {
	return p.probeInternal(ctx, backend, relPath, true)
}

func (p *RustMediaProber) probeInternal(
	ctx context.Context,
	backend storage.Backend,
	relPath string,
	extractAttachments bool,
) (probe.AssetFacts, []ExtractedFont, bool, error) {
	if backend == nil {
		return probe.AssetFacts{}, nil, false, fmt.Errorf("rust_probe: nil storage backend")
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

	// Zero-open fast path (D2-B): when Phase 1 already read the file's 64 KiB
	// head window on POSIX/NAS storage, try pure-Rust header-only probing over
	// the shared memfd slab without issuing os.Open or os.Pipe. If any header,
	// EOF chapter, inline font, or SEI read extends past the 64 KiB head window,
	// Rust returns `need_full_input` and we fall through cleanly to full FD probe.
	if p != nil && p.pool != nil && storage.BackendProfile(backend) != storage.ProfileRemoteObject {
		if headBuf, hasHead := storage.KnownHeadFromContext(runCtx); hasHead && len(headBuf) >= 12 {
			if knownSize, hasSize := storage.KnownSizeFromContext(runCtx); hasSize && knownSize >= 12 {
				if err := storage.CheckOriginContext(runCtx); err != nil {
					return probe.AssetFacts{}, nil, false, fmt.Errorf("rust_probe: open %s: %w", relPath, err)
				}
				if _, err := storage.CleanRelPath(relPath); err != nil {
					return probe.AssetFacts{}, nil, false, fmt.Errorf("rust_probe: open %s: %w", relPath, err)
				}
				headSpec := RustProbeSpec{
					JobID:              "probe:head:" + relPath,
					ExtractAttachments: extractAttachments,
					HeadOnly:           true,
					KnownFileSize:      knownSize,
				}
				rawRes, headErr := p.pool.RunJobWithFDsInLane(
					runCtx,
					helperwire.LaneBackground,
					helperwire.JobKindProbe,
					headSpec,
					nil,
					bytes.NewReader(headBuf),
					false,
					nil,
				)
				if headErr == nil {
					facts, _, decErr := DecodeRustProbeResult(rawRes, ingest.ContainerHint(relPath))
					if decErr == nil {
						return facts, nil, extractAttachments, nil
					}
				} else if runCtx.Err() != nil {
					return probe.AssetFacts{}, nil, false, fmt.Errorf("rust_probe: %s: %w", relPath, runCtx.Err())
				}
			}
		}
	}

	spec := RustProbeSpec{
		JobID:              "probe:" + relPath,
		ExtractAttachments: extractAttachments,
	}

	// Validate path confinement before checking pool availability so escaping
	// symlinks are always rejected with storage.ErrOutsideRoot.
	var (
		inFile      *os.File
		inputReader io.Reader
		closer      io.Closer
		err         error
	)
	if storage.BackendProfile(backend) == storage.ProfileRemoteObject {
		u, release, rerr := p.proxy.RegisterChunked(runCtx, backend, relPath, DefaultRemoteRandomSeekChunkBytes)
		if rerr != nil {
			return probe.AssetFacts{}, nil, false, fmt.Errorf("rust_probe: open %s: %w", relPath, rerr)
		}
		defer release()
		spec.InputURL = u
	}
	if spec.InputURL == "" {
		inFile, inputReader, closer, err = OpenProbeInput(runCtx, backend, relPath)
		if err != nil {
			return probe.AssetFacts{}, nil, false, fmt.Errorf("rust_probe: open %s: %w", relPath, err)
		}
		if closer != nil {
			defer func() { _ = closer.Close() }()
		}
	}

	if p == nil || p.pool == nil {
		facts, ferr := p.delegateFallback(ctx, backend, relPath, fmt.Errorf("%w: rust probe pool unavailable", gpupool.ErrHelperUnavailable))
		return facts, nil, false, ferr
	}

	var (
		fonts     []ExtractedFont
		consumeFn func(io.Reader) (bool, error)
	)
	if extractAttachments {
		consumeFn = func(r io.Reader) (bool, error) {
			_, parsedFonts, perr := ParseExtractedSubStream(r)
			if perr != nil {
				return false, perr
			}
			fonts = parsedFonts
			return false, nil
		}
	}

	rawResult, err := p.pool.RunJobWithFDsInLane(
		runCtx,
		helperwire.LaneBackground,
		helperwire.JobKindProbe,
		spec,
		inFile,
		inputReader,
		extractAttachments,
		consumeFn,
	)
	if err != nil {
		var jobErr gpupool.JobError
		if errors.Is(err, gpupool.ErrHelperUnavailable) ||
			errors.Is(err, gpupool.ErrPoolBusy) ||
			(errors.As(err, &jobErr) && strings.HasPrefix(jobErr.Code, "unsupported")) {
			facts, ferr := p.delegateFallback(ctx, backend, relPath, err)
			return facts, nil, false, ferr
		}
		return probe.AssetFacts{}, nil, false, fmt.Errorf("rust_probe: %s: %w", relPath, err)
	}

	facts, _, err := DecodeRustProbeResult(rawResult, ingest.ContainerHint(relPath))
	if err != nil {
		return probe.AssetFacts{}, nil, false, fmt.Errorf("rust_probe: decode %s: %w", relPath, err)
	}
	return facts, fonts, extractAttachments, nil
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

	facts.AttachmentCount = max(doc.AttachmentCount, 0)
	reorderDepth := max(doc.MaxVideoReorderDepth, 0)
	return facts, reorderDepth, nil
}
