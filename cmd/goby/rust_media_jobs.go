package main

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
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	rustSubRecordKindSubtitle   byte = 1
	rustSubRecordKindAttachment byte = 2

	maxRustSubtitleStreamBytes = 32 << 20  // 32 MiB per extracted subtitle stream (supports full Blu-ray PGS)
	maxRustSubExtractTotal     = 128 << 20 // 128 MiB total across all records in one job

	defaultRustBIFIntervalMS int64 = 10_000
	defaultRustBIFWidth            = 320
	defaultRustBIFMaxFrames        = 720
)

var rustMediaJobSeq atomic.Uint64

// rustExtractedSub holds one complete text subtitle stream emitted by the
// Rust background helper's extract_subs job.
type rustExtractedSub struct {
	StreamIndex int
	Codec       string
	Data        []byte
}

// rustExtractedFont holds one embedded font/attachment payload emitted by the
// Rust background helper's extract_subs job.
type rustExtractedFont struct {
	StreamIndex int
	Filename    string
	MimeType    string
	Data        []byte
}

type rustExtractSubsSpec struct {
	JobID              string `json:"job_id"`
	InputURL           string `json:"input_url,omitempty"`
	InputFormat        string `json:"input_format,omitempty"`
	StreamIndices      []int  `json:"stream_indices,omitempty"`
	ExtractAttachments bool   `json:"extract_attachments"`
}

type rustBuildBIFSpec struct {
	JobID       string `json:"job_id"`
	InputURL    string `json:"input_url,omitempty"`
	InputFormat string `json:"input_format,omitempty"`
	IntervalMS  int64  `json:"interval_ms"`
	Width       int    `json:"width"`
	MaxFrames   int    `json:"max_frames"`
}

// parseRustExtractedSubStream decodes the binary record stream produced by
// cmd/goby-gpu-helper/src/extract_subs.rs:
//   - record_kind == 1 (subtitle):
//     [1B kind=1][4B BE stream_index (i32)][2B BE codec_len][codec_utf8][4B BE data_len][raw_bytes]
//   - record_kind == 2 (attachment):
//     [1B kind=2][4B BE stream_index (i32)][2B BE filename_len][filename_utf8][2B BE mime_len][mime_utf8][4B BE data_len][raw_bytes]
func parseRustExtractedSubStream(r io.Reader) (subs []rustExtractedSub, fonts []rustExtractedFont, err error) {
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
		case rustSubRecordKindSubtitle:
			codec, err := readString("subtitle codec")
			if err != nil {
				return nil, nil, err
			}
			data, err := readData("subtitle payload", maxRustSubtitleStreamBytes)
			if err != nil {
				return nil, nil, err
			}
			subs = append(subs, rustExtractedSub{
				StreamIndex: streamIdx,
				Codec:       codec,
				Data:        data,
			})
		case rustSubRecordKindAttachment:
			filename, err := readString("attachment filename")
			if err != nil {
				return nil, nil, err
			}
			mimeType, err := readString("attachment mime")
			if err != nil {
				return nil, nil, err
			}
			data, err := readData("attachment payload", maxAttachmentBytes)
			if err != nil {
				return nil, nil, err
			}
			fonts = append(fonts, rustExtractedFont{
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
// pread when the storage backend is POSIX-backed, falling back to a streaming
// OpenRange reader for remote/in-memory backends.
func openRustMediaJobInput(
	ctx context.Context,
	backend storage.Backend,
	relPath string,
) (inFile *os.File, streamReader io.ReadCloser, cleanup func(), err error) {
	if backend == nil {
		return nil, nil, nil, errors.New("rust_media_jobs: nil storage backend")
	}
	if strings.TrimSpace(relPath) == "" {
		return nil, nil, nil, errors.New("rust_media_jobs: empty relPath")
	}

	if posixPath, perr := resolvePOSIXInputPath(backend, relPath); perr == nil && posixPath != "" {
		if f, oerr := os.Open(posixPath); oerr == nil {
			return f, nil, func() { _ = f.Close() }, nil
		}
	}

	if so, ok := backend.(storage.SeekableOpener); ok {
		if rsc, _, serr := so.OpenSeekable(ctx, relPath); serr == nil {
			if f, isFile := rsc.(*os.File); isFile {
				return f, nil, func() { _ = f.Close() }, nil
			}
			_ = rsc.Close()
		}
	}

	rc, err := backend.OpenRange(ctx, relPath, 0, 0)
	if err != nil {
		return nil, nil, nil, err
	}
	return nil, rc, func() { _ = rc.Close() }, nil
}

// runRustSubtitleExtract dispatches an extract_subs job to the warm Rust
// helper pool over SCM_RIGHTS fds without forking CLI ffmpeg.
func runRustSubtitleExtract(
	ctx context.Context,
	pool *gpupool.Pool,
	backend storage.Backend,
	relPath string,
	streamIndices []int,
	extractFonts bool,
) ([]rustExtractedSub, []rustExtractedFont, error) {
	if pool == nil || !pool.Enabled() {
		return nil, nil, gpupool.FallbackError{Reason: "background helper pool disabled"}
	}
	inFile, streamReader, cleanup, err := openRustMediaJobInput(ctx, backend, relPath)
	if err != nil {
		return nil, nil, err
	}
	defer cleanup()

	spec := rustExtractSubsSpec{
		JobID:              fmt.Sprintf("sub-%d", rustMediaJobSeq.Add(1)),
		StreamIndices:      append([]int(nil), streamIndices...),
		ExtractAttachments: extractFonts,
	}

	var (
		subs  []rustExtractedSub
		fonts []rustExtractedFont
	)
	_, err = pool.RunJobWithFDs(
		ctx,
		helperwire.JobKindExtractSubs,
		spec,
		inFile,
		streamReader,
		true,
		func(r io.Reader) (bool, error) {
			var perr error
			subs, fonts, perr = parseRustExtractedSubStream(r)
			return false, perr
		},
	)
	if err != nil {
		return nil, nil, err
	}
	return subs, fonts, nil
}

// runRustBuildBIF dispatches a build_bif job to the warm Rust helper pool over
// SCM_RIGHTS fds, returning a validated Roku BIF v0 archive without forking CLI ffmpeg.
func runRustBuildBIF(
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
		intervalMS = defaultRustBIFIntervalMS
	}
	if width <= 0 {
		width = defaultRustBIFWidth
	}

	inFile, streamReader, cleanup, err := openRustMediaJobInput(ctx, backend, relPath)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	spec := rustBuildBIFSpec{
		JobID:      fmt.Sprintf("bif-%d", rustMediaJobSeq.Add(1)),
		IntervalMS: intervalMS,
		Width:      width,
		MaxFrames:  defaultRustBIFMaxFrames,
	}

	var raw []byte
	_, err = pool.RunJobWithFDs(
		ctx,
		helperwire.JobKindBuildBIF,
		spec,
		inFile,
		streamReader,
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

type rustDetectMarkersSpec struct {
	JobID              string  `json:"job_id"`
	InputURL           string  `json:"input_url,omitempty"`
	InputFormat        string  `json:"input_format,omitempty"`
	DurationMS         int64   `json:"duration_ms,omitempty"`
	MinMediaDurationMS int64   `json:"min_media_duration_ms,omitempty"`
	IntroMaxMS         int64   `json:"intro_max_ms,omitempty"`
	BlackLumaThreshold float32 `json:"black_luma_threshold,omitempty"`
}

type rustDetectedMarker struct {
	Kind       string  `json:"kind"`
	StartMS    int64   `json:"start_ms"`
	EndMS      int64   `json:"end_ms"`
	Title      string  `json:"title"`
	Confidence float32 `json:"confidence"`
}

type rustDetectMarkersOutput struct {
	Markers       []rustDetectedMarker `json:"markers"`
	FramesScanned int                  `json:"frames_scanned"`
	DurationMS    int64                `json:"duration_ms"`
}

// runRustDetectMarkers dispatches a background keyframe luma scan to the
// resident Rust media engine to automatically detect Intro and Credits markers.
func runRustDetectMarkers(
	ctx context.Context,
	pool *gpupool.Pool,
	backend storage.Backend,
	relPath string,
	durationMS int64,
) ([]rustDetectedMarker, error) {
	if pool == nil || !pool.Enabled() {
		return nil, gpupool.FallbackError{Reason: "background helper pool disabled"}
	}
	inFile, streamReader, cleanup, err := openRustMediaJobInput(ctx, backend, relPath)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	spec := rustDetectMarkersSpec{
		JobID:      fmt.Sprintf("markers-%d", rustMediaJobSeq.Add(1)),
		DurationMS: durationMS,
	}

	rawRes, err := pool.RunJobWithFDs(
		ctx,
		helperwire.JobKindDetectMarkers,
		spec,
		inFile,
		streamReader,
		false,
		nil,
	)
	if err != nil {
		return nil, err
	}
	if len(rawRes) == 0 {
		return nil, nil
	}
	var parsed rustDetectMarkersOutput
	if err := json.Unmarshal(rawRes, &parsed); err != nil {
		return nil, fmt.Errorf("rust_media_jobs: decode detect_markers output: %w", err)
	}
	return parsed.Markers, nil
}

type rustBuildIndexSpec struct {
	JobID             string `json:"job_id"`
	InputURL          string `json:"input_url,omitempty"`
	SourceMtimeNS     int64  `json:"source_mtime_ns"`
	VideoTrackIdx     int    `json:"video_track_idx"`
	AudioTrackIdxs    []int  `json:"audio_track_idxs,omitempty"`
	FallbackAutoAudio bool   `json:"fallback_auto_audio"`
	IncludeProbe      bool   `json:"include_probe,omitempty"`
}

type rustBuildIndexOutput struct {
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

// runRustProbeAndBuildMediaIndex executes Phase 2 libavformat media probing and
// goby.idx.v2 index building in a single Rust helper IPC round-trip over one
// SCM_RIGHTS input file descriptor. When the container/codec cannot be Tier 1
// indexed, indexBlob is nil and indexUnsupportedReason carries the reason while
// facts still contains the complete probed stream and chapter metadata.
func runRustProbeAndBuildMediaIndex(
	ctx context.Context,
	pool *gpupool.Pool,
	backend storage.Backend,
	relPath string,
	sourceMtimeNS int64,
) (facts probe.AssetFacts, indexBlob []byte, indexUnsupportedReason string, err error) {
	if pool == nil || !pool.Enabled() {
		return probe.AssetFacts{}, nil, "", gpupool.FallbackError{Reason: "background helper pool disabled"}
	}
	inFile, streamReader, cleanup, err := openRustMediaJobInput(ctx, backend, relPath)
	if err != nil {
		return probe.AssetFacts{}, nil, "", err
	}
	defer cleanup()

	// Non-POSIX backends (stream pipes) cannot be rewound between libavformat
	// probing and pread indexing; delegate to separate probe + build_index.
	if inFile == nil {
		return probe.AssetFacts{}, nil, "", gpupool.FallbackError{Reason: "fused probe+index requires seekable file fd"}
	}

	spec := rustBuildIndexSpec{
		JobID:         fmt.Sprintf("probe-idx-%d", rustMediaJobSeq.Add(1)),
		SourceMtimeNS: sourceMtimeNS,
		IncludeProbe:  true,
	}

	var raw []byte
	rawRes, err := pool.RunJobWithFDs(
		ctx,
		helperwire.JobKindBuildIndex,
		spec,
		inFile,
		streamReader,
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
	var out rustBuildIndexOutput
	if err := json.Unmarshal(rawRes, &out); err != nil {
		return probe.AssetFacts{}, nil, "", fmt.Errorf("rust_media_jobs: decode fused probe+index result: %w", err)
	}
	if len(out.Probe) == 0 {
		return probe.AssetFacts{}, nil, "", gpupool.FallbackError{Reason: "missing probe payload in fused build_index result"}
	}
	facts, _, err = decodeRustProbeResult(out.Probe, ingest.ContainerHint(relPath))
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

// runRustBuildMediaIndex dispatches a `build_index` job to the resident Rust
// helper pool over zero-copy SCM_RIGHTS file descriptors, returning a validated
// binary `goby.idx.v2` blob ready for direct BlobStore persistence or L1 decoding.
func runRustBuildMediaIndex(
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
	inFile, streamReader, cleanup, err := openRustMediaJobInput(ctx, backend, relPath)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	spec := rustBuildIndexSpec{
		JobID:             fmt.Sprintf("idx-%d", rustMediaJobSeq.Add(1)),
		SourceMtimeNS:     sourceMtimeNS,
		VideoTrackIdx:     videoIdx,
		AudioTrackIdxs:    append([]int(nil), audioIdxs...),
		FallbackAutoAudio: len(audioIdxs) > 0,
	}

	var raw []byte
	_, err = pool.RunJobWithFDs(
		ctx,
		helperwire.JobKindBuildIndex,
		spec,
		inFile,
		streamReader,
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

// rustMediaIndexBuilder adapts the resident background gpupool.Pool to
// mediaplane.MediaIndexBuilder for L3 index misses.
type rustMediaIndexBuilder struct {
	pool *gpupool.Pool
}

var _ mediaplane.MediaIndexBuilder = (*rustMediaIndexBuilder)(nil)

func (b *rustMediaIndexBuilder) BuildMediaIndex(
	ctx context.Context,
	backend storage.Backend,
	relPath string,
	sourceMtimeNS int64,
	videoIdx int,
	audioIdxs []int,
) ([]byte, error) {
	if b == nil || b.pool == nil || !b.pool.Enabled() {
		return nil, mediaplane.ErrIndexBuilderUnavailable
	}
	raw, err := runRustBuildMediaIndex(ctx, b.pool, backend, relPath, sourceMtimeNS, videoIdx, audioIdxs)
	if err != nil {
		if errors.Is(err, gpupool.ErrFallbackRequired) {
			return nil, mediaplane.ErrIndexBuilderUnavailable
		}
		return nil, err
	}
	return raw, nil
}
