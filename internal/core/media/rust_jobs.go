package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync/atomic"

	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/kernel/bif"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	RustSubRecordKindSubtitle   byte = 1
	RustSubRecordKindAttachment byte = 2

	MaxAttachmentBytes         = 32 << 20  // 32 MiB per embedded font attachment
	maxRustSubtitleStreamBytes = 32 << 20  // 32 MiB per extracted subtitle stream (supports full Blu-ray PGS)
	maxRustSubExtractTotal     = 128 << 20 // 128 MiB total across all records in one job

	DefaultRustBIFIntervalMS int64 = 10_000
	DefaultRustBIFWidth            = 320
	DefaultRustBIFMaxFrames        = 720
)

var rustMediaJobSeq atomic.Uint64

// ExtractedSub holds one complete subtitle stream emitted by the Rust
// background helper's extract_subs job.
type ExtractedSub struct {
	StreamIndex int
	Codec       string
	Data        []byte
}

// ExtractedFont holds one embedded font/attachment payload emitted by the
// Rust background helper's extract_subs job.
type ExtractedFont struct {
	StreamIndex int
	Filename    string
	MimeType    string
	Data        []byte
}

// RustExtractSubsSpec mirrors cmd/goby-gpu-helper/src/extract_subs.rs ExtractSubsSpec.
type RustExtractSubsSpec struct {
	JobID              string `json:"job_id"`
	InputMode          string `json:"input_mode,omitempty"`
	InputURL           string `json:"input_url,omitempty"`
	InputFormat        string `json:"input_format,omitempty"`
	StreamIndices      []int  `json:"stream_indices,omitempty"`
	ExtractAttachments bool   `json:"extract_attachments"`
}

// RustBuildBIFSpec mirrors cmd/goby-gpu-helper/src/bif.rs BuildBIFSpec.
type RustBuildBIFSpec struct {
	JobID       string `json:"job_id"`
	InputMode   string `json:"input_mode,omitempty"`
	InputURL    string `json:"input_url,omitempty"`
	InputFormat string `json:"input_format,omitempty"`
	IntervalMS  int64  `json:"interval_ms"`
	Width       int    `json:"width"`
	MaxFrames   int    `json:"max_frames"`
}

// RustDetectMarkersSpec mirrors cmd/goby-gpu-helper/src/markers.rs DetectMarkersSpec.
type RustDetectMarkersSpec struct {
	JobID              string  `json:"job_id"`
	InputMode          string  `json:"input_mode,omitempty"`
	InputURL           string  `json:"input_url,omitempty"`
	InputFormat        string  `json:"input_format,omitempty"`
	DurationMS         int64   `json:"duration_ms,omitempty"`
	MinMediaDurationMS int64   `json:"min_media_duration_ms,omitempty"`
	IntroMaxMS         int64   `json:"intro_max_ms,omitempty"`
	BlackLumaThreshold float32 `json:"black_luma_threshold,omitempty"`
}

// DetectedMarker describes an intro or credits marker returned by detect_markers.
type DetectedMarker struct {
	Kind       string  `json:"kind"`
	StartMS    int64   `json:"start_ms"`
	EndMS      int64   `json:"end_ms"`
	Title      string  `json:"title"`
	Confidence float32 `json:"confidence"`
}

// RustDetectMarkersOutput mirrors cmd/goby-gpu-helper/src/markers.rs DetectMarkersOutput.
type RustDetectMarkersOutput struct {
	Markers       []DetectedMarker `json:"markers"`
	FramesScanned int              `json:"frames_scanned"`
	DurationMS    int64            `json:"duration_ms"`
}

// RustBuildIndexSpec mirrors cmd/goby-gpu-helper/src/build_index.rs BuildIndexSpec.
type RustBuildIndexSpec struct {
	JobID             string `json:"job_id"`
	InputMode         string `json:"input_mode,omitempty"`
	InputURL          string `json:"input_url,omitempty"`
	SourceMtimeNS     int64  `json:"source_mtime_ns"`
	VideoTrackIdx     int    `json:"video_track_idx"`
	AudioTrackIdxs    []int  `json:"audio_track_idxs,omitempty"`
	FallbackAutoAudio bool   `json:"fallback_auto_audio"`
	IncludeProbe      bool   `json:"include_probe,omitempty"`
}

// RustBuildIndexOutput mirrors cmd/goby-gpu-helper/src/build_index.rs BuildIndexOutput.
type RustBuildIndexOutput struct {
	Container              string          `json:"container"`
	DurationMS             int64           `json:"duration_ms"`
	VideoTrackIdx          int             `json:"video_track_idx"`
	AudioTrackCount        int             `json:"audio_track_count"`
	SubtitleTrackCount     int             `json:"subtitle_track_count"`
	KeyframeCount          int             `json:"keyframe_count"`
	BlobBytes              int             `json:"blob_bytes"`
	Probe                  json.RawMessage `json:"probe,omitempty"`
	IndexUnsupportedReason string          `json:"index_unsupported_reason,omitempty"`
}

// ParseExtractedSubStream decodes the binary record stream produced by
// cmd/goby-gpu-helper/src/extract_subs.rs:
//   - record_kind == 1 (subtitle):
//     [1B kind=1][4B BE stream_index (i32)][2B BE codec_len][codec_utf8][4B BE data_len][raw_bytes]
//   - record_kind == 2 (attachment):
//     [1B kind=2][4B BE stream_index (i32)][2B BE filename_len][filename_utf8][2B BE mime_len][mime_utf8][4B BE data_len][raw_bytes]
func ParseExtractedSubStream(r io.Reader) (subs []ExtractedSub, fonts []ExtractedFont, err error) {
	if r == nil {
		return nil, nil, errors.New("rust_media_jobs: nil subtitle stream reader")
	}

	var totalPayload int64
	var kindBuf [1]byte
	var u32Buf [4]byte
	var u16Buf [2]byte

	readString := func(label string) (string, error) {
		if _, err := io.ReadFull(r, u16Buf[:]); err != nil {
			return "", fmt.Errorf("rust_media_jobs: read %s length: %w", label, err)
		}
		n := int(binary.BigEndian.Uint16(u16Buf[:]))
		if n == 0 {
			return "", nil
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(r, buf); err != nil {
			return "", fmt.Errorf("rust_media_jobs: read %s payload: %w", label, err)
		}
		return string(buf), nil
	}

	readData := func(label string, maxBytes int) ([]byte, error) {
		if _, err := io.ReadFull(r, u32Buf[:]); err != nil {
			return nil, fmt.Errorf("rust_media_jobs: read %s length: %w", label, err)
		}
		n := binary.BigEndian.Uint32(u32Buf[:])
		if uint64(n) > uint64(maxBytes) {
			return nil, fmt.Errorf("rust_media_jobs: %s length %d exceeds limit %d", label, n, maxBytes)
		}
		totalPayload += int64(n)
		if totalPayload > maxRustSubExtractTotal {
			return nil, fmt.Errorf("rust_media_jobs: total extracted stream exceeds %d bytes", maxRustSubExtractTotal)
		}
		if n == 0 {
			return nil, nil
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, fmt.Errorf("rust_media_jobs: read %s payload: %w", label, err)
		}
		return buf, nil
	}

	for {
		_, rerr := io.ReadFull(r, kindBuf[:])
		if errors.Is(rerr, io.EOF) {
			return subs, fonts, nil
		}
		if rerr != nil {
			return nil, nil, fmt.Errorf("rust_media_jobs: read record kind: %w", rerr)
		}

		if _, err := io.ReadFull(r, u32Buf[:]); err != nil {
			return nil, nil, fmt.Errorf("rust_media_jobs: read stream_index: %w", err)
		}
		streamIdx := int(int32(binary.BigEndian.Uint32(u32Buf[:])))

		switch kindBuf[0] {
		case RustSubRecordKindSubtitle:
			codec, err := readString("subtitle codec")
			if err != nil {
				return nil, nil, err
			}
			data, err := readData("subtitle payload", maxRustSubtitleStreamBytes)
			if err != nil {
				return nil, nil, err
			}
			subs = append(subs, ExtractedSub{
				StreamIndex: streamIdx,
				Codec:       codec,
				Data:        data,
			})
		case RustSubRecordKindAttachment:
			filename, err := readString("attachment filename")
			if err != nil {
				return nil, nil, err
			}
			mimeType, err := readString("attachment mime")
			if err != nil {
				return nil, nil, err
			}
			data, err := readData("attachment payload", MaxAttachmentBytes)
			if err != nil {
				return nil, nil, err
			}
			fonts = append(fonts, ExtractedFont{
				StreamIndex: streamIdx,
				Filename:    filename,
				MimeType:    mimeType,
				Data:        data,
			})
		default:
			return nil, nil, fmt.Errorf("rust_media_jobs: unknown extract_subs record kind %d", kindBuf[0])
		}
	}
}

// openRustMediaJobInput opens a read-only *os.File for zero-copy SCM_RIGHTS
// pread when the storage backend is POSIX-backed, or starts an ephemeral
// 127.0.0.1:0 LoopbackRangeProxy (input_mode="range_url") for non-POSIX remote
// or in-memory backends so arbitrarily large files remain seekable with zero
// 32 MiB pipe buffering cap.
func openRustMediaJobInput(
	ctx context.Context,
	backend storage.Backend,
	relPath string,
) (inFile *os.File, rangeURL string, cleanup func(), err error) {
	if backend == nil {
		return nil, "", nil, errors.New("rust_media_jobs: nil storage backend")
	}
	if strings.TrimSpace(relPath) == "" {
		return nil, "", nil, errors.New("rust_media_jobs: empty relPath")
	}

	if posixPath, perr := storage.ResolvePOSIXPath(backend, relPath); perr == nil && posixPath != "" {
		if f, oerr := os.Open(posixPath); oerr == nil {
			return f, "", func() { _ = f.Close() }, nil
		}
	}

	if so, ok := backend.(storage.SeekableOpener); ok {
		if rsc, _, serr := so.OpenSeekable(ctx, relPath); serr == nil {
			if f, isFile := rsc.(*os.File); isFile {
				return f, "", func() { _ = f.Close() }, nil
			}
			_ = rsc.Close()
		}
	}

	proxyURL, _, closeFn, err := OpenRangeProxy(ctx, backend, relPath)
	if err != nil {
		return nil, "", nil, err
	}
	return nil, proxyURL, closeFn, nil
}

// RunExtractSubtitles dispatches an extract_subs job to the warm Rust helper
// pool over SCM_RIGHTS fds (POSIX) or ephemeral loopback range_url (remote)
// without forking CLI ffmpeg.
func RunExtractSubtitles(
	ctx context.Context,
	pool *gpupool.Pool,
	backend storage.Backend,
	relPath string,
	streamIndices []int,
	extractFonts bool,
) ([]ExtractedSub, []ExtractedFont, error) {
	if pool == nil || !pool.Enabled() {
		return nil, nil, gpupool.FallbackError{Reason: "background helper pool disabled"}
	}
	inFile, rangeURL, cleanup, err := openRustMediaJobInput(ctx, backend, relPath)
	if err != nil {
		return nil, nil, err
	}
	defer cleanup()

	spec := RustExtractSubsSpec{
		JobID:              fmt.Sprintf("sub-%d", rustMediaJobSeq.Add(1)),
		StreamIndices:      append([]int(nil), streamIndices...),
		ExtractAttachments: extractFonts,
	}
	if inFile == nil && rangeURL != "" {
		spec.InputMode = "range_url"
		spec.InputURL = rangeURL
	}

	var (
		subs  []ExtractedSub
		fonts []ExtractedFont
	)
	_, err = pool.RunJobWithFDs(
		ctx,
		helperwire.JobKindExtractSubs,
		spec,
		inFile,
		nil,
		true,
		func(r io.Reader) (bool, error) {
			var perr error
			subs, fonts, perr = ParseExtractedSubStream(r)
			return false, perr
		},
	)
	if err != nil {
		return nil, nil, err
	}
	return subs, fonts, nil
}

// RunBuildBIF dispatches a build_bif job to the warm Rust helper pool over
// SCM_RIGHTS fds (POSIX) or ephemeral loopback range_url (remote), returning a
// validated Roku BIF v0 archive without forking CLI ffmpeg.
func RunBuildBIF(
	ctx context.Context,
	pool *gpupool.Pool,
	backend storage.Backend,
	relPath string,
	intervalMS int64,
	width int,
) ([]byte, error) {
	if pool == nil || !pool.Enabled() {
		return nil, gpupool.FallbackError{Reason: "background helper pool disabled"}
	}
	if intervalMS <= 0 {
		intervalMS = DefaultRustBIFIntervalMS
	}
	if width <= 0 {
		width = DefaultRustBIFWidth
	}

	inFile, rangeURL, cleanup, err := openRustMediaJobInput(ctx, backend, relPath)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	spec := RustBuildBIFSpec{
		JobID:      fmt.Sprintf("bif-%d", rustMediaJobSeq.Add(1)),
		IntervalMS: intervalMS,
		Width:      width,
		MaxFrames:  DefaultRustBIFMaxFrames,
	}
	if inFile == nil && rangeURL != "" {
		spec.InputMode = "range_url"
		spec.InputURL = rangeURL
	}

	var raw []byte
	_, err = pool.RunJobWithFDs(
		ctx,
		helperwire.JobKindBuildBIF,
		spec,
		inFile,
		nil,
		true,
		func(r io.Reader) (bool, error) {
			data, rerr := io.ReadAll(io.LimitReader(r, bif.MaxArchiveBytes+1))
			if rerr != nil {
				return false, rerr
			}
			if len(data) > bif.MaxArchiveBytes {
				return false, fmt.Errorf("rust_media_jobs: BIF archive exceeds %d bytes", bif.MaxArchiveBytes)
			}
			raw = data
			return false, nil
		},
	)
	if err != nil {
		return nil, err
	}

	if _, err := bif.Decode(bytes.NewReader(raw)); err != nil {
		return nil, fmt.Errorf("rust_media_jobs: invalid BIF archive from helper: %w", err)
	}
	return raw, nil
}

// RunDetectMarkers dispatches a background keyframe luma scan to the resident
// Rust media engine to automatically detect Intro and Credits markers.
func RunDetectMarkers(
	ctx context.Context,
	pool *gpupool.Pool,
	backend storage.Backend,
	relPath string,
	durationMS int64,
) ([]DetectedMarker, error) {
	if pool == nil || !pool.Enabled() {
		return nil, gpupool.FallbackError{Reason: "background helper pool disabled"}
	}
	inFile, rangeURL, cleanup, err := openRustMediaJobInput(ctx, backend, relPath)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	spec := RustDetectMarkersSpec{
		JobID:      fmt.Sprintf("markers-%d", rustMediaJobSeq.Add(1)),
		DurationMS: durationMS,
	}
	if inFile == nil && rangeURL != "" {
		spec.InputMode = "range_url"
		spec.InputURL = rangeURL
	}

	rawRes, err := pool.RunJobWithFDs(
		ctx,
		helperwire.JobKindDetectMarkers,
		spec,
		inFile,
		nil,
		false,
		nil,
	)
	if err != nil {
		return nil, err
	}
	if len(rawRes) == 0 {
		return nil, nil
	}
	var parsed RustDetectMarkersOutput
	if err := json.Unmarshal(rawRes, &parsed); err != nil {
		return nil, fmt.Errorf("rust_media_jobs: decode detect_markers output: %w", err)
	}
	return parsed.Markers, nil
}

// RunProbeAndBuildMediaIndex executes Phase 2 libavformat media probing and
// goby.idx.v2 index building in a single Rust helper IPC round-trip over one
// SCM_RIGHTS input file descriptor (POSIX) or ephemeral loopback range_url
// (remote S3/WebDAV). When the container/codec cannot be Tier 1 indexed,
// indexBlob is nil and indexUnsupportedReason carries the reason while facts
// still contains the complete probed stream and chapter metadata.
func RunProbeAndBuildMediaIndex(
	ctx context.Context,
	pool *gpupool.Pool,
	backend storage.Backend,
	relPath string,
	sourceMtimeNS int64,
) (facts probe.AssetFacts, indexBlob []byte, indexUnsupportedReason string, err error) {
	if pool == nil || !pool.Enabled() {
		return probe.AssetFacts{}, nil, "", gpupool.FallbackError{Reason: "background helper pool disabled"}
	}
	inFile, rangeURL, cleanup, err := openRustMediaJobInput(ctx, backend, relPath)
	if err != nil {
		return probe.AssetFacts{}, nil, "", err
	}
	defer cleanup()

	spec := RustBuildIndexSpec{
		JobID:         fmt.Sprintf("probe-idx-%d", rustMediaJobSeq.Add(1)),
		SourceMtimeNS: sourceMtimeNS,
		IncludeProbe:  true,
	}
	if inFile == nil && rangeURL != "" {
		spec.InputMode = "range_url"
		spec.InputURL = rangeURL
	}

	var raw []byte
	rawRes, err := pool.RunJobWithFDs(
		ctx,
		helperwire.JobKindBuildIndex,
		spec,
		inFile,
		nil,
		true,
		func(r io.Reader) (bool, error) {
			data, rerr := io.ReadAll(io.LimitReader(r, cmaf.MaxIndexMemoryBytes+1))
			if rerr != nil {
				return false, rerr
			}
			if int64(len(data)) > cmaf.MaxIndexMemoryBytes {
				return false, cmaf.ErrFallback{Reason: "index_blob_too_large"}
			}
			raw = data
			return false, nil
		},
	)
	if err != nil {
		return probe.AssetFacts{}, nil, "", err
	}
	if len(rawRes) == 0 {
		return probe.AssetFacts{}, nil, "", gpupool.FallbackError{Reason: "empty fused probe+index result payload"}
	}
	var out RustBuildIndexOutput
	if err := json.Unmarshal(rawRes, &out); err != nil {
		return probe.AssetFacts{}, nil, "", fmt.Errorf("rust_media_jobs: decode fused probe+index result: %w", err)
	}
	if len(out.Probe) == 0 {
		return probe.AssetFacts{}, nil, "", gpupool.FallbackError{Reason: "missing probe payload in fused build_index result"}
	}
	facts, _, err = DecodeRustProbeResult(out.Probe, ingest.ContainerHint(relPath))
	if err != nil {
		return probe.AssetFacts{}, nil, "", fmt.Errorf("rust_media_jobs: decode fused probe facts: %w", err)
	}
	if len(raw) > 0 {
		if _, _, verr := cmaf.UnmarshalMultiAudioSummary(raw, 0); verr != nil {
			return facts, nil, "invalid_index_blob", nil
		}
		indexBlob = raw
	}
	return facts, indexBlob, strings.TrimSpace(out.IndexUnsupportedReason), nil
}

// RunBuildMediaIndex dispatches a build_index job to the resident Rust helper
// pool over zero-copy SCM_RIGHTS file descriptors (POSIX) or ephemeral
// loopback range_url (remote), returning a validated binary goby.idx.v2 blob
// ready for direct BlobStore persistence or L1 decoding.
func RunBuildMediaIndex(
	ctx context.Context,
	pool *gpupool.Pool,
	backend storage.Backend,
	relPath string,
	sourceMtimeNS int64,
	videoIdx int,
	audioIdxs []int,
) ([]byte, error) {
	if pool == nil || !pool.Enabled() {
		return nil, gpupool.FallbackError{Reason: "background helper pool disabled"}
	}
	inFile, rangeURL, cleanup, err := openRustMediaJobInput(ctx, backend, relPath)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	spec := RustBuildIndexSpec{
		JobID:             fmt.Sprintf("idx-%d", rustMediaJobSeq.Add(1)),
		SourceMtimeNS:     sourceMtimeNS,
		VideoTrackIdx:     videoIdx,
		AudioTrackIdxs:    append([]int(nil), audioIdxs...),
		FallbackAutoAudio: len(audioIdxs) > 0,
	}
	if inFile == nil && rangeURL != "" {
		spec.InputMode = "range_url"
		spec.InputURL = rangeURL
	}

	var raw []byte
	_, err = pool.RunJobWithFDs(
		ctx,
		helperwire.JobKindBuildIndex,
		spec,
		inFile,
		nil,
		true,
		func(r io.Reader) (bool, error) {
			data, rerr := io.ReadAll(io.LimitReader(r, cmaf.MaxIndexMemoryBytes+1))
			if rerr != nil {
				return false, rerr
			}
			if int64(len(data)) > cmaf.MaxIndexMemoryBytes {
				return false, cmaf.ErrFallback{Reason: "index_blob_too_large"}
			}
			raw = data
			return false, nil
		},
	)
	if err != nil {
		var jerr gpupool.JobError
		if errors.As(err, &jerr) && jerr.Code == "unsupported" {
			return nil, cmaf.ErrFallback{Reason: strings.TrimSpace(jerr.Message)}
		}
		return nil, err
	}
	if len(raw) == 0 {
		return nil, gpupool.FallbackError{Reason: "empty build_index payload from helper"}
	}
	if _, _, verr := cmaf.UnmarshalMultiAudioSummary(raw, 0); verr != nil {
		return nil, fmt.Errorf("rust_media_jobs: invalid goby.idx.v2 blob from helper: %w", verr)
	}
	return raw, nil
}

// ResizeImage dispatches an image resize/transcode job to the resident Rust
// background helper pool and returns the encoded image bytes and MIME type.
func ResizeImage(
	ctx context.Context,
	pool *gpupool.Pool,
	src []byte,
	width, height, quality int,
	format string,
) ([]byte, string, error) {
	if pool == nil || !pool.Enabled() {
		return nil, "", gpupool.ErrFallbackRequired
	}
	var out bytes.Buffer
	_, err := pool.RunJobWithFDs(ctx, helperwire.JobKindResizeImage, map[string]any{
		"job_id":        "img-resize",
		"target_width":  width,
		"target_height": height,
		"quality":       quality,
		"output_format": format,
	}, nil, bytes.NewReader(src), true, func(r io.Reader) (bool, error) {
		_, cerr := io.Copy(&out, r)
		return false, cerr
	})
	if err != nil {
		return nil, "", err
	}
	ct := "image/jpeg"
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "webp":
		ct = "image/webp"
	case "png":
		ct = "image/png"
	}
	return out.Bytes(), ct, nil
}

// SubsetFont dispatches a font subsetting + optional WOFF2 encoding job to the
// resident Rust background helper pool.
func SubsetFont(
	ctx context.Context,
	pool *gpupool.Pool,
	src []byte,
	faceIndex uint32,
	codepoints []uint32,
	outputFormat string,
) ([]byte, string, error) {
	if pool == nil || !pool.Enabled() {
		return nil, "", gpupool.ErrFallbackRequired
	}
	var out bytes.Buffer
	rawRes, err := pool.RunJobWithFDs(ctx, helperwire.JobKindSubsetFont, map[string]any{
		"job_id":        "font-subset",
		"face_index":    faceIndex,
		"codepoints":    codepoints,
		"output_format": outputFormat,
	}, nil, bytes.NewReader(src), true, func(r io.Reader) (bool, error) {
		_, cerr := io.Copy(&out, r)
		return false, cerr
	})
	if err != nil {
		return nil, "", err
	}
	ct := ""
	if len(rawRes) > 0 {
		var meta struct {
			ContentType string `json:"content_type"`
		}
		if json.Unmarshal(rawRes, &meta) == nil {
			ct = meta.ContentType
		}
	}
	return out.Bytes(), ct, nil
}

// RustMediaIndexBuilder adapts the resident background gpupool.Pool to
// MediaIndexBuilder for L3 index misses.
type RustMediaIndexBuilder struct {
	pool *gpupool.Pool
}

// NewRustMediaIndexBuilder wraps pool as a MediaIndexBuilder.
func NewRustMediaIndexBuilder(pool *gpupool.Pool) *RustMediaIndexBuilder {
	return &RustMediaIndexBuilder{pool: pool}
}

var _ MediaIndexBuilder = (*RustMediaIndexBuilder)(nil)

func (b *RustMediaIndexBuilder) BuildMediaIndex(
	ctx context.Context,
	backend storage.Backend,
	relPath string,
	sourceMtimeNS int64,
	videoIdx int,
	audioIdxs []int,
) ([]byte, error) {
	if b == nil || b.pool == nil || !b.pool.Enabled() {
		return nil, ErrIndexBuilderUnavailable
	}
	raw, err := RunBuildMediaIndex(ctx, b.pool, backend, relPath, sourceMtimeNS, videoIdx, audioIdxs)
	if err != nil {
		if errors.Is(err, gpupool.ErrFallbackRequired) {
			return nil, ErrIndexBuilderUnavailable
		}
		return nil, err
	}
	return raw, nil
}
