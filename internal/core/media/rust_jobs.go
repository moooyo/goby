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
	"time"

	"github.com/moooyo/goby/internal/kernel/bif"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/indexer"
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

// RustExtractSubsSpec mirrors cmd/goby-media-worker/src/extract_subs.rs ExtractSubsSpec.
type RustExtractSubsSpec struct {
	JobID              string `json:"job_id"`
	InputMode          string `json:"input_mode,omitempty"`
	InputURL           string `json:"input_url,omitempty"`
	InputFormat        string `json:"input_format,omitempty"`
	StreamIndices      []int  `json:"stream_indices,omitempty"`
	ExtractAttachments bool   `json:"extract_attachments"`
}

// RustBuildBIFSpec mirrors cmd/goby-media-worker/src/bif.rs BuildBIFSpec.
type RustBuildBIFSpec struct {
	JobID       string `json:"job_id"`
	InputMode   string `json:"input_mode,omitempty"`
	InputURL    string `json:"input_url,omitempty"`
	InputFormat string `json:"input_format,omitempty"`
	IntervalMS  int64  `json:"interval_ms"`
	Width       int    `json:"width"`
	MaxFrames   int    `json:"max_frames"`
}

// RustDetectMarkersSpec mirrors cmd/goby-media-worker/src/markers.rs DetectMarkersSpec.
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

// RustDetectMarkersOutput mirrors cmd/goby-media-worker/src/markers.rs DetectMarkersOutput.
type RustDetectMarkersOutput struct {
	Markers       []DetectedMarker `json:"markers"`
	FramesScanned int              `json:"frames_scanned"`
	DurationMS    int64            `json:"duration_ms"`
}

// ParseExtractedSubStream decodes the binary record stream produced by
// cmd/goby-media-worker/src/extract_subs.rs:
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
// pread when the storage backend is POSIX-backed, passes a direct presigned URL
// when the backend supports presigning, or streams non-POSIX input into an
// immediately unlinked seekable temp file so libavformat stays seekable with
// zero loopback HTTP server overhead.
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

	type presigner interface {
		PresignGetURL(ctx context.Context, relPath string, ttl time.Duration) (string, error)
	}
	if ps, ok := backend.(presigner); ok {
		if u, uerr := ps.PresignGetURL(ctx, relPath, 15*time.Minute); uerr == nil && u != "" {
			return nil, u, func() {}, nil
		}
	}

	rc, oerr := backend.OpenRange(ctx, relPath, 0, -1)
	if oerr != nil {
		return nil, "", nil, oerr
	}
	defer func() { _ = rc.Close() }()

	tmp, terr := os.CreateTemp("", "goby-media-input-*")
	if terr != nil {
		return nil, "", nil, terr
	}
	_ = os.Remove(tmp.Name())
	if _, cerr := io.Copy(tmp, rc); cerr != nil {
		_ = tmp.Close()
		return nil, "", nil, cerr
	}
	if _, serr := tmp.Seek(0, io.SeekStart); serr != nil {
		_ = tmp.Close()
		return nil, "", nil, serr
	}
	return tmp, "", func() { _ = tmp.Close() }, nil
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

// PureGoMediaIndexBuilder implements MediaIndexBuilder and DirectMediaIndexBuilder
// using pure-Go on-demand MP4 moov / MKV Cues indexing with zero subprocess IPC.
type PureGoMediaIndexBuilder struct{}

var _ DirectMediaIndexBuilder = PureGoMediaIndexBuilder{}

// NewPureGoMediaIndexBuilder returns the pure-Go MediaIndexBuilder.
func NewPureGoMediaIndexBuilder() MediaIndexBuilder {
	return PureGoMediaIndexBuilder{}
}

func (PureGoMediaIndexBuilder) BuildMediaIndex(
	ctx context.Context,
	backend storage.Backend,
	relPath string,
	sourceMtimeNS int64,
	videoIdx int,
	audioIdxs []int,
) ([]byte, error) {
	return BuildMediaIndexPureGo(ctx, backend, relPath, sourceMtimeNS, videoIdx, audioIdxs)
}

// BuildDirectMediaIndex parses an MP4/MOV or MKV/WebM container directly into an
// in-memory *cmaf.MultiAudioIndex and *cmaf.PrebuiltInits without binary encoding.
func (PureGoMediaIndexBuilder) BuildDirectMediaIndex(
	ctx context.Context,
	backend storage.Backend,
	relPath string,
	videoIdx int,
	audioIdxs []int,
) (*cmaf.MultiAudioIndex, *cmaf.PrebuiltInits, error) {
	return BuildDirectMediaIndexPureGo(ctx, backend, relPath, videoIdx, audioIdxs)
}

// MarshalMediaIndex serializes an in-memory *cmaf.MultiAudioIndex and optional
// *cmaf.PrebuiltInits into a goby.idx.v2 binary blob for persistent L2 storage.
func (PureGoMediaIndexBuilder) MarshalMediaIndex(
	idx *cmaf.MultiAudioIndex,
	prebuilt *cmaf.PrebuiltInits,
	sourceMtimeNS int64,
) ([]byte, error) {
	return cmaf.MarshalMultiAudioIndex(idx, sourceMtimeNS, cmaf.IndexEncodeOptions{
		IncludePrebuiltInits: true,
		PrebuiltInits:        prebuilt,
	})
}

// BuildDirectMediaIndexPureGo parses an MP4/MOV or MKV/WebM container directly
// from backend in pure Go and returns the ready-to-use MultiAudioIndex and
// PrebuiltInits with zero binary marshal/unmarshal overhead.
func BuildDirectMediaIndexPureGo(
	ctx context.Context,
	backend storage.Backend,
	relPath string,
	videoIdx int,
	audioIdxs []int,
) (*cmaf.MultiAudioIndex, *cmaf.PrebuiltInits, error) {
	if backend == nil {
		return nil, nil, cmaf.ErrFallback{Reason: "storage_backend_unavailable"}
	}
	ra, size, err := backend.OpenReaderAt(ctx, relPath)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = ra.Close() }()

	idx, prebuilt, err := indexer.BuildMultiAudioIndex(ra, size, videoIdx, audioIdxs)
	if err != nil {
		// If explicit audio indices failed, retry with video-only / auto-detected tracks.
		if len(audioIdxs) > 0 {
			var fb cmaf.ErrFallback
			if errors.As(err, &fb) && fb.Reason == "audio_track_not_found" {
				return indexer.BuildMultiAudioIndex(ra, size, videoIdx, nil)
			}
		}
		return nil, nil, err
	}
	return idx, prebuilt, nil
}

// BuildMediaIndexPureGo parses an MP4/MOV or MKV/WebM container directly from
// backend in pure Go and returns the serialized binary index blob.
func BuildMediaIndexPureGo(
	ctx context.Context,
	backend storage.Backend,
	relPath string,
	sourceMtimeNS int64,
	videoIdx int,
	audioIdxs []int,
) ([]byte, error) {
	idx, prebuilt, err := BuildDirectMediaIndexPureGo(ctx, backend, relPath, videoIdx, audioIdxs)
	if err != nil {
		return nil, err
	}
	return cmaf.MarshalMultiAudioIndex(idx, sourceMtimeNS, cmaf.IndexEncodeOptions{
		IncludePrebuiltInits: true,
		PrebuiltInits:        prebuilt,
	})
}

// RunProbeAndBuildMediaIndex executes deep libavformat probing in the local
// goby-media-worker subprocess and builds the CMAF container index in pure Go.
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
	facts, err = NewRustMediaProber(pool, nil).Probe(ctx, backend, relPath)
	if err != nil {
		return probe.AssetFacts{}, nil, "", err
	}
	videoIdx := -1
	var audioIdxs []int
	for _, st := range facts.Streams {
		switch st.Kind {
		case probe.KindVideo:
			if videoIdx < 0 {
				videoIdx = st.Index
			}
		case probe.KindAudio:
			audioIdxs = append(audioIdxs, st.Index)
		}
	}
	if videoIdx < 0 && len(audioIdxs) == 0 {
		return facts, nil, "no_playable_tracks", nil
	}
	raw, idxErr := BuildMediaIndexPureGo(ctx, backend, relPath, sourceMtimeNS, videoIdx, audioIdxs)
	if idxErr != nil {
		var fb cmaf.ErrFallback
		if errors.As(idxErr, &fb) {
			return facts, nil, strings.TrimSpace(fb.Reason), nil
		}
		return facts, nil, idxErr.Error(), nil
	}
	return facts, raw, "", nil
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
