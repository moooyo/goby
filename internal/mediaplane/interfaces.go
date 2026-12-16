package mediaplane

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

// Transcode execution modes passed to TranscodeProvider.EnsureSegment.
const (
	TranscodeModeAudioCMAF  = "audio_cmaf"
	TranscodeModeWindowCMAF = "window_cmaf"
)

// Sentinel errors returned by mediaplane operations and mapped to HTTP status codes.
var (
	ErrUnauthorized      = errors.New("mediaplane: unauthorized")
	ErrForbidden         = errors.New("mediaplane: forbidden")
	ErrTicketRevoked     = errors.New("mediaplane: ticket revoked")
	ErrAssetNotFound     = media.ErrAssetNotFound
	ErrBlobNotFound      = errors.New("mediaplane: blob not found")
	ErrTrackNotFound     = errors.New("mediaplane: track not found")
	ErrInvalidRequest    = errors.New("mediaplane: invalid request")
	ErrInvalidSegment    = errors.New("mediaplane: invalid segment")
	ErrPoolExhausted     = errors.New("mediaplane: transcode pool exhausted")
	ErrNoTranscoder      = errors.New("mediaplane: transcode provider unavailable")
	ErrRequestPreempted = errors.New("mediaplane: request preempted")
	ErrStreamIdle       = errors.New("mediaplane: stream idle timeout")
)

// Canonical pure media asset metadata types aliased from internal/core/media so
// core packages never depend on internal/mediaplane.
type (
	AssetMeta              = media.AssetMeta
	AttachmentMeta         = media.AttachmentMeta
	VideoTrackMeta         = media.VideoTrackMeta
	TrackMeta              = media.TrackMeta
	SubtitleMeta           = media.SubtitleMeta
	AssetResolver          = media.AssetResolver
	RemuxInput             = media.RustRemuxInput
	RemuxIndex             = media.RemuxIndex
	RemuxVideoTrack        = media.RemuxVideoTrack
	RemuxAudioTrack        = media.RemuxAudioTrack
	RemuxSubtitleTrack     = media.RemuxSubtitleTrack
	RemuxColorInfo         = media.RemuxColorInfo
	RemuxKeyframe          = media.RemuxKeyframe
	RemuxSegmentEntry      = media.RemuxSegmentEntry
	RemuxSegmentRequest    = media.RemuxSegmentRequest
	RemuxSegmentResult     = media.RemuxSegmentResult
	RemuxRawAudioRequest   = media.RemuxRawAudioRequest
	RemuxRawAudioResult    = media.RemuxRawAudioResult
	ExtractTextSubsResult  = media.ExtractTextSubsResult
	ExtractPGSWindowResult = media.ExtractPGSWindowResult
)

// RemuxEngine executes Tier-1 CMAF container indexing, init/segment remuxing,
// GBRA raw-audio packing, and embedded text/PGS subtitle extraction.
// Implemented in production by *media.RustRemuxEngine (goby-cpu-worker).
type RemuxEngine interface {
	BuildIndex(ctx context.Context, input RemuxInput, gridMS int64, videoIdx int, audioIdxs []int) (*RemuxIndex, error)
	BuildInit(ctx context.Context, input RemuxInput, streamIdx int) ([]byte, error)
	RemuxSegment(ctx context.Context, input RemuxInput, req RemuxSegmentRequest) ([]byte, RemuxSegmentResult, error)
	RemuxSegmentToArena(ctx context.Context, input RemuxInput, req RemuxSegmentRequest, arena *segcache.ArenaFile) (RemuxSegmentResult, error)
	RemuxRawAudio(ctx context.Context, input RemuxInput, req RemuxRawAudioRequest) ([]byte, RemuxRawAudioResult, error)
	RemuxRawAudioToArena(ctx context.Context, input RemuxInput, req RemuxRawAudioRequest, arena *segcache.ArenaFile) (RemuxRawAudioResult, error)
	ExtractTextSubtitles(ctx context.Context, input RemuxInput, streamIdx int, format string, startMS, endMS int64) (ExtractTextSubsResult, error)
	ExtractPGSWindow(ctx context.Context, input RemuxInput, streamIdx int, startMS, endMS int64) (ExtractPGSWindowResult, error)
}

var _ RemuxEngine = (*media.RustRemuxEngine)(nil)

// TranscodeSpec holds structured playback planner encoding targets decoded
// directly from a stateless canonical ProfileHash token, preserving exact
// aspect-ratio dimensions, selected audio/subtitle tracks, bit depth, and HDR
// tone-mapping with zero shared state.
type TranscodeSpec struct {
	VideoCodec       string
	AudioCodec       string
	TargetWidth      int
	TargetHeight     int
	VideoBitrateBPS  int64
	AudioChannels    int
	TargetBitDepth   int
	ToneMapSDR       bool
	SelectedAudioIdx int
	BurnSubtitleIdx  int // -1 if no burn-in
}

// TranscodeRequest describes one on-demand Tier 2 (audio_cmaf) or Tier 3
// (window_cmaf) CMAF init or media segment generation request.
type TranscodeRequest struct {
	SeekByTime        bool   // explicit time jump, not part of the output identity
	Mode              string // "audio_cmaf" | "window_cmaf"
	Asset             AssetMeta
	Backend           storage.Backend
	Claims            ticket.Claims
	ProfileHash       string
	Track             string // e.g. "video" or "audio-1"
	AudioTrackIdx     int    // 0-based container audio track index (-1 if video-only / none)
	SegmentIndex      int    // -1 for init.mp4, >=0 for segN.m4s
	GridMS            int64  // deterministic segment grid size in milliseconds (default 2000)
	StartMS           int64  // segment start timestamp in milliseconds (0 for init)
	DurationMS        int64  // segment duration in milliseconds (0 for init)
	Spec              *TranscodeSpec
	SegmentSchedule       []cmaf.SegmentSpec
	OpenRemoteRangeURL    func(ctx context.Context) (url string, cleanup func(), err error)
	DemuxWindowReader     func(ctx context.Context, startMS, windowMS int64) (rc io.ReadCloser, preRollMS int64, err error)
	DemuxInputFormat      string // e.g. "mp4" when DemuxWindowReader produces fMP4
	SkipInitialCacheCheck bool   // set when outer delivery already probed segcache and missed
}

// TranscodeProvider decouples mediaplane from core/compute via dependency inversion.
type TranscodeProvider interface {
	EnsureSegment(ctx context.Context, req TranscodeRequest) ([]byte, error)
}

// ZeroCopyMediaFrameTranscodeProvider is optionally implemented by
// TranscodeProvider adapters capable of streaming sub-segment CMAF parts as
// borrowed zero-copy *segcache.SegmentHandles so HTTP delivery can stream live
// Arena parts and warm segcache hits directly via kernel sendfile(2).
type ZeroCopyMediaFrameTranscodeProvider interface {
	StreamSegmentHandles(ctx context.Context, req TranscodeRequest, writePart func(hdr mediaframe.Header, part *segcache.SegmentHandle) error) (fromCache bool, err error)
}

// segmentCachingTranscoder is optionally implemented by TranscodeProvider
// adapters (such as compute.Scheduler) that populate the shared segcache.Store
// and coalesce concurrent in-flight requests internally. When CachesSegments
// returns true, Service checks segcache.Get first and invokes EnsureSegment
// directly on miss to avoid duplicate Put / S3 upload writes.
type segmentCachingTranscoder interface {
	CachesSegments() bool
}

// RevocationChecker checks whether signed capability ticket claims have been
// invalidated in memory. Directly satisfied by *identity.RevocationCache.
type RevocationChecker interface {
	IsTicketRevoked(claims ticket.Claims, now time.Time) bool
}

// poolExhaustedError allows decoupled compute providers to signal hardware/slot
// pool saturation without importing mediaplane directly.
type poolExhaustedError interface {
	error
	PoolExhausted() bool
}

// retryAfterError allows decoupled compute providers to supply a custom
// Retry-After duration in seconds for HTTP 503 responses.
type retryAfterError interface {
	error
	RetryAfterSeconds() int
}

// requestPreemptedError allows decoupled compute providers to signal that a
// segment request was superseded by a newer seek on the same session.
type requestPreemptedError interface {
	error
	RequestPreempted() bool
}

// streamIdleError allows decoupled compute providers to signal an idle transcode
// stream timeout without importing mediaplane directly.
type streamIdleError interface {
	error
	StreamIdle() bool
}
