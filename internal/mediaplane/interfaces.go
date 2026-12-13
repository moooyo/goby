package mediaplane

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/ticket"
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
	ErrAssetNotFound     = errors.New("mediaplane: asset not found")
	ErrBlobNotFound      = errors.New("mediaplane: blob not found")
	ErrTrackNotFound     = errors.New("mediaplane: track not found")
	ErrInvalidRequest    = errors.New("mediaplane: invalid request")
	ErrInvalidSegment    = errors.New("mediaplane: invalid segment")
	ErrPoolExhausted     = errors.New("mediaplane: transcode pool exhausted")
	ErrNoTranscoder      = errors.New("mediaplane: transcode provider unavailable")
	ErrRequestPreempted  = errors.New("mediaplane: request preempted")
	ErrStreamIdle        = errors.New("mediaplane: stream idle timeout")
	ErrWorkerUnavailable = errors.New("mediaplane: no matching worker available")
)

// AssetMeta describes the immutable, protocol-neutral technical metadata of a
// physical media asset required by the hot delivery plane.
type AssetMeta struct {
	AssetID       int64
	ItemID        int64
	LibraryID     int64
	RelPath       string
	FileSize      int64
	MtimeNS       int64
	Container     string
	DurationMS    int64
	MediaRevision int32
	ProbeSource   string
	IndexBlobKey  string
	IndexVersion  int16
	ContentType   string
	Video         *VideoTrackMeta
	AudioTracks   []TrackMeta
	Subtitles     []SubtitleMeta
	Attachments   []AttachmentMeta
}

// AttachmentMeta describes one deduplicated embedded attachment (e.g. ASS font) stored in BlobStore.
type AttachmentMeta struct {
	Filename string
	MimeType string
	BlobKey  string
}

// VideoTrackMeta describes the primary video stream technical properties used
// for hardware decode/encode selection and HDR tone-mapping.
type VideoTrackMeta struct {
	Index         int
	Codec         string
	Profile       string
	BitDepth      int
	Chroma        string
	Width         int
	Height        int
	ColorSpace    string
	ColorTransfer string
	DVProfile     int
	Interlaced    bool
}

// TrackMeta describes one audio stream belonging to an AssetMeta.
type TrackMeta struct {
	Index     int
	Codec     string
	Language  string
	Title     string
	Channels  int
	IsDefault bool
}

// SubtitleMeta describes one embedded or sidecar subtitle stream belonging to an AssetMeta.
type SubtitleMeta struct {
	Index      int
	Codec      string
	Language   string
	Title      string
	IsDefault  bool
	IsForced   bool
	IsExternal bool
	BlobKey    string
	RelPath    string
}

// AssetResolver resolves an asset ID into its technical metadata and read-only
// storage backend. In production this is backed by a short-lived in-memory cache
// or catalog read model so hot segment requests perform zero database round trips.
type AssetResolver interface {
	ResolveAsset(ctx context.Context, assetID int64) (AssetMeta, storage.Backend, error)
}

// TranscodeSpec holds structured playback planner encoding targets decoded
// directly from a stateless canonical ProfileHash token so any node in a
// multi-node cluster preserves exact aspect-ratio dimensions, selected
// audio/subtitle tracks, bit depth, and HDR tone-mapping with zero shared state.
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

// InternalTranscodeParams carries compact, zero-media-byte parameters forwarded
// between homogeneous goby nodes to execute a segment transcode locally on the
// stream's consistent-hash Compute Owner.
type InternalTranscodeParams struct {
	SessionID     int64
	UserID        int64
	PolicyVersion int32
	AuthGen       int64
	AssetID       int64
	MediaRevision int32
	ProfileHash   string
	Track         string
	AudioTrackIdx int
	SegmentIndex  int
	GridMS        int64
	StartMS       int64
	DurationMS    int64
	Mode          string
	Spec          *TranscodeSpec
}

// TranscodeRequest describes one on-demand Tier 2 (audio_cmaf) or Tier 3
// (window_cmaf) CMAF init or media segment generation request.
type TranscodeRequest struct {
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
	SegmentSchedule   []cmaf.SegmentSpec
	DemuxWindowReader func(ctx context.Context, startMS, windowMS int64) (rc io.ReadCloser, preRollMS int64, err error)
	DemuxInputFormat  string // e.g. "mp4" when DemuxWindowReader produces fMP4
}

// ProgressiveRequest describes a protocol-neutral progressive transcode stream
// starting at an arbitrary millisecond offset (StartMS).
type ProgressiveRequest struct {
	Asset         AssetMeta
	Backend       storage.Backend
	Claims        ticket.Claims
	ProfileHash   string
	AudioTrackIdx int
	StartMS       int64
	Container     string
}

// TranscodeProvider decouples mediaplane from core/compute via dependency inversion.
type TranscodeProvider interface {
	EnsureSegment(ctx context.Context, req TranscodeRequest) ([]byte, error)
	ServeProgressive(ctx context.Context, w http.ResponseWriter, r *http.Request, req ProgressiveRequest) error
}

// ProgressiveTranscodeProvider is optionally implemented by TranscodeProvider
// adapters capable of streaming sub-segment CMAF moof+mdat chunks progressively
// on cold transcode misses before the full deterministic segment completes.
type ProgressiveTranscodeProvider interface {
	StreamSegment(ctx context.Context, req TranscodeRequest, writeChunk func([]byte) error) (fromCache bool, err error)
}

// MediaFrameTranscodeProvider is optionally implemented by TranscodeProvider
// adapters capable of streaming sub-segment CMAF parts paired with verbatim
// mediaframe.v1 Header metadata (from live Rust/worker streams or cached
// mediaframe.SegmentBundle entries).
type MediaFrameTranscodeProvider interface {
	StreamSegmentFrames(ctx context.Context, req TranscodeRequest, writePart func(hdr mediaframe.Header, payload []byte) error) (fromCache bool, err error)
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

// workerUnavailableError allows decoupled compute providers to signal that no
// matching remote worker is currently available.
type workerUnavailableError interface {
	error
	WorkerUnavailable() bool
}
