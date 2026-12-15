package apiv1

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strings"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/cmaf/hls"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
)

// ClientCapability is the protocol-neutral JSON wire form of playback.ClientCapability.
// UnmarshalJSON accepts both snake_case native JSON and Go-marshaled playback.ClientCapability.
type ClientCapability struct {
	SupportsDirectRanges    bool     `json:"supports_direct_ranges,omitempty"`
	PreferParallelBuffering bool     `json:"prefer_parallel_buffering,omitempty"`
	RequireAudioSelection   bool     `json:"require_audio_selection,omitempty"`
	Containers              []string `json:"containers,omitempty"`
	VideoCodecs             []string `json:"video_codecs,omitempty"`
	AudioCodecs             []string `json:"audio_codecs,omitempty"`
	MaxWidth                int      `json:"max_width,omitempty"`
	MaxHeight               int      `json:"max_height,omitempty"`
	MaxBitrateBPS           int64    `json:"max_bitrate_bps,omitempty"`
	MaxAudioChannels        int      `json:"max_audio_channels,omitempty"`
	SupportsHDR             bool     `json:"supports_hdr,omitempty"`
	SupportsDV              bool     `json:"supports_dv,omitempty"`
	Supports10Bit           bool     `json:"supports_10bit,omitempty"`
	ClientASS               bool     `json:"client_ass,omitempty"`
	ClientPGS               bool     `json:"client_pgs,omitempty"`
	ClientVobSub            bool     `json:"client_vobsub,omitempty"`
	ClientVTT               bool     `json:"client_vtt,omitempty"`
	ClientWasmAudioCodecs   []string `json:"client_wasm_audio_codecs,omitempty"`
	PreferCMAFHLS           bool     `json:"prefer_cmaf_hls,omitempty"`
}

// ToCore converts ClientCapability into playback.ClientCapability.
func (c ClientCapability) ToCore() playback.ClientCapability {
	return playback.ClientCapability{
		SupportsDirectRanges:    c.SupportsDirectRanges,
		PreferParallelBuffering: c.PreferParallelBuffering,
		RequireAudioSelection:   c.RequireAudioSelection,
		Containers:              c.Containers,
		VideoCodecs:             c.VideoCodecs,
		AudioCodecs:             c.AudioCodecs,
		MaxWidth:                c.MaxWidth,
		MaxHeight:               c.MaxHeight,
		MaxBitrateBPS:           c.MaxBitrateBPS,
		MaxAudioChannels:        c.MaxAudioChannels,
		SupportsHDR:             c.SupportsHDR,
		SupportsDV:              c.SupportsDV,
		Supports10Bit:           c.Supports10Bit,
		ClientASS:               c.ClientASS,
		ClientPGS:               c.ClientPGS,
		ClientVobSub:            c.ClientVobSub,
		ClientVTT:               c.ClientVTT,
		ClientWasmAudioCodecs:   c.ClientWasmAudioCodecs,
		PreferCMAFHLS:           c.PreferCMAFHLS,
	}
}

// UnmarshalJSON accepts snake_case native JSON fields and falls back to PascalCase
// fields from playback.ClientCapability when marshaled directly.
func (c *ClientCapability) UnmarshalJSON(data []byte) error {
	type alias ClientCapability
	var snake alias
	if err := json.Unmarshal(data, &snake); err != nil {
		return err
	}
	var core playback.ClientCapability
	if err := json.Unmarshal(data, &core); err != nil {
		return err
	}
	merged := ClientCapability(snake)
	if len(merged.Containers) == 0 && len(core.Containers) > 0 {
		merged.Containers = core.Containers
	}
	if len(merged.VideoCodecs) == 0 && len(core.VideoCodecs) > 0 {
		merged.VideoCodecs = core.VideoCodecs
	}
	if len(merged.AudioCodecs) == 0 && len(core.AudioCodecs) > 0 {
		merged.AudioCodecs = core.AudioCodecs
	}
	if merged.MaxWidth == 0 && core.MaxWidth != 0 {
		merged.MaxWidth = core.MaxWidth
	}
	if merged.MaxHeight == 0 && core.MaxHeight != 0 {
		merged.MaxHeight = core.MaxHeight
	}
	if merged.MaxBitrateBPS == 0 && core.MaxBitrateBPS != 0 {
		merged.MaxBitrateBPS = core.MaxBitrateBPS
	}
	if merged.MaxAudioChannels == 0 && core.MaxAudioChannels != 0 {
		merged.MaxAudioChannels = core.MaxAudioChannels
	}
	merged.SupportsHDR = merged.SupportsHDR || core.SupportsHDR
	merged.SupportsDV = merged.SupportsDV || core.SupportsDV
	merged.Supports10Bit = merged.Supports10Bit || core.Supports10Bit
	merged.ClientASS = merged.ClientASS || core.ClientASS
	merged.ClientPGS = merged.ClientPGS || core.ClientPGS
	merged.ClientVobSub = merged.ClientVobSub || core.ClientVobSub
	merged.ClientVTT = merged.ClientVTT || core.ClientVTT
	if len(merged.ClientWasmAudioCodecs) == 0 && len(core.ClientWasmAudioCodecs) > 0 {
		merged.ClientWasmAudioCodecs = core.ClientWasmAudioCodecs
	}
	merged.SupportsDirectRanges = merged.SupportsDirectRanges || core.SupportsDirectRanges
	merged.PreferParallelBuffering = merged.PreferParallelBuffering || core.PreferParallelBuffering
	merged.PreferCMAFHLS = merged.PreferCMAFHLS || core.PreferCMAFHLS
	merged.RequireAudioSelection = merged.RequireAudioSelection || core.RequireAudioSelection
	*c = merged
	return nil
}

// RenditionInfo advertises one canonical transcode ladder rung.
type RenditionInfo struct {
	Name       string `json:"name"`
	Width      int    `json:"width"`
	Height     int    `json:"height"`
	BitrateBPS int64  `json:"bitrate_bps"`
}

// CapabilityFeatures advertises supported native media plane extensions.
type CapabilityFeatures struct {
	CMAFRemux          bool `json:"cmaf_remux"`
	DemuxedHybrid      bool `json:"demuxed_hybrid"`
	WindowTranscode    bool `json:"window_transcode"`
	SignedTickets      bool `json:"signed_tickets"`
	ExternalSubtitles  bool `json:"external_subtitles"`
	SingleRTTBootstrap bool `json:"single_rtt_bootstrap"`
}

// CapabilitiesResponse is returned by GET /api/v1/playback/capabilities.
type CapabilitiesResponse struct {
	ParallelLimit    int                     `json:"parallel_limit"`
	APIVersion       string                  `json:"api_version"`
	MediaBasePath    string                  `json:"media_base_path"`
	TicketQueryParam string                  `json:"ticket_query_param"`
	TicketMaxTTLMS   int64                   `json:"ticket_max_ttl_ms"`
	GridDurationMS   int64                   `json:"grid_duration_ms"`
	SupportedTiers   []playback.DeliveryTier `json:"supported_tiers"`
	RenditionLadder  []RenditionInfo         `json:"rendition_ladder"`
	Features         CapabilityFeatures      `json:"features"`
}

// CreatePlaybackSessionRequest is the 1-RTT playback bootstrap request.
type CreatePlaybackSessionRequest struct {
	TrackSourceAssetID int64            `json:"track_source_asset_id,omitempty"`
	RequireSubtitle    bool             `json:"require_subtitle,omitempty"`
	Selection          string           `json:"selection,omitempty"`
	PlaybackID         string           `json:"playback_id,omitempty"`
	CreateOpID         string           `json:"create_op_id,omitempty"`
	IntentRevision     int64            `json:"intent_revision,omitempty"`
	ItemID             int64            `json:"item_id"`
	VersionID          int64            `json:"version_id,omitempty"`
	AssetID            int64            `json:"asset_id,omitempty"`
	PreferredAudioIdx  *int             `json:"preferred_audio_idx,omitempty"`
	PreferredSubIdx    *int             `json:"preferred_sub_idx,omitempty"`
	StartPositionMS    *int64           `json:"start_position_ms,omitempty"`
	ForceTranscode     bool             `json:"force_transcode,omitempty"`
	Client             ClientCapability `json:"client"`
}

// AudioTrackDTO describes a selectable audio stream in a playback session.
type AudioTrackDTO struct {
	Index         int    `json:"index"`
	Codec         string `json:"codec"`
	Channels      int    `json:"channels,omitempty"`
	ChannelLayout string `json:"channel_layout,omitempty"`
	SampleRate    int    `json:"sample_rate,omitempty"`
	Language      string `json:"language,omitempty"`
	Title         string `json:"title,omitempty"`
	IsDefault     bool   `json:"is_default"`
}

// SubtitleTrackDTO describes a selectable subtitle stream and its optional signed URL.
type SubtitleTrackDTO struct {
	Index       int      `json:"index"`
	Codec       string   `json:"codec"`
	Language    string   `json:"language,omitempty"`
	Title       string   `json:"title,omitempty"`
	IsDefault   bool     `json:"is_default"`
	IsForced    bool     `json:"is_forced"`
	IsExternal  bool     `json:"is_external"`
	BlobKey     string   `json:"blob_key,omitempty"`
	URL         string   `json:"url,omitempty"`
	ManifestURL string   `json:"manifest_url,omitempty"`
	FontURLs    []string `json:"font_urls,omitempty"`
}

// MarkerDTO describes a timed chapter, intro, recap, or credits segment in milliseconds.
type MarkerDTO struct {
	Kind    string `json:"kind"`
	StartMS int64  `json:"start_ms"`
	EndMS   int64  `json:"end_ms"`
	Title   string `json:"title,omitempty"`
	Source  string `json:"source,omitempty"`
}

// NativeStreamTrackDTO describes one standard Chunked CMAF track endpoint for
// the native MSE / ManagedMediaSource player (zero .m3u8 polling, shared
// immutable /init.mp4 and /seg/{index}.m4s URLs with HLS/CDN).
type NativeStreamTrackDTO struct {
	Codec              string `json:"codec"`
	InitURL            string `json:"init_url"`
	SegmentURLTemplate string `json:"segment_url_template"`
	SeekURLTemplate    string `json:"seek_url_template,omitempty"`
	TimestampOffsetMS  int64  `json:"timestamp_offset_ms,omitempty"`
	WasmRaw            bool   `json:"wasm_raw,omitempty"`
	Channels           int    `json:"channels,omitempty"`
}

// NativeStreamVideoVariantDTO describes one selectable video quality rung for
// zero-renegotiation native MSE ABR / manual quality hot-switching.
type NativeStreamVideoVariantDTO struct {
	ID                 string `json:"id"`
	Label              string `json:"label"`
	Width              int    `json:"width"`
	Height             int    `json:"height"`
	BitrateBPS         int64  `json:"bitrate_bps"`
	Codec              string `json:"codec"`
	InitURL            string `json:"init_url"`
	SegmentURLTemplate string `json:"segment_url_template"`
	SeekURLTemplate    string `json:"seek_url_template,omitempty"`
	TimestampOffsetMS  int64  `json:"timestamp_offset_ms,omitempty"`
}

// NativeStreamAudioTrackDTO describes one selectable audio track endpoint for
// zero-renegotiation native MSE audio hot-switching.
type NativeStreamAudioTrackDTO struct {
	Index              int    `json:"index"`
	Codec              string `json:"codec"`
	Channels           int    `json:"channels,omitempty"`
	Language           string `json:"language,omitempty"`
	Title              string `json:"title,omitempty"`
	IsDefault          bool   `json:"is_default"`
	InitURL            string `json:"init_url"`
	SegmentURLTemplate string `json:"segment_url_template"`
	SeekURLTemplate    string `json:"seek_url_template,omitempty"`
	TimestampOffsetMS  int64  `json:"timestamp_offset_ms,omitempty"`
	WasmRaw            bool   `json:"wasm_raw,omitempty"`
}

// NativeStreamManifestDTO carries standard Chunked CMAF track URLs, ABR video
// variants, and hot-switchable audio tracks for Goby's native MSE player.
type NativeStreamManifestDTO struct {
	PrerollMS      int64                         `json:"preroll_ms,omitempty"`
	DurationMS     int64                         `json:"duration_ms"`
	GridDurationMS int64                         `json:"grid_duration_ms"`
	Video          *NativeStreamTrackDTO         `json:"video,omitempty"`
	Audio          *NativeStreamTrackDTO         `json:"audio,omitempty"`
	VideoVariants  []NativeStreamVideoVariantDTO `json:"video_variants,omitempty"`
	AudioTracks    []NativeStreamAudioTrackDTO   `json:"audio_tracks,omitempty"`
}

// PlaybackSessionResponse is returned by POST /api/v1/playback/sessions.
type PlaybackSessionResponse struct {
	PartVersionID    int64                     `json:"part_version_id,omitempty"`
	PartOffsetMS     int64                     `json:"part_offset_ms,omitempty"`
	PartDurationMS   int64                     `json:"part_duration_ms,omitempty"`
	ParallelLimit    int                       `json:"parallel_limit"`
	PlaybackID       string                    `json:"playback_id"`
	IntentRevision   int64                     `json:"intent_revision"`
	PlanRevision     int64                     `json:"plan_revision"`
	SourceStartMS    int64                     `json:"source_start_ms,omitempty"`
	SessionID        int64                     `json:"session_id"`
	ItemID           int64                     `json:"item_id"`
	AssetID          int64                     `json:"asset_id"`
	MediaRevision    int32                     `json:"media_revision"`
	Tier             playback.DeliveryTier     `json:"tier"`
	ProfileHash      string                    `json:"profile_hash"`
	StreamURL        string                    `json:"stream_url"`
	NativeStream     *NativeStreamManifestDTO  `json:"native_stream,omitempty"`
	Ticket           string                    `json:"ticket"`
	ExpiresAtUnixMS  int64                     `json:"expires_at_unix_ms"`
	DurationMS       int64                     `json:"duration_ms"`
	PositionMS       int64                     `json:"position_ms"`
	GridDurationMS   int64                     `json:"grid_duration_ms"`
	SelectedAudioIdx int                       `json:"selected_audio_idx"`
	SelectedSubIdx   int                       `json:"selected_sub_idx"`
	SubtitleDelivery playback.SubtitleDelivery `json:"subtitle_delivery"`
	TranscodeReason  string                    `json:"transcode_reason,omitempty"`
	AudioTracks      []AudioTrackDTO           `json:"audio_tracks"`
	SubtitleTracks   []SubtitleTrackDTO        `json:"subtitle_tracks"`
	FontURLs         []string                  `json:"font_urls,omitempty"`
	Markers          []MarkerDTO               `json:"markers"`
}

// PlaybackProgressRequest updates live playback progress via write-through heartbeat.
type PlaybackProgressRequest struct {
	PlaybackID     string `json:"playback_id"`
	EventSeq       int64  `json:"event_seq"`
	IntentRevision int64  `json:"intent_revision"`
	PlanRevision   int64  `json:"plan_revision"`
	Presented      *bool  `json:"presented"`
	ItemID         int64  `json:"item_id"`
	AssetID        int64  `json:"asset_id,omitempty"`
	Tier           string `json:"tier,omitempty"`
	PositionMS     int64  `json:"position_ms"`
	Paused         bool   `json:"paused,omitempty"`
}

// PlaybackStopRequest synchronously commits stop/completion playstate.
type PlaybackStopRequest struct {
	PlaybackProgressRequest
	TerminalOpID string `json:"terminal_op_id"`
	Reason       string `json:"reason"`
	DurationMS   int64  `json:"duration_ms,omitempty"` // Client observation only. Never the completion denominator.
}

func (req PlaybackProgressRequest) instanceID() (int64, error) {
	if req.EventSeq <= 0 || req.IntentRevision <= 0 || req.PlanRevision <= 0 || req.Presented == nil {
		return 0, playstate.ErrInvalidPlaybackID
	}
	return playstate.ParsePlaybackID(req.PlaybackID)
}

func writePlaybackInstanceError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, playstate.ErrConcurrencyLimit):
		w.Header().Set("Retry-After", "5")
		writeError(w, http.StatusTooManyRequests, "concurrency_limit", "maximum concurrent playback sessions reached")
	case errors.Is(err, playstate.ErrPlaybackNotFound), errors.Is(err, playstate.ErrPlaybackMismatch):
		writeError(w, http.StatusNotFound, "unknown_playback", "playback instance not found")
	case errors.Is(err, playstate.ErrPlaybackTerminal), errors.Is(err, playstate.ErrStaleIntentRevision), errors.Is(err, playstate.ErrStaleStop), errors.Is(err, playstate.ErrTerminalOpConflict):
		writeError(w, http.StatusConflict, "stale_playback", "playback is terminal or has been superseded")
	case errors.Is(err, playstate.ErrInvalidPlaybackID), errors.Is(err, playstate.ErrInvalidStopReason):
		writeError(w, http.StatusBadRequest, "invalid_playback", "invalid playback event")
	default:
		writeError(w, http.StatusServiceUnavailable, "playback_unavailable", "could not commit playback event")
	}
}

// WatchedRequest toggles watched status for an item.
type WatchedRequest struct {
	Watched *bool `json:"watched,omitempty"`
}

// FavoriteRequest toggles favorite status for an item.
type FavoriteRequest struct {
	Favorite *bool `json:"favorite,omitempty"`
}

// PlaystateResponse returns normalized user playstate with millisecond timestamps.
type PlaystateResponse struct {
	ItemID         int64 `json:"item_id"`
	Watched        bool  `json:"watched"`
	PositionMS     int64 `json:"position_ms"`
	PlayCount      int32 `json:"play_count"`
	Favorite       bool  `json:"favorite"`
	LastPlayedUnix int64 `json:"last_played_unix"`
}

func (h *Handler) effectiveGridDurationMS() int64 {
	if h.gridDurationMS > 0 {
		return h.gridDurationMS
	}
	return hls.DefaultGridDurationMS
}

func (h *Handler) handlePlaybackCapabilities(w http.ResponseWriter, _ *http.Request, _ identity.Principal) {
	ladder := make([]RenditionInfo, len(playback.StandardLadder))
	for i, r := range playback.StandardLadder {
		ladder[i] = RenditionInfo{
			Name:       r.Name,
			Width:      r.Width,
			Height:     r.Height,
			BitrateBPS: r.BitrateBPS,
		}
	}
	writeJSON(w, http.StatusOK, CapabilitiesResponse{
		ParallelLimit:    h.mediaPlane.ParallelLimit(),
		APIVersion:       "v1",
		MediaBasePath:    "/media/v1",
		TicketQueryParam: ticket.QueryParam,
		TicketMaxTTLMS:   ticket.MaxTTL.Milliseconds(),
		GridDurationMS:   h.effectiveGridDurationMS(),
		SupportedTiers: []playback.DeliveryTier{
			playback.TierDirectPlay,
			playback.TierCMAFRemux,
			playback.TierDemuxedHybrid,
			playback.TierWindowTranscode,
		},
		RenditionLadder: ladder,
		Features: CapabilityFeatures{
			CMAFRemux:          true,
			DemuxedHybrid:      true,
			WindowTranscode:    true,
			SignedTickets:      true,
			ExternalSubtitles:  true,
			SingleRTTBootstrap: true,
		},
	})
}

func (h *Handler) handleCreatePlaybackSession(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.catalog == nil || h.mediaPlane == nil || h.playbackFacade == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "playback services unavailable")
		return
	}
	var req CreatePlaybackSessionRequest
	if err := decodeJSONBody(w, r, &req, false); err != nil || req.ItemID <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "valid item_id and playback payload are required")
		return
	}

	now := h.now().UTC()
	access := userAccessFromPrincipal(principal)
	if req.TrackSourceAssetID < 0 || (req.TrackSourceAssetID > 0 && (req.PlaybackID == "" || req.VersionID == 0 || req.AssetID != 0)) || req.IntentRevision < 0 || req.VersionID < 0 || req.AssetID < 0 || len(req.CreateOpID) > 128 || (req.PlaybackID != "" && (req.IntentRevision <= 0 || req.CreateOpID != "")) {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid playback identity or revision")
		return
	}
	selection := playback.SelectionAuto
	switch {
	case req.Selection == "" && (req.VersionID > 0 || req.AssetID > 0), req.Selection == "asset" && req.AssetID > 0, req.Selection == "version" && req.VersionID > 0 && req.AssetID == 0:
		selection = playback.SelectionPinned
	case (req.Selection == "" || req.Selection == "auto") && req.VersionID == 0 && req.AssetID == 0:
	default:
		writeError(w, http.StatusBadRequest, "invalid_selection", "selection does not match version_id or asset_id")
		return
	}
	var id int64
	var err error
	if req.PlaybackID != "" {
		id, err = playstate.ParsePlaybackID(req.PlaybackID)
	} else {
		id, err = playstate.NewPlaybackID()
	}
	if err != nil {
		writePlaybackInstanceError(w, err)
		return
	}
	if h.playstate == nil && (principal.User.MaxActiveSessions > 0 || req.PlaybackID != "") {
		writePlaybackInstanceError(w, playstate.ErrAdmissionUnavailable)
		return
	}
	parallelLimit := h.mediaPlane.ParallelLimit()
	if parallelLimit == 1 {
		req.Client.PreferParallelBuffering = false
	}
	planned, err := h.playbackFacade.PlanSingle(r.Context(), playback.SingleSessionRequest{
		TrackSourceAssetID: req.TrackSourceAssetID,
		StartPositionMS:    req.StartPositionMS,
		IntentRevision:     max(1, req.IntentRevision),
		PlaybackID:         id, SelectionMode: selection, SkipConcurrencyCheck: h.playstate != nil,
		Protocol:          "native",
		Principal:         principal,
		Access:            access,
		ItemID:            req.ItemID,
		VersionID:         req.VersionID,
		AssetID:           req.AssetID,
		Client:            req.Client.ToCore(),
		PreferredAudioIdx: req.PreferredAudioIdx,
		PreferredSubIdx:   req.PreferredSubIdx,
		RequireSubtitle:   req.RequireSubtitle,
		ForceTranscode:    req.ForceTranscode,
		AllowedPrefixFn: func(_, assetID int64, _ playback.MediaPlan) string {
			return fmt.Sprintf("/media/v1/assets/%d/", assetID)
		},
	})
	if err != nil {
		switch {
		case errors.Is(err, playback.ErrServiceUnavailable):
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "playback services unavailable")
		case errors.Is(err, playback.ErrConcurrencyLimit):
			w.Header().Set("Retry-After", "5")
			writeError(w, http.StatusTooManyRequests, "concurrency_limit", "maximum concurrent playback sessions reached")
		case errors.Is(err, playback.ErrNotPlayable):
			writeError(w, http.StatusUnprocessableEntity, "not_playable", "catalog item is not directly playable")
		case errors.Is(err, playback.ErrIncompletePresentation):
			writeError(w, http.StatusUnprocessableEntity, "incomplete_presentation", err.Error())
		case errors.Is(err, playback.ErrAssetNotFound):
			writeError(w, http.StatusNotFound, "asset_not_found", "no playable media asset found for item")
		case errors.Is(err, playback.ErrTranscodeDisallowed):
			writeError(w, http.StatusForbidden, "transcode_disallowed", err.Error())
		case errors.Is(err, playback.ErrUnplayableProfile):
			writeError(w, http.StatusUnprocessableEntity, "unplayable_profile", err.Error())
		case errors.Is(err, playback.ErrTicketSignFailed):
			writeError(w, http.StatusInternalServerError, "ticket_sign_failed", "failed to sign media ticket")
		default:
			writeCatalogError(w, err)
		}
		return
	}

	detail := planned.Detail
	asset := planned.Asset
	plan := planned.Plan
	tok := planned.Ticket
	segStartMS := planned.SegStartMS
	segEndMS := planned.SegEndMS
	hasSubWindow := planned.HasSubWindow

	positionMS := detail.UserState.PositionMS
	if req.StartPositionMS != nil && *req.StartPositionMS >= 0 {
		positionMS = *req.StartPositionMS
	}

	durationMS := asset.DurationMS
	if hasSubWindow && segEndMS > segStartMS {
		durationMS = segEndMS - segStartMS
	}
	if durationMS <= 0 {
		durationMS = detail.DurationMS
	}

	partDuration := durationMS
	var part playback.PresentationPart
	if planned.Part != nil {
		part = *planned.Part
		durationMS, partDuration = part.TotalMS, part.DurationMS
	}
	if durationMS > 0 {
		positionMS = min(positionMS, durationMS)
	}
	var anchor int64
	remuxWindow := hasSubWindow && (plan.Tier == playback.TierCMAFRemux || plan.Tier == playback.TierDemuxedHybrid)
	if remuxWindow {
		anchor, err = h.mediaPlane.RemuxAnchorMS(r.Context(), asset.ID, asset.MediaRevision, segStartMS)
		if err != nil {
			writeError(w, http.StatusUnprocessableEntity, "timeline_unavailable", "cannot resolve playback window")
			return
		}
	}
	admission := playstate.AdmitPlaybackResult{PlaybackID: id, IntentRevision: max(1, req.IntentRevision), PlanRevision: 1}
	if h.playstate != nil {
		admission, err = h.playstate.AdmitPlayback(r.Context(), playstate.AdmitPlaybackRequest{
			PlaybackID: id, Renegotiate: req.PlaybackID != "", CreateOpID: req.CreateOpID, AuthSessionID: principal.SessionID, UserID: principal.User.ID, ItemID: detail.ID,
			AssetID: asset.ID, LogicalDurationMS: durationMS, Tier: string(plan.Tier), PositionMS: positionMS, IntentRevision: max(1, req.IntentRevision),
			MaxActiveSessions: principal.User.MaxActiveSessions, StrictAdmission: principal.User.MaxActiveSessions > 0, Now: now,
		})
		if err != nil {
			writePlaybackInstanceError(w, err)
			return
		}
		if admission.PlaybackID != id {
			if admission.AssetID != asset.ID || admission.AuthSessionID != principal.SessionID {
				writePlaybackInstanceError(w, playstate.ErrPlaybackMismatch)
				return
			}
			claims := planned.Claims
			claims.PlaybackID = admission.PlaybackID
			tok, _, err = h.mediaPlane.MintAssetTicket(claims, h.ticketTTL)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "ticket_sign_failed", "failed to renew media ticket")
				return
			}
		}
	}
	streamURL := buildStreamURL(asset.ID, plan, tok)

	audioTracks := make([]AudioTrackDTO, 0)
	subTracks := make([]SubtitleTrackDTO, 0)
	blobClaims := blobClaimsForPrincipal(principal)

	fontAssetMeta := mediaplane.AssetMeta{
		AssetID:       asset.ID,
		RelPath:       asset.RelPath,
		Container:     asset.Container,
		DurationMS:    asset.DurationMS,
		MediaRevision: asset.MediaRevision,
		Attachments:   make([]mediaplane.AttachmentMeta, 0, len(asset.Attachments)),
	}
	for _, att := range asset.Attachments {
		fontAssetMeta.Attachments = append(fontAssetMeta.Attachments, mediaplane.AttachmentMeta{
			Filename: att.Filename,
			MimeType: att.MimeType,
			BlobKey:  att.BlobKey,
		})
	}

	for _, st := range asset.Streams {
		switch strings.ToLower(strings.TrimSpace(st.Kind)) {
		case "audio":
			audioTracks = append(audioTracks, AudioTrackDTO{
				Index:         int(st.StreamIndex),
				Codec:         st.Codec,
				Channels:      int(st.Channels),
				ChannelLayout: st.ChannelLayout,
				SampleRate:    int(st.SampleRate),
				Language:      st.Language,
				Title:         st.Title,
				IsDefault:     st.IsDefault,
			})
		case "subtitle":
			subDTO := SubtitleTrackDTO{
				Index:      int(st.StreamIndex),
				Codec:      st.Codec,
				Language:   st.Language,
				Title:      st.Title,
				IsDefault:  st.IsDefault,
				IsForced:   st.IsForced,
				IsExternal: st.IsExternal,
				BlobKey:    st.BlobKey,
			}
			if st.BlobKey != "" {
				if signedURL, bErr := h.mediaPlane.SignedSubtitleBlobURL(r.Context(), st.BlobKey, st.IsExternal, blobClaims, h.ticketTTL); bErr == nil {
					subDTO.URL = signedURL
				}
			}
			if h.mediaPlane != nil {
				subMeta := mediaplane.SubtitleMeta{
					Index:      int(st.StreamIndex),
					Codec:      st.Codec,
					Language:   st.Language,
					Title:      st.Title,
					IsExternal: st.IsExternal,
					BlobKey:    st.BlobKey,
				}
				subDTO.FontURLs = h.mediaPlane.PlanSubtitleFontURLs(r.Context(), fontAssetMeta, subMeta, tok)
				if mURL := h.mediaPlane.PlanPGSManifestURL(fontAssetMeta, subMeta, tok); mURL != "" {
					subDTO.ManifestURL = mURL
				}
			}
			subTracks = append(subTracks, subDTO)
		}
	}

	var fontURLs []string
	seenFontBlobs := make(map[string]struct{}, len(asset.Attachments))
	for _, att := range asset.Attachments {
		if att.BlobKey == "" || !isFontAttachment(att.Filename, att.MimeType) {
			continue
		}
		if _, dup := seenFontBlobs[att.BlobKey]; dup {
			continue
		}
		seenFontBlobs[att.BlobKey] = struct{}{}
		if signedURL, bErr := h.mediaPlane.SignedDerivedBlobURL(att.BlobKey, blobClaims, h.ticketTTL); bErr == nil {
			fontURLs = append(fontURLs, signedURL)
		}
	}

	markers := make([]MarkerDTO, 0, len(detail.Markers))
	for _, m := range detail.Markers {
		if m.AssetID != 0 && m.AssetID != asset.ID {
			continue
		}
		if hasSubWindow && (planned.Part == nil || m.AssetID != 0) {
			if m.StartMS >= segEndMS || (m.EndMS > 0 && m.EndMS <= segStartMS) || (m.EndMS == 0 && m.StartMS < segStartMS) {
				continue
			}
			m.StartMS = max(0, m.StartMS-segStartMS)
			m.EndMS = max(0, min(m.EndMS, segEndMS)-segStartMS)
		}
		if planned.Part != nil && m.AssetID != 0 {
			m.StartMS += part.OffsetMS
			if m.EndMS > 0 {
				m.EndMS += part.OffsetMS
			}
		}
		markers = append(markers, MarkerDTO{
			Kind:    m.Kind,
			StartMS: m.StartMS,
			EndMS:   m.EndMS,
			Title:   m.Title,
			Source:  m.Source,
		})
	}

	nativeStream := buildNativeStreamManifest(asset, plan, req.Client.ToCore(), tok, partDuration)
	if nativeStream != nil && hasSubWindow {
		if !remuxWindow {
			anchor = segStartMS
		}
		nativeStream.setWindowAnchor(segStartMS, anchor)
	}
	writeJSON(w, http.StatusOK, PlaybackSessionResponse{
		PartVersionID: part.VersionID, PartOffsetMS: part.OffsetMS, PartDurationMS: part.DurationMS,
		ParallelLimit: parallelLimit,
		PlaybackID:    playstate.FormatPlaybackID(admission.PlaybackID), IntentRevision: admission.IntentRevision, PlanRevision: admission.PlanRevision,
		SourceStartMS:    segStartMS,
		SessionID:        principal.SessionID,
		ItemID:           detail.ID,
		AssetID:          asset.ID,
		MediaRevision:    asset.MediaRevision,
		Tier:             plan.Tier,
		ProfileHash:      plan.ProfileHash,
		StreamURL:        streamURL,
		NativeStream:     nativeStream,
		Ticket:           tok,
		ExpiresAtUnixMS:  now.Add(h.ticketTTL).UnixMilli(),
		DurationMS:       durationMS,
		PositionMS:       positionMS,
		GridDurationMS:   plan.GridDurationMS,
		SelectedAudioIdx: plan.SelectedAudioIdx,
		SelectedSubIdx:   plan.SelectedSubIdx,
		SubtitleDelivery: plan.SubtitleDelivery,
		TranscodeReason:  plan.TranscodeReason,
		AudioTracks:      audioTracks,
		SubtitleTracks:   subTracks,
		FontURLs:         fontURLs,
		Markers:          markers,
	})
}

func (h *Handler) handlePlaybackProgress(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.playstate == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "playstate service unavailable")
		return
	}
	var req PlaybackProgressRequest
	if err := decodeJSONBody(w, r, &req, false); err != nil || req.ItemID <= 0 || req.PositionMS < 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "valid item_id and non-negative position_ms are required")
		return
	}
	if h.catalog != nil {
		access := userAccessFromPrincipal(principal)
		if err := h.catalog.CheckItemAccess(r.Context(), access, req.ItemID); err != nil {
			writeCatalogError(w, err)
			return
		}
	}

	id, err := req.instanceID()
	if err != nil {
		writePlaybackInstanceError(w, err)
		return
	}
	state := playstate.PlaybackStatePlanned
	if *req.Presented {
		state = playstate.NormalizePlaybackState("", req.Paused)
	}
	result := h.playstate.ReportPlaybackProgress(r.Context(), playstate.PlaybackProgressReport{
		PlaybackID: id, AuthSessionID: principal.SessionID, UserID: principal.User.ID, ItemID: req.ItemID, AssetID: req.AssetID, Tier: req.Tier,
		PositionMS: req.PositionMS, Paused: req.Paused, State: state, EventSeq: req.EventSeq, IntentRevision: req.IntentRevision, PlanRevision: req.PlanRevision, Presented: *req.Presented, Now: h.now().UTC(),
	})
	if !result.Accepted && result.RejectReason != playstate.RejectDuplicateSeq {
		if result.RejectReason == playstate.RejectPrincipalMismatch || result.RejectReason == playstate.RejectUnknownPlayback {
			writePlaybackInstanceError(w, playstate.ErrPlaybackMismatch)
			return
		}
		writeError(w, http.StatusConflict, "stale_playback", string(result.RejectReason))
		return
	}
	if result.Accepted && *req.Presented {
		h.diagnostics.Observe(id, req.IntentRevision, req.AssetID, "", "", true)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handlePlaybackStop(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.catalog == nil || h.playstate == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "playstate service unavailable")
		return
	}
	var req PlaybackStopRequest
	if err := decodeJSONBody(w, r, &req, false); err != nil || req.ItemID <= 0 || req.PositionMS < 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "valid item_id and non-negative position_ms are required")
		return
	}

	id, err := req.instanceID()
	if err != nil {
		writePlaybackInstanceError(w, err)
		return
	}
	reason, err := playstate.NormalizeStopReason(req.Reason)
	if err != nil || strings.TrimSpace(req.Reason) == "" || reason == playstate.StopReasonExpired || strings.TrimSpace(req.TerminalOpID) == "" || len(req.TerminalOpID) > 128 {
		writePlaybackInstanceError(w, playstate.ErrInvalidStopReason)
		return
	}
	if err = h.catalog.CheckItemAccess(r.Context(), userAccessFromPrincipal(principal), req.ItemID); err != nil {
		writeCatalogError(w, err)
		return
	}
	result, err := h.playstate.StopPlayback(r.Context(), playstate.StopPlaybackRequest{
		PlaybackID: id, TerminalOpID: req.TerminalOpID, AuthSessionID: principal.SessionID, UserID: principal.User.ID, ItemID: req.ItemID, AssetID: req.AssetID, DeliveryTier: req.Tier,
		PositionMS: req.PositionMS, Reason: reason, EventSeq: req.EventSeq, IntentRevision: req.IntentRevision, PlanRevision: req.PlanRevision, Presented: req.Presented, Now: h.now().UTC(),
	})
	if err != nil {
		writePlaybackInstanceError(w, err)
		return
	}
	if !result.Deduplicated {
		if h.releaseSessionIntent != nil {
			h.releaseSessionIntent(id, result.Receipt.IntentRevision)
		} else if h.releaseSession != nil {
			h.releaseSession(id)
		}
	}
	writeJSON(w, http.StatusOK, playstateResponseFromCore(result.State))
}

func (h *Handler) handleSetWatched(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.playstate == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "playstate service unavailable")
		return
	}
	itemID, ok := parsePositiveID(r.PathValue("itemId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid itemId")
		return
	}
	var req WatchedRequest
	if err := decodeJSONBody(w, r, &req, true); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid watched payload")
		return
	}
	if h.catalog != nil {
		access := userAccessFromPrincipal(principal)
		if _, err := h.catalog.GetItemSummary(r.Context(), access, itemID); err != nil {
			writeCatalogError(w, err)
			return
		}
	}

	watched := true
	if req.Watched != nil {
		watched = *req.Watched
	}
	st, err := h.playstate.SetWatched(r.Context(), principal.User.ID, itemID, watched, h.now().UTC())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to update watched state")
		return
	}
	writeJSON(w, http.StatusOK, playstateResponseFromCore(st))
}

func (h *Handler) handleSetFavorite(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.playstate == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "playstate service unavailable")
		return
	}
	itemID, ok := parsePositiveID(r.PathValue("itemId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid itemId")
		return
	}
	var req FavoriteRequest
	if err := decodeJSONBody(w, r, &req, true); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid favorite payload")
		return
	}
	if h.catalog != nil {
		access := userAccessFromPrincipal(principal)
		if _, err := h.catalog.GetItemSummary(r.Context(), access, itemID); err != nil {
			writeCatalogError(w, err)
			return
		}
	}

	favorite := true
	if req.Favorite != nil {
		favorite = *req.Favorite
	}
	st, err := h.playstate.SetFavorite(r.Context(), principal.User.ID, itemID, favorite)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to update favorite state")
		return
	}
	writeJSON(w, http.StatusOK, playstateResponseFromCore(st))
}

func playstateResponseFromCore(st playstate.ItemState) PlaystateResponse {
	return PlaystateResponse{
		ItemID:         st.ItemID,
		Watched:        st.Watched,
		PositionMS:     st.PositionMS,
		PlayCount:      st.PlayCount,
		Favorite:       st.Favorite,
		LastPlayedUnix: st.LastPlayedUnix,
	}
}

func isFontAttachment(filename, mimeType string) bool {
	mime := strings.ToLower(strings.TrimSpace(mimeType))
	if strings.HasPrefix(mime, "font/") {
		return true
	}
	switch mime {
	case "application/x-truetype-font",
		"application/x-font-ttf",
		"application/x-font-truetype",
		"application/x-font-opentype",
		"application/vnd.ms-opentype",
		"application/font-sfnt",
		"application/font-woff",
		"application/font-woff2":
		return true
	}
	switch strings.ToLower(path.Ext(strings.TrimSpace(filename))) {
	case ".ttf", ".otf", ".ttc", ".woff", ".woff2":
		return true
	default:
		return false
	}
}

func buildStreamURL(assetID int64, plan playback.MediaPlan, signedTicket string) string {
	q := ticket.QueryParam + "=" + url.QueryEscape(signedTicket)
	switch plan.Tier {
	case playback.TierDirectPlay:
		return fmt.Sprintf("/media/v1/assets/%d/direct?%s", assetID, q)
	case playback.TierCMAFRemux:
		return fmt.Sprintf("/media/v1/assets/%d/remux/master.m3u8?%s", assetID, q)
	case playback.TierDemuxedHybrid:
		return fmt.Sprintf("/media/v1/assets/%d/hybrid/%s/master.m3u8?%s", assetID, url.PathEscape(plan.ProfileHash), q)
	default:
		extra := ""
		if plan.AudioProfileHash != "" {
			extra = "&audio_profile=" + url.QueryEscape(plan.AudioProfileHash)
		}
		return fmt.Sprintf("/media/v1/assets/%d/transcode/%s/master.m3u8?%s%s", assetID, url.PathEscape(plan.ProfileHash), q, extra)
	}
}

func buildNativeStreamManifest(asset catalog.MediaAsset, plan playback.MediaPlan, client playback.ClientCapability, signedTicket string, durationMS int64) *NativeStreamManifestDTO {
	if plan.Tier == playback.TierDirectPlay {
		return nil
	}
	if plan.Tier != playback.TierCMAFRemux && plan.Tier != playback.TierDemuxedHybrid && plan.Tier != playback.TierWindowTranscode {
		return nil
	}

	qTicket := ticket.QueryParam + "=" + url.QueryEscape(signedTicket)
	desc := playback.BuildAssetDescriptor(asset)
	m := &NativeStreamManifestDTO{
		DurationMS:     durationMS,
		GridDurationMS: plan.GridDurationMS,
	}

	if variants := playback.BuildVideoVariantLadder(desc, plan); len(variants) > 0 {
		m.VideoVariants = make([]NativeStreamVideoVariantDTO, 0, len(variants))
		for _, v := range variants {
			urls := nativeVideoVariantURLs(asset.ID, qTicket, v)
			m.VideoVariants = append(m.VideoVariants, NativeStreamVideoVariantDTO{
				ID:                 v.ID,
				Label:              v.Label,
				Width:              v.Width,
				Height:             v.Height,
				BitrateBPS:         v.BitrateBPS,
				Codec:              v.Codec,
				InitURL:            urls.initURL,
				SegmentURLTemplate: urls.segTemplate,
				SeekURLTemplate:    urls.seekTemplate,
			})
		}
		m.Video = &NativeStreamTrackDTO{
			Codec:              m.VideoVariants[0].Codec,
			InitURL:            m.VideoVariants[0].InitURL,
			SegmentURLTemplate: m.VideoVariants[0].SegmentURLTemplate,
			SeekURLTemplate:    m.VideoVariants[0].SeekURLTemplate,
		}
	}

	if plan.SelectedAudioIdx >= 0 {
		urls := nativePrimaryAudioURLs(asset.ID, qTicket, plan)
		m.Audio = &NativeStreamTrackDTO{
			Codec:              playback.SelectedAudioRFC6381Codec(desc, plan),
			InitURL:            urls.initURL,
			SegmentURLTemplate: urls.segTemplate,
			SeekURLTemplate:    urls.seekTemplate,
			WasmRaw:            plan.ClientWasmAudio,
			Channels:           plan.TargetChannels,
		}
	}

	audioSpecs := playback.FilterCMAFAudioTracks(desc, plan, client)
	m.AudioTracks = make([]NativeStreamAudioTrackDTO, 0, len(audioSpecs))
	for _, spec := range audioSpecs {
		urls := nativeAudioTrackURLs(asset.ID, qTicket, spec)
		m.AudioTracks = append(m.AudioTracks, NativeStreamAudioTrackDTO{
			Index:              spec.Index,
			Codec:              spec.Codec,
			Channels:           spec.Channels,
			Language:           spec.Language,
			Title:              spec.Title,
			IsDefault:          spec.IsDefault,
			InitURL:            urls.initURL,
			SegmentURLTemplate: urls.segTemplate,
			SeekURLTemplate:    urls.seekTemplate,
			WasmRaw:            spec.WasmRaw,
		})
	}
	return m
}

func (m *NativeStreamManifestDTO) setWindowAnchor(start, anchor int64) {
	m.PrerollMS = start - anchor
	if m.Video != nil {
		m.Video.TimestampOffsetMS = -anchor
	}
	if m.Audio != nil {
		m.Audio.TimestampOffsetMS = -anchor
	}
	for i := range m.VideoVariants {
		m.VideoVariants[i].TimestampOffsetMS = -anchor
	}
	for i := range m.AudioTracks {
		m.AudioTracks[i].TimestampOffsetMS = -anchor
	}
}

type cmafTrackURLs struct {
	initURL      string
	segTemplate  string
	seekTemplate string
}

func buildCMAFTrackURLs(basePath, qTicket string, variableGOP bool) cmafTrackURLs {
	u := cmafTrackURLs{
		initURL:     fmt.Sprintf("%s/init.mp4?%s", basePath, qTicket),
		segTemplate: fmt.Sprintf("%s/seg/{index}.m4s?%s", basePath, qTicket),
	}
	if variableGOP {
		u.seekTemplate = fmt.Sprintf("%s/seg/at.m4s?from_ms={ms}&%s", basePath, qTicket)
	}
	return u
}

func nativeVideoVariantURLs(assetID int64, qTicket string, v playback.VideoVariantSpec) cmafTrackURLs {
	switch v.Tier {
	case playback.TierCMAFRemux, playback.TierDemuxedHybrid:
		return buildCMAFTrackURLs(fmt.Sprintf("/media/v1/assets/%d/remux/video", assetID), qTicket, true)
	default:
		return buildCMAFTrackURLs(fmt.Sprintf("/media/v1/assets/%d/transcode/%s", assetID, url.PathEscape(v.ProfileHash)), qTicket, true)
	}
}

func buildRawAudioTrackURLs(basePath, qTicket string) cmafTrackURLs {
	return cmafTrackURLs{
		initURL:      "",
		segTemplate:  fmt.Sprintf("%s/seg/{index}.gbra?%s", basePath, qTicket),
		seekTemplate: fmt.Sprintf("%s/seg/at.gbra?from_ms={ms}&%s", basePath, qTicket),
	}
}

func nativePrimaryAudioURLs(assetID int64, qTicket string, plan playback.MediaPlan) cmafTrackURLs {
	if plan.Tier == playback.TierWindowTranscode && plan.AudioAction == playback.TrackActionCopy {
		return buildCMAFTrackURLs(fmt.Sprintf("/media/v1/assets/%d/remux/audio-%d", assetID, plan.SelectedAudioIdx), qTicket, true)
	}
	if plan.ClientWasmAudio && plan.SelectedAudioIdx >= 0 {
		return buildRawAudioTrackURLs(fmt.Sprintf("/media/v1/assets/%d/remux/raw-audio-%d", assetID, plan.SelectedAudioIdx), qTicket)
	}
	track := fmt.Sprintf("audio-%d", plan.SelectedAudioIdx)
	if plan.SelectedAudioIdx < 0 {
		track = "audio"
	}
	switch plan.Tier {
	case playback.TierCMAFRemux:
		return buildCMAFTrackURLs(fmt.Sprintf("/media/v1/assets/%d/remux/%s", assetID, track), qTicket, true)
	case playback.TierDemuxedHybrid:
		return buildCMAFTrackURLs(fmt.Sprintf("/media/v1/assets/%d/hybrid/%s/audio/%s", assetID, url.PathEscape(plan.ProfileHash), track), qTicket, true)
	default:
		audioProfile := plan.AudioProfileHash
		if audioProfile == "" {
			audioProfile = plan.ProfileHash
		}
		return buildCMAFTrackURLs(fmt.Sprintf("/media/v1/assets/%d/hybrid/%s/audio/%s", assetID, url.PathEscape(audioProfile), track), qTicket, true)
	}
}

func nativeAudioTrackURLs(assetID int64, qTicket string, spec playback.AudioTrackSpec) cmafTrackURLs {
	if spec.WasmRaw && spec.Index >= 0 {
		return buildRawAudioTrackURLs(fmt.Sprintf("/media/v1/assets/%d/remux/raw-audio-%d", assetID, spec.Index), qTicket)
	}
	track := fmt.Sprintf("audio-%d", spec.Index)
	if spec.Index < 0 {
		track = "audio"
	}
	switch spec.Tier {
	case playback.TierCMAFRemux:
		return buildCMAFTrackURLs(fmt.Sprintf("/media/v1/assets/%d/remux/%s", assetID, track), qTicket, true)
	default:
		return buildCMAFTrackURLs(fmt.Sprintf("/media/v1/assets/%d/hybrid/%s/audio/%s", assetID, url.PathEscape(spec.ProfileHash), track), qTicket, true)
	}
}
