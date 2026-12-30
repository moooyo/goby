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

	"github.com/moooyo/goby/internal/kernel/bif"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/subtitle"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	RustSubRecordKindSubtitle         byte = 1
	RustSubRecordKindAttachment       byte = 2
	RustSubRecordKindPGSManifest      byte = 3
	RustSubRecordKindASSFontsManifest byte = 4

	MaxAttachmentBytes         = 32 << 20  // 32 MiB per embedded font attachment
	maxRustSubtitleStreamBytes = 32 << 20  // 32 MiB per extracted subtitle stream (supports full Blu-ray PGS)
	maxRustManifestBytes       = 4 << 20   // 4 MiB cap per precomputed subtitle manifest JSON
	maxRustSubExtractTotal     = 128 << 20 // 128 MiB total across all records in one job
	maxRustBufferedOutputBytes = 64 << 20  // 64 MiB cap for buffered resize_image / subset_font outputs

	DefaultRustBIFIntervalMS int64 = 10_000
	DefaultRustBIFWidth            = 320
	DefaultRustBIFMaxFrames        = 720

	DefaultRustPosterMaxWidth        = 1280
	DefaultRustPosterQuality         = 85
	MaxCapturedPosterBytes     int64 = 8 << 20
	DefaultRustPreviewMaxWidth       = 1280
	DefaultRustPreviewFPS            = 24
	DefaultRustPreviewCRF            = 28
	DefaultRustPreviewMaxBytes int64 = 12 << 20
)

var rustMediaJobSeq atomic.Uint64

// ExtractedSub holds one complete subtitle stream emitted by the Rust
// background helper's extract_subs job, along with any precomputed sidecar
// manifest JSON emitted inline during extraction.
type ExtractedSub struct {
	StreamIndex     int
	Codec           string
	Data            []byte
	PGSManifestJSON []byte
	ASSFontsJSON    []byte
}

// ExtractedFont holds one embedded font/attachment payload emitted by the
// Rust background helper's extract_subs job.
type ExtractedFont struct {
	StreamIndex int
	Filename    string
	MimeType    string
	Data        []byte
}

// Wire types generated from internal/kernel/helperwire/schema.json.
type (
	RustExtractSubsSpec     = helperwire.ExtractSubsSpec
	RustBuildBIFSpec        = helperwire.BuildBIFSpec
	RustDetectMarkersSpec   = helperwire.DetectMarkersSpec
	DetectedMarker          = helperwire.DetectedMarker
	RustDetectMarkersOutput = helperwire.DetectMarkersOutput
	RustAnalyzeVideoSpec       = helperwire.AnalyzeVideoSpec
	RustAnalyzeVideoOutput     = helperwire.AnalyzeVideoOutput
	RustCapturePosterSpec      = helperwire.CapturePosterSpec
	RustCapturePosterOutput    = helperwire.CapturePosterOutput
	RustBuildPreviewClipSpec   = helperwire.BuildPreviewClipSpec
	RustBuildPreviewClipOutput = helperwire.BuildPreviewClipOutput
)

// ParseExtractedSubStream decodes the binary record stream produced by
// cmd/goby-media-worker/crates/goby-cpu-jobs/src/extract_subs.rs:
//   - record_kind == 1 (subtitle):
//     [1B kind=1][4B BE stream_index (i32)][2B BE codec_len][codec_utf8][4B BE data_len][raw_bytes]
//   - record_kind == 2 (attachment):
//     [1B kind=2][4B BE stream_index (i32)][2B BE filename_len][filename_utf8][2B BE mime_len][mime_utf8][4B BE data_len][raw_bytes]
//   - record_kind == 3 (precomputed PGS window manifest JSON):
//     [1B kind=3][4B BE stream_index (i32)][4B BE json_len][json_bytes]
//   - record_kind == 4 (precomputed ASS font/codepoint manifest JSON):
//     [1B kind=4][4B BE stream_index (i32)][4B BE json_len][json_bytes]
func ParseExtractedSubStream(r io.Reader) (subs []ExtractedSub, fonts []ExtractedFont, err error) {
	if r == nil {
		return nil, nil, errors.New("rust_media_jobs: nil subtitle stream reader")
	}

	var (
		totalPayload int64
		kindBuf      [1]byte
		u32Buf       [4]byte
		u16Buf       [2]byte
		pgsManifests map[int][]byte
		assManifests map[int][]byte
	)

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
			for i := range subs {
				if m, ok := pgsManifests[subs[i].StreamIndex]; ok {
					subs[i].PGSManifestJSON = m
				}
				if m, ok := assManifests[subs[i].StreamIndex]; ok {
					subs[i].ASSFontsJSON = m
				}
			}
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
		case RustSubRecordKindPGSManifest:
			data, err := readData("pgs manifest", maxRustManifestBytes)
			if err != nil {
				return nil, nil, err
			}
			if len(data) > 0 {
				if pgsManifests == nil {
					pgsManifests = make(map[int][]byte)
				}
				pgsManifests[streamIdx] = data
			}
		case RustSubRecordKindASSFontsManifest:
			data, err := readData("ass fonts manifest", maxRustManifestBytes)
			if err != nil {
				return nil, nil, err
			}
			if len(data) > 0 {
				if assManifests == nil {
					assManifests = make(map[int][]byte)
				}
				assManifests[streamIdx] = data
			}
		default:
			return nil, nil, fmt.Errorf("rust_media_jobs: unknown extract_subs record kind %d", kindBuf[0])
		}
	}
}

// openRustMediaJobInput opens a read-only *os.File for zero-copy SCM_RIGHTS
// pread when the storage backend is POSIX-backed, registers a netguard-enforced
// loopback Range bridge URL for remote object backends (S3, WebDAV) so workers
// never dial external hosts or download full files to /tmp, or streams local
// non-POSIX input (e.g. MemoryBackend) into an immediately unlinked seekable
// temp file.
func openRustMediaJobInput(
	ctx context.Context,
	proxy *LoopbackRangeProxy,
	backend storage.Backend,
	relPath string,
) (inFile *os.File, rangeURL string, cleanup func(), err error) {
	return openRustMediaJobInputWithMode(ctx, proxy, backend, relPath, false)
}

func openRustMediaJobInputWithMode(
	ctx context.Context,
	proxy *LoopbackRangeProxy,
	backend storage.Backend,
	relPath string,
	randomSeek bool,
) (inFile *os.File, rangeURL string, cleanup func(), err error) {
	if backend == nil {
		return nil, "", nil, errors.New("rust_media_jobs: nil storage backend")
	}
	if strings.TrimSpace(relPath) == "" {
		return nil, "", nil, errors.New("rust_media_jobs: empty relPath")
	}

	if so, ok := backend.(storage.SeekableOpener); ok {
		rsc, _, serr := so.OpenSeekable(ctx, relPath)
		if serr != nil {
			return nil, "", nil, serr
		}
		if f, isFile := rsc.(*os.File); isFile {
			return f, "", func() { _ = f.Close() }, nil
		}
		_ = rsc.Close()
	}

	if storage.BackendProfile(backend) == storage.ProfileRemoteObject {
		var (
			u       string
			release func()
			rerr    error
		)
		if randomSeek {
			u, release, rerr = proxy.RegisterChunked(ctx, backend, relPath, DefaultRemoteRandomSeekChunkBytes)
		} else {
			u, release, rerr = proxy.Register(ctx, backend, relPath)
		}
		if rerr != nil {
			return nil, "", nil, rerr
		}
		return nil, u, release, nil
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
	proxy *LoopbackRangeProxy,
	backend storage.Backend,
	relPath string,
	streamIndices []int,
	extractFonts bool,
) ([]ExtractedSub, []ExtractedFont, error) {
	if pool == nil || !pool.Enabled() {
		return nil, nil, fmt.Errorf("%w: background helper pool disabled", gpupool.ErrHelperUnavailable)
	}
	inFile, rangeURL, cleanup, err := openRustMediaJobInputWithMode(ctx, proxy, backend, relPath, true)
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
	_, err = pool.RunJobWithFDsInLane(
		ctx,
		helperwire.LaneBackground,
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
	proxy *LoopbackRangeProxy,
	backend storage.Backend,
	relPath string,
	intervalMS int64,
	width int,
) ([]byte, error) {
	if pool == nil || !pool.Enabled() {
		return nil, fmt.Errorf("%w: background helper pool disabled", gpupool.ErrHelperUnavailable)
	}
	if intervalMS <= 0 {
		intervalMS = DefaultRustBIFIntervalMS
	}
	if width <= 0 {
		width = DefaultRustBIFWidth
	}

	inFile, rangeURL, cleanup, err := openRustMediaJobInputWithMode(ctx, proxy, backend, relPath, true)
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
	_, err = pool.RunJobWithFDsInLane(
		ctx,
		helperwire.LaneBackground,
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

	if _, err := bif.Validate(raw); err != nil {
		return nil, fmt.Errorf("rust_media_jobs: invalid BIF archive from helper: %w", err)
	}
	return raw, nil
}

// RunDetectMarkers dispatches a background keyframe luma scan to the resident
// Rust media engine to automatically detect Intro and Credits markers.
func RunDetectMarkers(
	ctx context.Context,
	pool *gpupool.Pool,
	proxy *LoopbackRangeProxy,
	backend storage.Backend,
	relPath string,
	durationMS int64,
) ([]DetectedMarker, error) {
	if pool == nil || !pool.Enabled() {
		return nil, fmt.Errorf("%w: background helper pool disabled", gpupool.ErrHelperUnavailable)
	}
	inFile, rangeURL, cleanup, err := openRustMediaJobInputWithMode(ctx, proxy, backend, relPath, true)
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

	rawRes, err := pool.RunJobWithFDsInLane(
		ctx,
		helperwire.LaneBackground,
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

// RunAnalyzeVideo dispatches a fused single-pass analyze_video job to the warm
// Rust CPU helper pool, generating a validated BIF v0 archive (when wantBIF is
// true) AND detecting intro/credits markers (when wantMarkers is true) plus
// extracting container chapters and duration in a single container open &
// keyframe decode pass.
func RunAnalyzeVideo(
	ctx context.Context,
	pool *gpupool.Pool,
	proxy *LoopbackRangeProxy,
	backend storage.Backend,
	relPath string,
	intervalMS int64,
	width int,
	durationMS int64,
	wantBIF bool,
	wantMarkers bool,
) ([]byte, RustAnalyzeVideoOutput, error) {
	if pool == nil || !pool.Enabled() {
		return nil, RustAnalyzeVideoOutput{}, fmt.Errorf("%w: background helper pool disabled", gpupool.ErrHelperUnavailable)
	}
	if intervalMS <= 0 {
		intervalMS = DefaultRustBIFIntervalMS
	}
	if width <= 0 {
		width = DefaultRustBIFWidth
	}

	inFile, rangeURL, cleanup, err := openRustMediaJobInputWithMode(ctx, proxy, backend, relPath, true)
	if err != nil {
		return nil, RustAnalyzeVideoOutput{}, err
	}
	defer cleanup()

	spec := RustAnalyzeVideoSpec{
		JobID:         fmt.Sprintf("analyze-%d", rustMediaJobSeq.Add(1)),
		DurationMS:    durationMS,
		GenerateBIF:   wantBIF,
		IntervalMS:    intervalMS,
		Width:         width,
		MaxFrames:     DefaultRustBIFMaxFrames,
		DetectMarkers: wantMarkers,
	}
	if inFile == nil && rangeURL != "" {
		spec.InputMode = "range_url"
		spec.InputURL = rangeURL
	}

	var rawBIF []byte
	var consumeFn func(io.Reader) (bool, error)
	if wantBIF {
		consumeFn = func(r io.Reader) (bool, error) {
			data, rerr := io.ReadAll(io.LimitReader(r, bif.MaxArchiveBytes+1))
			if rerr != nil {
				return false, rerr
			}
			if len(data) > bif.MaxArchiveBytes {
				return false, fmt.Errorf("rust_media_jobs: BIF archive exceeds %d bytes", bif.MaxArchiveBytes)
			}
			rawBIF = data
			return false, nil
		}
	}

	rawRes, err := pool.RunJobWithFDsInLane(
		ctx,
		helperwire.LaneBackground,
		helperwire.JobKindAnalyzeVideo,
		spec,
		inFile,
		nil,
		wantBIF,
		consumeFn,
	)
	if err != nil {
		return nil, RustAnalyzeVideoOutput{}, err
	}

	if wantBIF && len(rawBIF) > 0 {
		if _, err := bif.Validate(rawBIF); err != nil {
			return nil, RustAnalyzeVideoOutput{}, fmt.Errorf("rust_media_jobs: invalid BIF archive from analyze_video: %w", err)
		}
	}

	var out RustAnalyzeVideoOutput
	if len(rawRes) > 0 {
		if err := json.Unmarshal(rawRes, &out); err != nil {
			return nil, RustAnalyzeVideoOutput{}, fmt.Errorf("rust_media_jobs: decode analyze_video output: %w", err)
		}
	}
	return rawBIF, out, nil
}

// RunCapturePoster dispatches a capture_poster job to the warm Rust CPU helper
// pool, decoding 3 candidate keyframe timestamps (15%, 25%, 40%) and returning
// the sharpest non-black JPEG frame up to maxWidth (default 1280px).
func RunCapturePoster(
	ctx context.Context,
	pool *gpupool.Pool,
	proxy *LoopbackRangeProxy,
	backend storage.Backend,
	relPath string,
	durationMS int64,
	maxWidth int,
	quality int,
) ([]byte, RustCapturePosterOutput, error) {
	if pool == nil || !pool.Enabled() {
		return nil, RustCapturePosterOutput{}, fmt.Errorf("%w: background helper pool disabled", gpupool.ErrHelperUnavailable)
	}
	if maxWidth <= 0 {
		maxWidth = DefaultRustPosterMaxWidth
	}
	if quality <= 0 {
		quality = DefaultRustPosterQuality
	}

	inFile, rangeURL, cleanup, err := openRustMediaJobInputWithMode(ctx, proxy, backend, relPath, true)
	if err != nil {
		return nil, RustCapturePosterOutput{}, err
	}
	defer cleanup()

	spec := RustCapturePosterSpec{
		JobID:      fmt.Sprintf("poster-%d", rustMediaJobSeq.Add(1)),
		DurationMS: durationMS,
		MaxWidth:   maxWidth,
		Quality:    quality,
	}
	if inFile == nil && rangeURL != "" {
		spec.InputMode = "range_url"
		spec.InputURL = rangeURL
	}

	var jpegBytes []byte
	rawRes, err := pool.RunJobWithFDsInLane(
		ctx,
		helperwire.LaneBackground,
		helperwire.JobKindCapturePoster,
		spec,
		inFile,
		nil,
		true,
		func(r io.Reader) (bool, error) {
			data, rerr := io.ReadAll(io.LimitReader(r, MaxCapturedPosterBytes+1))
			if rerr != nil {
				return false, rerr
			}
			if int64(len(data)) > MaxCapturedPosterBytes {
				return false, fmt.Errorf("rust_media_jobs: captured poster exceeds %d bytes", MaxCapturedPosterBytes)
			}
			jpegBytes = data
			return false, nil
		},
	)
	if err != nil {
		return nil, RustCapturePosterOutput{}, err
	}
	var out RustCapturePosterOutput
	if len(rawRes) > 0 {
		if err := json.Unmarshal(rawRes, &out); err != nil {
			return nil, RustCapturePosterOutput{}, fmt.Errorf("rust_media_jobs: decode capture_poster output: %w", err)
		}
	}
	return jpegBytes, out, nil
}

// RunBuildPreviewClip dispatches a build_preview_clip job to the warm Rust CPU
// helper pool, encoding a muted multi-segment H.264 SDR faststart MP4 preview
// clip for card hover and stage backdrops.
func RunBuildPreviewClip(
	ctx context.Context,
	pool *gpupool.Pool,
	proxy *LoopbackRangeProxy,
	backend storage.Backend,
	relPath string,
	durationMS int64,
	maxWidth int,
	fps int,
	crf int,
	maxBytes int64,
) ([]byte, RustBuildPreviewClipOutput, error) {
	if pool == nil || !pool.Enabled() {
		return nil, RustBuildPreviewClipOutput{}, fmt.Errorf("%w: background helper pool disabled", gpupool.ErrHelperUnavailable)
	}
	if maxWidth <= 0 {
		maxWidth = DefaultRustPreviewMaxWidth
	}
	if fps <= 0 {
		fps = DefaultRustPreviewFPS
	}
	if crf <= 0 {
		crf = DefaultRustPreviewCRF
	}
	if maxBytes <= 0 {
		maxBytes = DefaultRustPreviewMaxBytes
	}

	inFile, rangeURL, cleanup, err := openRustMediaJobInputWithMode(ctx, proxy, backend, relPath, true)
	if err != nil {
		return nil, RustBuildPreviewClipOutput{}, err
	}
	defer cleanup()

	spec := RustBuildPreviewClipSpec{
		JobID:      fmt.Sprintf("preview-%d", rustMediaJobSeq.Add(1)),
		DurationMS: durationMS,
		MaxWidth:   maxWidth,
		FPS:        fps,
		CRF:        crf,
		MaxBytes:   maxBytes,
	}
	if inFile == nil && rangeURL != "" {
		spec.InputMode = "range_url"
		spec.InputURL = rangeURL
	}

	var mp4Bytes []byte
	rawRes, err := pool.RunJobWithFDsInLane(
		ctx,
		helperwire.LaneBackground,
		helperwire.JobKindBuildPreviewClip,
		spec,
		inFile,
		nil,
		true,
		func(r io.Reader) (bool, error) {
			data, rerr := io.ReadAll(io.LimitReader(r, maxBytes+1))
			if rerr != nil {
				return false, rerr
			}
			if int64(len(data)) > maxBytes {
				return false, fmt.Errorf("rust_media_jobs: preview clip exceeds %d bytes", maxBytes)
			}
			mp4Bytes = data
			return false, nil
		},
	)
	if err != nil {
		return nil, RustBuildPreviewClipOutput{}, err
	}
	var out RustBuildPreviewClipOutput
	if len(rawRes) > 0 {
		if err := json.Unmarshal(rawRes, &out); err != nil {
			return nil, RustBuildPreviewClipOutput{}, fmt.Errorf("rust_media_jobs: decode build_preview_clip output: %w", err)
		}
	}
	return mp4Bytes, out, nil
}

// ResizeImage dispatches an image resize/transcode job to the resident Rust
// CPU helper pool using a streaming pipe for in-memory src bytes.
func ResizeImage(
	ctx context.Context,
	pool *gpupool.Pool,
	src []byte,
	width, height, quality int,
	format string,
) ([]byte, string, error) {
	return resizeImageWithInput(ctx, pool, nil, bytes.NewReader(src), width, height, quality, format)
}

// ResizeImageFile dispatches an image resize/transcode job passing an open
// read-only *os.File directly via SCM_RIGHTS (zero pipe copy) to goby-cpu-worker.
func ResizeImageFile(
	ctx context.Context,
	pool *gpupool.Pool,
	inFile *os.File,
	width, height, quality int,
	format string,
) ([]byte, string, error) {
	if inFile == nil {
		return nil, "", errors.New("rust_media_jobs: nil image input file")
	}
	return resizeImageWithInput(ctx, pool, inFile, nil, width, height, quality, format)
}

func readBoundedWorkerOutput(dst *bytes.Buffer, r io.Reader, limit int64, kind string) error {
	n, err := io.Copy(dst, io.LimitReader(r, limit+1))
	if err != nil {
		return err
	}
	if n > limit {
		return fmt.Errorf("rust_media_jobs: %s output exceeds %d bytes", kind, limit)
	}
	return nil
}

func resizeImageWithInput(
	ctx context.Context,
	pool *gpupool.Pool,
	inFile *os.File,
	input io.Reader,
	width, height, quality int,
	format string,
) ([]byte, string, error) {
	if pool == nil || !pool.Enabled() {
		return nil, "", gpupool.ErrHelperUnavailable
	}
	var out bytes.Buffer
	_, err := pool.RunJobWithFDsInLane(ctx, helperwire.LaneInteractive, helperwire.JobKindResizeImage, helperwire.ResizeImageSpec{
		JobID:        "img-resize",
		TargetWidth:  width,
		TargetHeight: height,
		Quality:      quality,
		OutputFormat: format,
	}, inFile, input, true, func(r io.Reader) (bool, error) {
		return false, readBoundedWorkerOutput(&out, r, maxRustBufferedOutputBytes, "resize_image")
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
// resident Rust CPU helper pool using a streaming pipe for in-memory src bytes.
func SubsetFont(
	ctx context.Context,
	pool *gpupool.Pool,
	src []byte,
	faceIndex uint32,
	codepoints []uint32,
	outputFormat string,
) ([]byte, string, error) {
	return subsetFontWithInput(ctx, pool, nil, bytes.NewReader(src), faceIndex, codepoints, outputFormat)
}

// SubsetFontFile dispatches a font subsetting job passing an open read-only
// *os.File directly via SCM_RIGHTS (zero pipe copy) to goby-cpu-worker.
func SubsetFontFile(
	ctx context.Context,
	pool *gpupool.Pool,
	inFile *os.File,
	faceIndex uint32,
	codepoints []uint32,
	outputFormat string,
) ([]byte, string, error) {
	if inFile == nil {
		return nil, "", errors.New("rust_media_jobs: nil font input file")
	}
	return subsetFontWithInput(ctx, pool, inFile, nil, faceIndex, codepoints, outputFormat)
}

func subsetFontWithInput(
	ctx context.Context,
	pool *gpupool.Pool,
	inFile *os.File,
	input io.Reader,
	faceIndex uint32,
	codepoints []uint32,
	outputFormat string,
) ([]byte, string, error) {
	if pool == nil || !pool.Enabled() {
		return nil, "", gpupool.ErrHelperUnavailable
	}
	var out bytes.Buffer
	rawRes, err := pool.RunJobWithFDsInLane(ctx, helperwire.LaneInteractive, helperwire.JobKindSubsetFont, helperwire.SubsetFontSpec{
		JobID:        "font-subset",
		FaceIndex:    faceIndex,
		Codepoints:   codepoints,
		OutputFormat: outputFormat,
	}, inFile, input, true, func(r io.Reader) (bool, error) {
		return false, readBoundedWorkerOutput(&out, r, maxRustBufferedOutputBytes, "subset_font")
	})
	if err != nil {
		return nil, "", err
	}
	ct := ""
	if len(rawRes) > 0 {
		var meta helperwire.SubsetFontOutput
		if json.Unmarshal(rawRes, &meta) == nil {
			ct = meta.ContentType
		}
	}
	return out.Bytes(), ct, nil
}

// RustScannedFontFace is the generated OpenType face-name wire contract.
type RustScannedFontFace = helperwire.ScannedFontFace

// RustScanFontNamesOutput wraps helperwire.ScanFontNamesOutput to attach
// subtitle conversion helpers while preserving exact wire fields and tags.
type RustScanFontNamesOutput helperwire.ScanFontNamesOutput

// SubtitleFaces converts the HarfBuzz scanned faces into subtitle.FontFaceNames.
func (o RustScanFontNamesOutput) SubtitleFaces() []subtitle.FontFaceNames {
	if !o.Valid || len(o.Faces) == 0 {
		return nil
	}
	faces := make([]subtitle.FontFaceNames, len(o.Faces))
	for i, f := range o.Faces {
		faces[i] = subtitle.FontFaceNames{
			FaceIndex: f.FaceIndex,
			Names:     f.Names,
		}
	}
	return faces
}

// ScanFontNames dispatches a HarfBuzz SFNT/TTC name-table scan to the resident
// Rust CPU helper pool (interactive lane, using the resident memfd slab for
// small inputs and returning JSON in the control frame with zero output pipes).
func ScanFontNames(ctx context.Context, pool *gpupool.Pool, src []byte) (RustScanFontNamesOutput, error) {
	return ScanFontNamesInLane(ctx, pool, helperwire.LaneInteractive, src)
}

// ScanFontNamesFile dispatches a zero-copy HarfBuzz SFNT/TTC name-table scan
// passing an open read-only *os.File via SCM_RIGHTS so goby-cpu-worker mmaps
// the font directly without copying up to 128 MiB TTCs into heap.
func ScanFontNamesFile(ctx context.Context, pool *gpupool.Pool, inFile *os.File) (RustScanFontNamesOutput, error) {
	return ScanFontNamesFileInLane(ctx, pool, helperwire.LaneInteractive, inFile)
}

// ScanFontNamesInLane dispatches a HarfBuzz SFNT/TTC name-table scan on an
// explicit priority lane (interactive or background).
func ScanFontNamesInLane(ctx context.Context, pool *gpupool.Pool, lane string, src []byte) (RustScanFontNamesOutput, error) {
	return scanFontNamesWithInput(ctx, pool, lane, nil, bytes.NewReader(src))
}

// ScanFontNamesFileInLane dispatches a zero-copy file-FD HarfBuzz SFNT/TTC
// name-table scan on an explicit priority lane (interactive or background).
func ScanFontNamesFileInLane(ctx context.Context, pool *gpupool.Pool, lane string, inFile *os.File) (RustScanFontNamesOutput, error) {
	if inFile == nil {
		return RustScanFontNamesOutput{}, errors.New("rust_media_jobs: nil font input file")
	}
	return scanFontNamesWithInput(ctx, pool, lane, inFile, nil)
}

func scanFontNamesWithInput(
	ctx context.Context,
	pool *gpupool.Pool,
	lane string,
	inFile *os.File,
	input io.Reader,
) (RustScanFontNamesOutput, error) {
	if pool == nil || !pool.Enabled() {
		return RustScanFontNamesOutput{}, gpupool.ErrHelperUnavailable
	}
	if lane == "" {
		lane = helperwire.LaneInteractive
	}
	rawRes, err := pool.RunJobWithFDsInLane(ctx, lane, helperwire.JobKindScanFontNames, helperwire.ScanFontNamesSpec{
		JobID: fmt.Sprintf("font-scan-%d", rustMediaJobSeq.Add(1)),
	}, inFile, input, false, nil)
	if err != nil {
		return RustScanFontNamesOutput{}, err
	}
	if len(rawRes) == 0 {
		return RustScanFontNamesOutput{}, nil
	}
	var out RustScanFontNamesOutput
	if err := json.Unmarshal(rawRes, &out); err != nil {
		return RustScanFontNamesOutput{}, fmt.Errorf("rust_media_jobs: decode scan_font_names output: %w", err)
	}
	return out, nil
}
