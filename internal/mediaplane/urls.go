package mediaplane

import (
	"fmt"
	"net/http"
	"net/url"

	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/kernel/ticket"
)

// AssetPrefix returns the canonical "/media/v1/assets/{assetID}/" capability prefix.
func AssetPrefix(assetID int64) string {
	return fmt.Sprintf("/media/v1/assets/%d/", assetID)
}

// BuildStreamURL returns the canonical signed /media/v1/ entry URL for plan
// (direct file for Tier 0, HLS v7 master.m3u8 for Tiers 1-3). When startMS > 0
// on HLS tiers, &start_ms=<startMS> is appended for Emby/HLS clients.
func BuildStreamURL(assetID int64, plan playback.MediaPlan, signedTicket string, startMS int64) string {
	q := ticket.QueryParam + "=" + url.QueryEscape(signedTicket)
	if plan.Tier == playback.TierDirectPlay {
		return fmt.Sprintf("/media/v1/assets/%d/direct?%s", assetID, q)
	}
	startParam := ""
	if startMS > 0 {
		startParam = fmt.Sprintf("&start_ms=%d", startMS)
	}
	switch plan.Tier {
	case playback.TierCMAFRemux:
		return fmt.Sprintf("/media/v1/assets/%d/remux/master.m3u8?%s%s", assetID, q, startParam)
	case playback.TierDemuxedHybrid:
		return fmt.Sprintf("/media/v1/assets/%d/hybrid/%s/master.m3u8?%s%s", assetID, url.PathEscape(plan.ProfileHash), q, startParam)
	default:
		audioParam := ""
		if plan.AudioProfileHash != "" {
			audioParam = "&audio_profile=" + url.QueryEscape(plan.AudioProfileHash)
		}
		return fmt.Sprintf("/media/v1/assets/%d/transcode/%s/master.m3u8?%s%s%s", assetID, url.PathEscape(plan.ProfileHash), q, startParam, audioParam)
	}
}

// RemuxTrackBase returns "/media/v1/assets/{assetID}/remux/{track}".
func RemuxTrackBase(assetID int64, track string) string {
	return fmt.Sprintf("/media/v1/assets/%d/remux/%s", assetID, track)
}

// AudioTrackBase is the media route shared by both manifest projections.
func AudioTrackBase(assetID int64, spec playback.AudioTrackSpec) string {
	return AssetPrefix(assetID) + audioTrackSubpath(spec)
}

func audioTrackSubpath(spec playback.AudioTrackSpec) string {
	track := "audio"
	if spec.Index >= 0 {
		track = fmt.Sprintf("audio-%d", spec.Index)
	}
	if spec.WasmRaw {
		return "remux/raw-" + track
	}
	if spec.Tier == playback.TierCMAFRemux {
		return "remux/" + track
	}
	return "hybrid/" + url.PathEscape(spec.ProfileHash) + "/audio/" + track
}

// TranscodeProfileBase returns "/media/v1/assets/{assetID}/transcode/{profile}".
func TranscodeProfileBase(assetID int64, profile string) string {
	return fmt.Sprintf("/media/v1/assets/%d/transcode/%s", assetID, url.PathEscape(profile))
}

// RouteParam describes one path or query parameter for a /media/v1/ route contract.
type RouteParam struct {
	Name        string
	Type        string // "integer", "string"
	Format      string // e.g. "int64"
	Enum        []string
	Required    bool
	Description string
}

// RouteContract describes one /media/v1/ HTTP route for code-first OpenAPI/TS generation.
type RouteContract struct {
	OperationID string
	Method      string
	Path        string
	Summary     string
	PathParams  []RouteParam
	QueryParams []RouteParam
	Statuses    []int
}

type routeBinding struct {
	contract RouteContract
	handler  func(*Service) http.HandlerFunc
}

var (
	paramAssetID = RouteParam{Name: "assetId", Type: "integer", Format: "int64", Required: true}
	paramTrack   = RouteParam{Name: "track", Type: "string", Required: true}
	paramSegment = RouteParam{Name: "segment", Type: "string", Required: true}
	paramProfile = RouteParam{Name: "profile", Type: "string", Required: true}
	paramBlobKey = RouteParam{Name: "blobKey", Type: "string", Required: true}
	paramWindow  = RouteParam{Name: "window", Type: "string", Required: true}
)

// mediaRouteTable is the single source of truth driving both Service.Handler()
// and RouteContracts() so live /media/v1/ routes and OpenAPI/TS contracts can never drift.
var mediaRouteTable = []routeBinding{
	{
		contract: RouteContract{
			OperationID: "serveStagePreview",
			Method:      http.MethodGet,
			Path:        "/media/v1/stage-previews/{itemId}/{source}/content",
			Summary:     "Serve a signed local stage preview with HTTP Range support",
			PathParams: []RouteParam{
				{Name: "itemId", Type: "integer", Format: "int64", Required: true},
				{Name: "source", Type: "string", Required: true},
			},
			Statuses: []int{200, 206, 401, 403, 404},
		},
		handler: func(s *Service) http.HandlerFunc { return s.handleStagePreview },
	},
	// Tier 0: Direct Play & Authorized Original File Download
	{
		contract: RouteContract{
			OperationID: "serveDirectPlay",
			Method:      http.MethodGet,
			Path:        "/media/v1/assets/{assetId}/direct",
			Summary:     "Tier 0 Direct Play with HTTP Range / sendfile(2) and zero-DB ticket auth",
			PathParams:  []RouteParam{paramAssetID},
			Statuses:    []int{200, 206},
		},
		handler: func(s *Service) http.HandlerFunc { return s.handleDirect },
	},
	{
		contract: RouteContract{
			OperationID: "serveAssetDownload",
			Method:      http.MethodGet,
			Path:        "/media/v1/assets/{assetId}/download",
			Summary:     "Authorized original file download with Content-Disposition attachment and HTTP Range / sendfile(2)",
			PathParams:  []RouteParam{paramAssetID},
			Statuses:    []int{200, 206, 403},
		},
		handler: func(s *Service) http.HandlerFunc { return s.handleDownload },
	},

	// Tier 1: Pure-Go CMAF Remux
	{
		contract: RouteContract{
			OperationID: "serveRemuxMaster",
			Method:      http.MethodGet,
			Path:        "/media/v1/assets/{assetId}/remux/master.m3u8",
			Summary:     "Tier 1 Pure-Go CMAF Remux HLS v7 master playlist (zero FFmpeg)",
			PathParams:  []RouteParam{paramAssetID},
			Statuses:    []int{200},
		},
		handler: func(s *Service) http.HandlerFunc { return s.handleRemuxMaster },
	},
	{
		contract: RouteContract{
			OperationID: "serveRemuxTrackPlaylist",
			Method:      http.MethodGet,
			Path:        "/media/v1/assets/{assetId}/remux/{track}/main.m3u8",
			Summary:     "Tier 1 Pure-Go CMAF Remux track media playlist",
			PathParams:  []RouteParam{paramAssetID, paramTrack},
			Statuses:    []int{200},
		},
		handler: func(s *Service) http.HandlerFunc { return s.handleRemuxPlaylist },
	},
	{
		contract: RouteContract{
			OperationID: "serveRemuxTrackInit",
			Method:      http.MethodGet,
			Path:        "/media/v1/assets/{assetId}/remux/{track}/init.mp4",
			Summary:     "Tier 1 Pure-Go CMAF Remux fMP4 initialization segment (ftyp + moov)",
			PathParams:  []RouteParam{paramAssetID, paramTrack},
			Statuses:    []int{200},
		},
		handler: func(s *Service) http.HandlerFunc { return s.handleRemuxInit },
	},
	{
		contract: RouteContract{
			OperationID: "serveRemuxTrackSegment",
			Method:      http.MethodGet,
			Path:        "/media/v1/assets/{assetId}/remux/{track}/seg/{segment}",
			Summary:     "Tier 1 Pure-Go CMAF Remux fMP4 media segment (.m4s)",
			PathParams:  []RouteParam{paramAssetID, paramTrack, paramSegment},
			Statuses:    []int{200},
		},
		handler: func(s *Service) http.HandlerFunc { return s.handleRemuxSegment },
	},

	// Tier 2: Demuxed Hybrid (Pure-Go video + Audio-only transcode)
	{
		contract: RouteContract{
			OperationID: "serveHybridMaster",
			Method:      http.MethodGet,
			Path:        "/media/v1/assets/{assetId}/hybrid/{profile}/master.m3u8",
			Summary:     "Tier 2 Demuxed Hybrid master playlist (Pure-Go video copy + audio-only transcode)",
			PathParams:  []RouteParam{paramAssetID, paramProfile},
			Statuses:    []int{200},
		},
		handler: func(s *Service) http.HandlerFunc { return s.handleHybridMaster },
	},
	{
		contract: RouteContract{
			OperationID: "serveHybridAudioPlaylist",
			Method:      http.MethodGet,
			Path:        "/media/v1/assets/{assetId}/hybrid/{profile}/audio/{track}/main.m3u8",
			Summary:     "Tier 2 Demuxed Hybrid transcoded audio track media playlist",
			PathParams:  []RouteParam{paramAssetID, paramProfile, paramTrack},
			Statuses:    []int{200},
		},
		handler: func(s *Service) http.HandlerFunc { return s.handleHybridAudioPlaylist },
	},
	{
		contract: RouteContract{
			OperationID: "serveHybridAudioInit",
			Method:      http.MethodGet,
			Path:        "/media/v1/assets/{assetId}/hybrid/{profile}/audio/{track}/init.mp4",
			Summary:     "Tier 2 Demuxed Hybrid audio initialization segment",
			PathParams:  []RouteParam{paramAssetID, paramProfile, paramTrack},
			Statuses:    []int{200},
		},
		handler: func(s *Service) http.HandlerFunc { return s.handleHybridAudioInit },
	},
	{
		contract: RouteContract{
			OperationID: "serveHybridAudioSegment",
			Method:      http.MethodGet,
			Path:        "/media/v1/assets/{assetId}/hybrid/{profile}/audio/{track}/seg/{segment}",
			Summary:     "Tier 2 Demuxed Hybrid audio media segment (.m4s)",
			PathParams:  []RouteParam{paramAssetID, paramProfile, paramTrack, paramSegment},
			Statuses:    []int{200},
		},
		handler: func(s *Service) http.HandlerFunc { return s.handleHybridAudioSegment },
	},

	// Tier 3: Windowed Deterministic Transcode (decoupled video-only track + audio/subtitle groups)
	{
		contract: RouteContract{
			OperationID: "serveTranscodeMaster",
			Method:      http.MethodGet,
			Path:        "/media/v1/assets/{assetId}/transcode/{profile}/master.m3u8",
			Summary:     "Tier 3 windowed deterministic transcode HLS v7 master playlist",
			PathParams:  []RouteParam{paramAssetID, paramProfile},
			Statuses:    []int{200},
		},
		handler: func(s *Service) http.HandlerFunc { return s.handleTranscodeMaster },
	},
	{
		contract: RouteContract{
			OperationID: "serveTranscodePlaylist",
			Method:      http.MethodGet,
			Path:        "/media/v1/assets/{assetId}/transcode/{profile}/main.m3u8",
			Summary:     "Tier 3 deterministic fixed-grid CMAF media playlist",
			PathParams:  []RouteParam{paramAssetID, paramProfile},
			Statuses:    []int{200},
		},
		handler: func(s *Service) http.HandlerFunc { return s.handleTranscodePlaylist },
	},
	{
		contract: RouteContract{
			OperationID: "serveTranscodeInit",
			Method:      http.MethodGet,
			Path:        "/media/v1/assets/{assetId}/transcode/{profile}/init.mp4",
			Summary:     "Tier 3 windowed deterministic transcode fMP4 initialization segment",
			PathParams:  []RouteParam{paramAssetID, paramProfile},
			Statuses:    []int{200},
		},
		handler: func(s *Service) http.HandlerFunc { return s.handleTranscodeInit },
	},
	{
		contract: RouteContract{
			OperationID: "serveTranscodeSegment",
			Method:      http.MethodGet,
			Path:        "/media/v1/assets/{assetId}/transcode/{profile}/seg/{segment}",
			Summary:     "Tier 3 windowed deterministic transcode fMP4 media segment ({segIdx}.m4s)",
			PathParams:  []RouteParam{paramAssetID, paramProfile, paramSegment},
			Statuses:    []int{200},
		},
		handler: func(s *Service) http.HandlerFunc { return s.handleTranscodeSegment },
	},
	{
		contract: RouteContract{
			OperationID: "serveTranscodeVideoPlaylist",
			Method:      http.MethodGet,
			Path:        "/media/v1/assets/{assetId}/transcode/{profile}/video/main.m3u8",
			Summary:     "Tier 3 decoupled video-only deterministic fixed-grid CMAF media playlist",
			PathParams:  []RouteParam{paramAssetID, paramProfile},
			Statuses:    []int{200},
		},
		handler: func(s *Service) http.HandlerFunc { return s.handleTranscodePlaylist },
	},
	{
		contract: RouteContract{
			OperationID: "serveTranscodeVideoInit",
			Method:      http.MethodGet,
			Path:        "/media/v1/assets/{assetId}/transcode/{profile}/video/init.mp4",
			Summary:     "Tier 3 decoupled video-only fMP4 initialization segment",
			PathParams:  []RouteParam{paramAssetID, paramProfile},
			Statuses:    []int{200},
		},
		handler: func(s *Service) http.HandlerFunc { return s.handleTranscodeInit },
	},
	{
		contract: RouteContract{
			OperationID: "serveTranscodeVideoSegment",
			Method:      http.MethodGet,
			Path:        "/media/v1/assets/{assetId}/transcode/{profile}/video/seg/{segment}",
			Summary:     "Tier 3 decoupled video-only fMP4 media segment ({segIdx}.m4s)",
			PathParams:  []RouteParam{paramAssetID, paramProfile, paramSegment},
			Statuses:    []int{200},
		},
		handler: func(s *Service) http.HandlerFunc { return s.handleTranscodeSegment },
	},

	// WebVTT HLS subtitle playlists, subsetted ASS fonts & chunked PGS streaming
	{
		contract: RouteContract{
			OperationID: "serveSubtitlePlaylist",
			Method:      http.MethodGet,
			Path:        "/media/v1/assets/{assetId}/sub/{track}/main.m3u8",
			Summary:     "HLS v7 WebVTT subtitle media playlist shared across Tier 1, Tier 2, and Tier 3",
			PathParams:  []RouteParam{paramAssetID, paramTrack},
			Statuses:    []int{200},
		},
		handler: func(s *Service) http.HandlerFunc { return s.handleSubtitlePlaylist },
	},
	{
		contract: RouteContract{
			OperationID: "serveSubtitleVTT",
			Method:      http.MethodGet,
			Path:        "/media/v1/assets/{assetId}/sub/{track}/sub.vtt",
			Summary:     "UTF-8 WebVTT subtitle track served from BlobStore or live MKV extraction",
			PathParams:  []RouteParam{paramAssetID, paramTrack},
			Statuses:    []int{200},
		},
		handler: func(s *Service) http.HandlerFunc { return s.handleSubtitleVTT },
	},
	{
		contract: RouteContract{
			OperationID: "serveSubtitleASS",
			Method:      http.MethodGet,
			Path:        "/media/v1/assets/{assetId}/sub/{track}/sub.ass",
			Summary:     "UTF-8 ASS/SSA subtitle track served from BlobStore or live MKV extraction",
			PathParams:  []RouteParam{paramAssetID, paramTrack},
			Statuses:    []int{200},
		},
		handler: func(s *Service) http.HandlerFunc { return s.handleSubtitleASS },
	},
	{
		contract: RouteContract{
			OperationID: "serveSubtitleFont",
			Method:      http.MethodGet,
			Path:        "/media/v1/assets/{assetId}/sub/{track}/fonts/{blobKey}",
			Summary:     "Per-track subsetted (WOFF2/SFNT) embedded font for client ASS rendering with transparent raw fallback",
			PathParams:  []RouteParam{paramAssetID, paramTrack, paramBlobKey},
			QueryParams: []RouteParam{{Name: "face", Type: "integer"}},
			Statuses:    []int{200, 304, 401, 403, 404},
		},
		handler: func(s *Service) http.HandlerFunc { return s.handleSubtitleFont },
	},
	{
		contract: RouteContract{
			OperationID: "servePGSManifest",
			Method:      http.MethodGet,
			Path:        "/media/v1/assets/{assetId}/sub/{track}/pgs/manifest.json",
			Summary:     "Epoch-aligned 60-second chunked streaming manifest for a Blu-ray PGS subtitle track",
			PathParams:  []RouteParam{paramAssetID, paramTrack},
			Statuses:    []int{200, 304, 401, 403, 404},
		},
		handler: func(s *Service) http.HandlerFunc { return s.handlePGSManifest },
	},
	{
		contract: RouteContract{
			OperationID: "servePGSWindow",
			Method:      http.MethodGet,
			Path:        "/media/v1/assets/{assetId}/sub/{track}/pgs/{window}",
			Summary:     "Self-contained Epoch-aligned Blu-ray PGS .sup byte window for sliding-window client rendering",
			PathParams:  []RouteParam{paramAssetID, paramTrack, paramWindow},
			Statuses:    []int{200, 304, 401, 403, 404},
		},
		handler: func(s *Service) http.HandlerFunc { return s.handlePGSWindow },
	},

	// Trickplay BIF scrub thumbnails
	{
		contract: RouteContract{
			OperationID: "serveTrickplayBIF",
			Method:      http.MethodGet,
			Path:        "/media/v1/assets/{assetId}/trickplay.bif",
			Summary:     "Immutable Roku/Emby/Jellyfin BIF v0 trickplay scrub thumbnail archive for an asset",
			PathParams:  []RouteParam{paramAssetID},
			Statuses:    []int{200, 304, 401, 403, 404},
		},
		handler: func(s *Service) http.HandlerFunc { return s.handleTrickplayBIF },
	},

	// Content-addressed immutable Blobs & quantized resized Images
	{
		contract: RouteContract{
			OperationID: "serveBlob",
			Method:      http.MethodGet,
			Path:        "/media/v1/blobs/{blobKey}",
			Summary:     "Immutable SHA-256 content-addressed artwork, subtitle, or deduplicated ASS font delivery authorized by an object-scoped b1 blob ticket",
			PathParams:  []RouteParam{paramBlobKey},
			Statuses:    []int{200, 304, 401, 403},
		},
		handler: func(s *Service) http.HandlerFunc { return s.handleBlob },
	},
	{
		contract: RouteContract{
			OperationID: "serveImage",
			Method:      http.MethodGet,
			Path:        "/media/v1/images/{blobKey}",
			Summary:     "Quantized on-demand artwork resize and immutable delivery authorized by an object-scoped b1 blob ticket",
			PathParams:  []RouteParam{paramBlobKey},
			QueryParams: []RouteParam{
				{Name: "w", Type: "integer"},
				{Name: "h", Type: "integer"},
				{Name: "q", Type: "integer"},
				{Name: "fmt", Type: "string", Enum: []string{"jpeg", "png"}},
			},
			Statuses: []int{200, 304, 401, 403},
		},
		handler: func(s *Service) http.HandlerFunc { return s.handleImage },
	},
}

// RouteContracts returns a copy of all /media/v1/ HTTP route contracts in
// deterministic registration order.
func RouteContracts() []RouteContract {
	out := make([]RouteContract, len(mediaRouteTable))
	for i, b := range mediaRouteTable {
		out[i] = b.contract
	}
	return out
}
