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
	Containers       []string `json:"containers,omitempty"`
	VideoCodecs      []string `json:"video_codecs,omitempty"`
	AudioCodecs      []string `json:"audio_codecs,omitempty"`
	MaxWidth         int      `json:"max_width,omitempty"`
	MaxHeight        int      `json:"max_height,omitempty"`
	MaxBitrateBPS    int64    `json:"max_bitrate_bps,omitempty"`
	MaxAudioChannels int      `json:"max_audio_channels,omitempty"`
	SupportsHDR      bool     `json:"supports_hdr,omitempty"`
	SupportsDV       bool     `json:"supports_dv,omitempty"`
	Supports10Bit    bool     `json:"supports_10bit,omitempty"`
	ClientASS        bool     `json:"client_ass,omitempty"`
	ClientPGS        bool     `json:"client_pgs,omitempty"`
	ClientVobSub     bool     `json:"client_vobsub,omitempty"`
	ClientVTT             bool     `json:"client_vtt,omitempty"`
	ClientWasmAudioCodecs []string `json:"client_wasm_audio_codecs,omitempty"`
	PreferCMAFHLS         bool     `json:"prefer_cmaf_hls,omitempty"`
	PreferMPEGTS          bool     `json:"prefer_mpegts,omitempty"`
}

// ToCore converts ClientCapability into playback.ClientCapability.
func (c ClientCapability) ToCore() playback.ClientCapability {
	return playback.ClientCapability{
		Containers:            c.Containers,
		VideoCodecs:           c.VideoCodecs,
		AudioCodecs:           c.AudioCodecs,
		MaxWidth:              c.MaxWidth,
		MaxHeight:             c.MaxHeight,
		MaxBitrateBPS:         c.MaxBitrateBPS,
		MaxAudioChannels:      c.MaxAudioChannels,
		SupportsHDR:           c.SupportsHDR,
		SupportsDV:            c.SupportsDV,
		Supports10Bit:         c.Supports10Bit,
		ClientASS:             c.ClientASS,
		ClientPGS:             c.ClientPGS,
		ClientVobSub:          c.ClientVobSub,
		ClientVTT:             c.ClientVTT,
		ClientWasmAudioCodecs: c.ClientWasmAudioCodecs,
		PreferCMAFHLS:         c.PreferCMAFHLS,
		PreferMPEGTS:          c.PreferMPEGTS,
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
	merged.PreferCMAFHLS = merged.PreferCMAFHLS || core.PreferCMAFHLS
	merged.PreferMPEGTS = merged.PreferMPEGTS || core.PreferMPEGTS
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
	ItemID            int64            `json:"item_id"`
	VersionID         int64            `json:"version_id,omitempty"`
	AssetID           int64            `json:"asset_id,omitempty"`
	PreferredAudioIdx *int             `json:"preferred_audio_idx,omitempty"`
	PreferredSubIdx   *int             `json:"preferred_sub_idx,omitempty"`
	StartPositionMS   *int64           `json:"start_position_ms,omitempty"`
	ForceTranscode    bool             `json:"force_transcode,omitempty"`
	Client            ClientCapability `json:"client"`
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
	WasmRaw            bool   `json:"wasm_raw,omitempty"`
}

// NativeStreamManifestDTO carries standard Chunked CMAF track URLs, ABR video
// variants, and hot-switchable audio tracks for Goby's native MSE player.
type NativeStreamManifestDTO struct {
	DurationMS     int64                         `json:"duration_ms"`
	GridDurationMS int64                         `json:"grid_duration_ms"`
	Video          *NativeStreamTrackDTO         `json:"video,omitempty"`
	Audio          *NativeStreamTrackDTO         `json:"audio,omitempty"`
	VideoVariants  []NativeStreamVideoVariantDTO `json:"video_variants,omitempty"`
	AudioTracks    []NativeStreamAudioTrackDTO   `json:"audio_tracks,omitempty"`
}

// PlaybackSessionResponse is returned by POST /api/v1/playback/sessions.
type PlaybackSessionResponse struct {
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
	ItemID     int64  `json:"item_id"`
	AssetID    int64  `json:"asset_id,omitempty"`
	Tier       string `json:"tier,omitempty"`
	PositionMS int64  `json:"position_ms"`
	Paused     bool   `json:"paused,omitempty"`
}

// PlaybackStopRequest synchronously commits stop/completion playstate.
type PlaybackStopRequest struct {
	ItemID     int64 `json:"item_id"`
	PositionMS int64 `json:"position_ms"`
	DurationMS int64 `json:"duration_ms,omitempty"`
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
	planned, err := h.playbackFacade.PlanSingle(r.Context(), playback.SingleSessionRequest{
		Protocol:          "native",
		Principal:         principal,
		Access:            access,
		ItemID:            req.ItemID,
		VersionID:         req.VersionID,
		AssetID:           req.AssetID,
		Client:            req.Client.ToCore(),
		PreferredAudioIdx: req.PreferredAudioIdx,
		PreferredSubIdx:   req.PreferredSubIdx,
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
				if signedURL, bErr := h.mediaPlane.SignedBlobURL(st.BlobKey, blobClaims, h.ticketTTL); bErr == nil {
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
		if signedURL, bErr := h.mediaPlane.SignedBlobURL(att.BlobKey, blobClaims, h.ticketTTL); bErr == nil {
			fontURLs = append(fontURLs, signedURL)
		}
	}

	markers := make([]MarkerDTO, 0, len(detail.Markers))
	for _, m := range detail.Markers {
		if m.AssetID != 0 && m.AssetID != asset.ID {
			continue
		}
		markers = append(markers, MarkerDTO{
			Kind:    m.Kind,
			StartMS: m.StartMS,
			EndMS:   m.EndMS,
			Title:   m.Title,
			Source:  m.Source,
		})
	}

	positionMS := detail.UserState.PositionMS
	if req.StartPositionMS != nil && *req.StartPositionMS >= 0 {
		positionMS = *req.StartPositionMS
	}

	if h.playstate != nil {
		h.playstate.ReportHeartbeat(r.Context(), playstate.ActiveStream{
			SessionID:  principal.SessionID,
			UserID:     principal.User.ID,
			ItemID:     detail.ID,
			AssetID:    asset.ID,
			Tier:       string(plan.Tier),
			PositionMS: positionMS,
		}, now)
	}

	durationMS := asset.DurationMS
	if hasSubWindow && segEndMS > segStartMS {
		durationMS = segEndMS - segStartMS
	}
	if durationMS <= 0 {
		durationMS = detail.DurationMS
	}

	nativeStream := buildNativeStreamManifest(asset, plan, req.Client.ToCore(), tok, durationMS)

	writeJSON(w, http.StatusOK, PlaybackSessionResponse{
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
		if _, err := h.catalog.GetItemStaticSummary(r.Context(), access, req.ItemID); err != nil {
			writeCatalogError(w, err)
			return
		}
	}

	h.playstate.ReportHeartbeat(r.Context(), playstate.ActiveStream{
		SessionID:  principal.SessionID,
		UserID:     principal.User.ID,
		ItemID:     req.ItemID,
		AssetID:    req.AssetID,
		Tier:       req.Tier,
		PositionMS: req.PositionMS,
		Paused:     req.Paused,
	}, h.now().UTC())

	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handlePlaybackStop(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.playbackFacade == nil || h.playstate == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "playstate service unavailable")
		return
	}
	var req PlaybackStopRequest
	if err := decodeJSONBody(w, r, &req, false); err != nil || req.ItemID <= 0 || req.PositionMS < 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "valid item_id and non-negative position_ms are required")
		return
	}

	st, err := h.playbackFacade.StopSession(
		r.Context(),
		principal,
		userAccessFromPrincipal(principal),
		req.ItemID,
		req.PositionMS,
		req.DurationMS,
	)
	if err != nil {
		if errors.Is(err, catalog.ErrNotFound) || errors.Is(err, catalog.ErrForbidden) {
			writeCatalogError(w, err)
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to commit playback stop")
		return
	}
	writeJSON(w, http.StatusOK, playstateResponseFromCore(st))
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
		if plan.DeliveryContainer == playback.ContainerMPEGTS {
			return fmt.Sprintf("/media/v1/assets/%d/remux-ts/master.m3u8?%s", assetID, q)
		}
		return fmt.Sprintf("/media/v1/assets/%d/remux/master.m3u8?%s", assetID, q)
	case playback.TierDemuxedHybrid:
		if plan.DeliveryContainer == playback.ContainerMPEGTS {
			return fmt.Sprintf("/media/v1/assets/%d/hybrid-ts/%s/master.m3u8?%s", assetID, url.PathEscape(plan.ProfileHash), q)
		}
		return fmt.Sprintf("/media/v1/assets/%d/hybrid/%s/master.m3u8?%s", assetID, url.PathEscape(plan.ProfileHash), q)
	default:
		extra := ""
		if plan.AudioProfileHash != "" {
			extra = "&audio_profile=" + url.QueryEscape(plan.AudioProfileHash)
		}
		if plan.DeliveryContainer == playback.ContainerMPEGTS {
			return fmt.Sprintf("/media/v1/assets/%d/transcode-ts/%s/master.m3u8?%s%s", assetID, url.PathEscape(plan.ProfileHash), q, extra)
		}
		return fmt.Sprintf("/media/v1/assets/%d/transcode/%s/master.m3u8?%s%s", assetID, url.PathEscape(plan.ProfileHash), q, extra)
	}
}

func buildNativeStreamManifest(asset catalog.MediaAsset, plan playback.MediaPlan, client playback.ClientCapability, signedTicket string, durationMS int64) *NativeStreamManifestDTO {
	if plan.Tier == playback.TierDirectPlay || plan.DeliveryContainer == playback.ContainerMPEGTS {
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
		return buildCMAFTrackURLs(fmt.Sprintf("/media/v1/assets/%d/transcode/%s", assetID, url.PathEscape(v.ProfileHash)), qTicket, false)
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
