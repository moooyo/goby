package media

import (
	"context"
	"errors"
	"path"
	"reflect"
	"strings"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/kernel/hwspec"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	// TrickplayBIFFilename is the canonical attachment filename for BIF v0 trickplay archives.
	TrickplayBIFFilename = "trickplay.bif"
	// ContentTypeBIF is the MIME type served for .bif trickplay archives.
	ContentTypeBIF = "application/x-bif"
)

// Sentinel errors shared between core media stores and mediaplane delivery.
var (
	ErrAssetNotFound = errors.New("mediaplane: asset not found")
)

// AssetMeta describes the immutable, protocol-neutral technical metadata of a
// physical media asset required by the hot delivery plane.
type AssetMeta struct {
	AssetID       int64
	ItemID        int64
	LibraryID     int64
	LibraryKind   string
	StorageURI    string
	RelPath       string
	FileSize      int64
	MtimeNS       int64
	Container     string
	DurationMS    int64
	MediaRevision int32
	ProbeSource   string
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
	DVBLCompatID  int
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

// AssetMetaResolver resolves an asset ID into its pure technical metadata
// (PostgreSQL / in-memory cache only) without touching or opening any physical
// storage backend.
type AssetMetaResolver interface {
	ResolveAssetMeta(ctx context.Context, assetID int64) (AssetMeta, error)
}

// AssetResolver resolves an asset ID into its technical metadata and read-only
// storage backend. In production this is backed by a short-lived in-memory cache
// or catalog read model so hot segment requests perform zero database round trips.
type AssetResolver interface {
	ResolveAsset(ctx context.Context, assetID int64) (AssetMeta, storage.Backend, error)
}

// LibraryTargetResolver resolves a library ID into its read-only ingest scan target.
type LibraryTargetResolver func(ctx context.Context, libraryID int64) (ingest.LibraryTarget, error)

// ExternalSubtitleRecord describes one sidecar subtitle file ingested into
// blob.Store and registered on a media asset.
type ExternalSubtitleRecord struct {
	Codec        string
	Language     string
	Title        string
	IsDefault    bool
	IsForced     bool
	BlobKey      string
	SidecarStamp string
}

// ExternalSubtitleStore persists external sidecar subtitle streams for an asset.
type ExternalSubtitleStore interface {
	ReplaceSidecarSubtitles(ctx context.Context, assetID int64, mediaRevision int32, subtitleDigest string, subs []ExternalSubtitleRecord) (bool, error)
}

// EmbeddedSubtitleStore optionally updates extracted blob keys and converted
// codecs (for example mov_text or subrip -> webvtt) on embedded subtitle streams
// so players can serve them without burn-in. Implementations fence writes on
// mediaRevision when mediaRevision > 0.
type EmbeddedSubtitleStore interface {
	SetEmbeddedSubtitleBlobAndCodec(ctx context.Context, assetID int64, mediaRevision int32, streamIndex int, blobKey, codec string) error
}

// MediaAttachmentStore optionally persists extracted embedded asset attachments
// (such as ASS font files or trickplay.bif archives) onto media_assets.attachments.
type MediaAttachmentStore interface {
	UpsertMediaAttachments(ctx context.Context, assetID int64, attachments []catalog.MediaAttachment) error
}

// MediaMarkerStore optionally persists extracted container chapter markers onto
// media_assets.markers.
type MediaMarkerStore interface {
	ReplaceContainerChapters(ctx context.Context, assetID int64, chapters []probe.ChapterFacts) error
}

// AutoMarkerStore optionally persists automatically detected intro/credits markers.
type AutoMarkerStore interface {
	UpsertAutoDetectedMarkers(ctx context.Context, assetID int64, markers []DetectedMarker) error
}

// AssetItemIDResolver optionally resolves a media_assets.id to its owning catalog item_id.
type AssetItemIDResolver interface {
	ResolveAssetItemID(ctx context.Context, assetID int64) (int64, error)
}

// IsMKVContainer reports whether container/relPath identifies a Matroska or WebM container.
func IsMKVContainer(container, relPath string) bool {
	key := strings.ToLower(strings.TrimSpace(container))
	if key == "" {
		key = strings.TrimPrefix(strings.ToLower(path.Ext(relPath)), ".")
	}
	switch key {
	case "mkv", "matroska", "webm":
		return true
	default:
		return false
	}
}

// IsCMAFIndexableContainer reports whether container/relPath is a CMAF-indexable
// MP4/MOV/MKV/WebM container.
func IsCMAFIndexableContainer(container, relPath string) bool {
	key := strings.ToLower(strings.TrimSpace(container))
	if key == "" {
		key = strings.TrimPrefix(strings.ToLower(path.Ext(relPath)), ".")
	}
	switch key {
	case "mp4", "m4v", "mov", "mkv", "matroska", "webm":
		return true
	default:
		return false
	}
}

// ResolveIndexTrackSelection computes the deterministic 0-based video and audio
// container track indices selected when indexing asset. For Matroska/WebM assets,
// all audio tracks (including non-CMAF Blu-ray/legacy codecs such as TrueHD, DTS,
// PCM, Vorbis, and MP3) are included so goby.idx.v2 captures the full track table.
func ResolveIndexTrackSelection(asset AssetMeta) (videoIdx int, audioIdxs []int) {
	if IsMKVContainer(asset.Container, asset.RelPath) {
		return resolveVideoTrackIndex(asset), selectAllAudioTrackIndices(asset)
	}
	return resolveVideoTrackIndex(asset), selectCMAFAudioTrackIndices(asset)
}

func resolveVideoTrackIndex(asset AssetMeta) int {
	if asset.Video != nil && asset.Video.Index >= 0 {
		return asset.Video.Index
	}
	taken := make(map[int]bool, len(asset.AudioTracks)+len(asset.Subtitles))
	for _, a := range asset.AudioTracks {
		if a.Index >= 0 {
			taken[a.Index] = true
		}
	}
	for _, sub := range asset.Subtitles {
		if !sub.IsExternal && sub.Index >= 0 {
			taken[sub.Index] = true
		}
	}
	for idx := 0; idx < 16; idx++ {
		if !taken[idx] {
			return idx
		}
	}
	return 0
}

func selectAllAudioTrackIndices(asset AssetMeta) []int {
	if len(asset.AudioTracks) == 0 {
		return nil
	}
	seen := make(map[int]bool, len(asset.AudioTracks))
	out := make([]int, 0, len(asset.AudioTracks))
	for _, tr := range asset.AudioTracks {
		if tr.Index < 0 || seen[tr.Index] {
			continue
		}
		seen[tr.Index] = true
		out = append(out, tr.Index)
	}
	return out
}

func selectCMAFAudioTrackIndices(asset AssetMeta) []int {
	if len(asset.AudioTracks) == 0 {
		return nil
	}
	seen := make(map[int]bool, len(asset.AudioTracks))
	out := make([]int, 0, len(asset.AudioTracks))
	for _, tr := range asset.AudioTracks {
		if tr.Index < 0 || seen[tr.Index] {
			continue
		}
		if tr.Codec != "" && !isCMAFAudioCodecName(tr.Codec) {
			continue
		}
		seen[tr.Index] = true
		out = append(out, tr.Index)
	}
	return out
}

// SameBlobStore reports whether a and b reference the exact same underlying
// blob.Store instance without panicking on uncomparable concrete types.
func SameBlobStore(a, b blob.Store) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	if va.Type() != vb.Type() {
		return false
	}
	if va.Kind() == reflect.Pointer {
		return va.Pointer() == vb.Pointer()
	}
	return va.Comparable() && va.Interface() == vb.Interface()
}

func isCMAFAudioCodecName(codec string) bool {
	switch hwspec.NormalizeCodec(codec) {
	case "aac", "opus", "ac3", "eac3", "flac",
		"truehd", "mlp", "dts", "dca":
		return true
	default:
		return false
	}
}
