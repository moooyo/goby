package apiv1

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/cmaf/hls"
	"github.com/moooyo/goby/internal/kernel/ticket"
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
	ClientVTT        bool     `json:"client_vtt,omitempty"`
	PreferCMAFHLS    bool     `json:"prefer_cmaf_hls,omitempty"`
	PreferMPEGTS     bool     `json:"prefer_mpegts,omitempty"`
}

// FromCoreClientCapability converts playback.ClientCapability into its native API JSON DTO.
func FromCoreClientCapability(c playback.ClientCapability) ClientCapability {
	return ClientCapability{
		Containers:       c.Containers,
		VideoCodecs:      c.VideoCodecs,
		AudioCodecs:      c.AudioCodecs,
		MaxWidth:         c.MaxWidth,
		MaxHeight:        c.MaxHeight,
		MaxBitrateBPS:    c.MaxBitrateBPS,
		MaxAudioChannels: c.MaxAudioChannels,
		SupportsHDR:      c.SupportsHDR,
		SupportsDV:       c.SupportsDV,
		Supports10Bit:    c.Supports10Bit,
		ClientASS:        c.ClientASS,
		ClientPGS:        c.ClientPGS,
		ClientVTT:        c.ClientVTT,
		PreferCMAFHLS:    c.PreferCMAFHLS,
		PreferMPEGTS:     c.PreferMPEGTS,
	}
}

// ToCore converts ClientCapability into playback.ClientCapability.
func (c ClientCapability) ToCore() playback.ClientCapability {
	return playback.ClientCapability{
		Containers:       c.Containers,
		VideoCodecs:      c.VideoCodecs,
		AudioCodecs:      c.AudioCodecs,
		MaxWidth:         c.MaxWidth,
		MaxHeight:        c.MaxHeight,
		MaxBitrateBPS:    c.MaxBitrateBPS,
		MaxAudioChannels: c.MaxAudioChannels,
		SupportsHDR:      c.SupportsHDR,
		SupportsDV:       c.SupportsDV,
		Supports10Bit:    c.Supports10Bit,
		ClientASS:        c.ClientASS,
		ClientPGS:        c.ClientPGS,
		ClientVTT:        c.ClientVTT,
		PreferCMAFHLS:    c.PreferCMAFHLS,
		PreferMPEGTS:     c.PreferMPEGTS,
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
	merged.ClientVTT = merged.ClientVTT || core.ClientVTT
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
	Index      int    `json:"index"`
	Codec      string `json:"codec"`
	Language   string `json:"language,omitempty"`
	Title      string `json:"title,omitempty"`
	IsDefault  bool   `json:"is_default"`
	IsForced   bool   `json:"is_forced"`
	IsExternal bool   `json:"is_external"`
	BlobKey    string `json:"blob_key,omitempty"`
	URL        string `json:"url,omitempty"`
}

// MarkerDTO describes a timed chapter, intro, recap, or credits segment in milliseconds.
type MarkerDTO struct {
	Kind    string `json:"kind"`
	StartMS int64  `json:"start_ms"`
	EndMS   int64  `json:"end_ms"`
	Title   string `json:"title,omitempty"`
	Source  string `json:"source,omitempty"`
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
	if h.catalog == nil || h.mediaPlane == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "playback services unavailable")
		return
	}
	var req CreatePlaybackSessionRequest
	if err := decodeJSONBody(w, r, &req, false); err != nil || req.ItemID <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "valid item_id and playback payload are required")
		return
	}

	now := h.now().UTC()
	if h.playstate != nil && principal.User.MaxActiveSessions > 0 {
		activeStreams := h.playstate.ActiveStreams(now)
		userCount := 0
		sameSessionActive := false
		for _, st := range activeStreams {
			if st.UserID == principal.User.ID {
				userCount++
				if st.SessionID == principal.SessionID {
					sameSessionActive = true
				}
			}
		}
		if !sameSessionActive && userCount >= principal.User.MaxActiveSessions {
			w.Header().Set("Retry-After", "5")
			writeError(w, http.StatusTooManyRequests, "concurrency_limit", "maximum concurrent playback sessions reached")
			return
		}
	}

	access := userAccessFromPrincipal(principal)
	detail, err := h.catalog.GetDetail(r.Context(), access, req.ItemID)
	if err != nil {
		writeCatalogError(w, err)
		return
	}
	if !detail.Kind.IsPlayable() {
		writeError(w, http.StatusUnprocessableEntity, "not_playable", "catalog item is not directly playable")
		return
	}

	asset, segStartMS, segEndMS, hasSubWindow, ok := selectPlayableAssetWithWindow(detail, req.VersionID, req.AssetID)
	if !ok {
		writeError(w, http.StatusNotFound, "asset_not_found", "no playable media asset found for item")
		return
	}

	desc := buildAssetDescriptor(asset)
	clientCap := req.Client.ToCore()
	if hasSubWindow {
		clientCap.PreferCMAFHLS = true
		if segEndMS > segStartMS {
			desc.DurationMS = segEndMS - segStartMS
		}
	}
	serverVideoCodecs := h.serverVideoCodecs
	if h.serverVideoCodecsProvider != nil {
		serverVideoCodecs = h.serverVideoCodecsProvider()
	}
	planStart := time.Now()
	plan, err := playback.Plan(playback.PlanRequest{
		Asset:             desc,
		Client:            clientCap,
		PreferredAudioIdx: req.PreferredAudioIdx,
		PreferredSubIdx:   req.PreferredSubIdx,
		UserMaxBitrateBPS: principal.User.MaxBitrateBPS,
		AllowTranscode:    principal.User.AllowTranscode,
		ServerVideoCodecs: serverVideoCodecs,
		GridDurationMS:    h.effectiveGridDurationMS(),
	})
	planDur := time.Since(planStart)
	if err != nil {
		if !principal.User.AllowTranscode {
			writeError(w, http.StatusForbidden, "transcode_disallowed", err.Error())
			return
		}
		writeError(w, http.StatusUnprocessableEntity, "unplayable_profile", err.Error())
		return
	}
	h.diagnostics.Record(playback.TraceFromPlan("native", principal.User.ID, principal.SessionID, detail.ID, desc, plan, planDur, now))

	claims := buildPlaybackTicketClaims(principal, asset.ID, asset.MediaRevision, plan)
	if hasSubWindow {
		claims.SegmentStartMS = segStartMS
		claims.SegmentEndMS = segEndMS
	}
	tok, _, err := h.mediaPlane.MintAssetTicket(claims, h.ticketTTL)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "ticket_sign_failed", "failed to sign media ticket")
		return
	}

	streamURL := buildStreamURL(asset.ID, plan, tok)

	audioTracks := make([]AudioTrackDTO, 0)
	subTracks := make([]SubtitleTrackDTO, 0)
	blobClaims := blobClaimsForPrincipal(principal)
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

	writeJSON(w, http.StatusOK, PlaybackSessionResponse{
		SessionID:        principal.SessionID,
		ItemID:           detail.ID,
		AssetID:          asset.ID,
		MediaRevision:    asset.MediaRevision,
		Tier:             plan.Tier,
		ProfileHash:      plan.ProfileHash,
		StreamURL:        streamURL,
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
	if h.playstate == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "playstate service unavailable")
		return
	}
	var req PlaybackStopRequest
	if err := decodeJSONBody(w, r, &req, false); err != nil || req.ItemID <= 0 || req.PositionMS < 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "valid item_id and non-negative position_ms are required")
		return
	}

	durationMS := req.DurationMS
	if h.catalog != nil {
		access := userAccessFromPrincipal(principal)
		sum, err := h.catalog.GetItemStaticSummary(r.Context(), access, req.ItemID)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		if durationMS <= 0 {
			durationMS = sum.DurationMS
		}
	}

	st, err := h.playstate.ReportStopped(
		r.Context(),
		principal.SessionID,
		principal.User.ID,
		req.ItemID,
		req.PositionMS,
		durationMS,
		h.now().UTC(),
	)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to commit playback stop")
		return
	}
	if h.releaseSession != nil && principal.SessionID > 0 {
		h.releaseSession(principal.SessionID)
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

func selectPlayableAssetWithWindow(detail *catalog.ItemDetail, versionID, assetID int64) (asset catalog.MediaAsset, segStartMS, segEndMS int64, hasSubWindow bool, ok bool) {
	if detail == nil || len(detail.Versions) == 0 {
		return catalog.MediaAsset{}, 0, 0, false, false
	}
	extractWin := func(v catalog.MediaVersion, a catalog.MediaAsset) (int64, int64, bool) {
		for _, seg := range v.Segments {
			if seg.AssetID != a.ID {
				continue
			}
			end := seg.EndMS
			if end <= 0 && a.DurationMS > seg.StartMS {
				end = a.DurationMS
			}
			if seg.StartMS > 0 || (end > 0 && a.DurationMS > 0 && end < a.DurationMS) {
				return seg.StartMS, end, true
			}
			return 0, 0, false
		}
		return 0, 0, false
	}
	if assetID > 0 {
		for _, v := range detail.Versions {
			for _, a := range v.Assets {
				if a.ID == assetID && isAssetPlayable(a) {
					s, e, sub := extractWin(v, a)
					return a, s, e, sub, true
				}
			}
		}
		return catalog.MediaAsset{}, 0, 0, false, false
	}
	if versionID > 0 {
		for _, v := range detail.Versions {
			if v.ID == versionID {
				if a, found := firstPlayableAsset(v.Assets); found {
					s, e, sub := extractWin(v, a)
					return a, s, e, sub, true
				}
				return catalog.MediaAsset{}, 0, 0, false, false
			}
		}
		return catalog.MediaAsset{}, 0, 0, false, false
	}
	for _, v := range detail.Versions {
		if v.IsDefault {
			if a, found := firstPlayableAsset(v.Assets); found {
				s, e, sub := extractWin(v, a)
				return a, s, e, sub, true
			}
		}
	}
	for _, v := range detail.Versions {
		if a, found := firstPlayableAsset(v.Assets); found {
			s, e, sub := extractWin(v, a)
			return a, s, e, sub, true
		}
	}
	return catalog.MediaAsset{}, 0, 0, false, false
}

func selectPlayableAsset(detail *catalog.ItemDetail, versionID, assetID int64) (catalog.MediaAsset, bool) {
	a, _, _, _, ok := selectPlayableAssetWithWindow(detail, versionID, assetID)
	return a, ok
}

func firstPlayableAsset(assets []catalog.MediaAsset) (catalog.MediaAsset, bool) {
	for _, a := range assets {
		if isAssetPlayable(a) {
			return a, true
		}
	}
	return catalog.MediaAsset{}, false
}

func isAssetPlayable(a catalog.MediaAsset) bool {
	if a.ID <= 0 {
		return false
	}
	return a.Status == "" || strings.EqualFold(a.Status, "active")
}

func buildAssetDescriptor(asset catalog.MediaAsset) playback.AssetDescriptor {
	desc := playback.AssetDescriptor{
		AssetID:       asset.ID,
		MediaRevision: asset.MediaRevision,
		Container:     asset.Container,
		DurationMS:    asset.DurationMS,
		BitrateBPS:    asset.BitrateBPS,
	}
	for _, st := range asset.Streams {
		switch strings.ToLower(strings.TrimSpace(st.Kind)) {
		case "video":
			if desc.Video == nil {
				desc.Video = &playback.VideoStream{
					Index:       int(st.StreamIndex),
					Codec:       st.Codec,
					Profile:     st.Profile,
					BitDepth:    int(st.BitDepth),
					Chroma:      st.Chroma,
					Width:       int(st.Width),
					Height:      int(st.Height),
					HDR:         st.DVProfile > 0 || isHDRTransfer(st.ColorTransfer),
					DolbyVision: st.DVProfile > 0,
					Interlaced:  st.IsInterlaced,
					BitrateBPS:  asset.BitrateBPS,
				}
			}
		case "audio":
			desc.AudioStreams = append(desc.AudioStreams, playback.AudioStream{
				Index:      int(st.StreamIndex),
				Codec:      st.Codec,
				Channels:   int(st.Channels),
				SampleRate: int(st.SampleRate),
				Language:   st.Language,
				Title:      st.Title,
				IsDefault:  st.IsDefault,
			})
		case "subtitle":
			desc.Subtitles = append(desc.Subtitles, playback.SubtitleStream{
				Index:      int(st.StreamIndex),
				Codec:      st.Codec,
				Language:   st.Language,
				Title:      st.Title,
				IsDefault:  st.IsDefault,
				IsForced:   st.IsForced,
				IsExternal: st.IsExternal,
			})
		}
	}
	return desc
}

func isHDRTransfer(transfer string) bool {
	switch strings.ToLower(strings.TrimSpace(transfer)) {
	case "smpte2084", "pq", "arib-std-b67", "hlg", "hdr10", "hdr10+":
		return true
	default:
		return false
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

func buildPlaybackTicketClaims(principal identity.Principal, assetID int64, mediaRev int32, plan playback.MediaPlan) ticket.Claims {
	claims := ticket.Claims{
		UserID:         principal.User.ID,
		SessionID:      principal.SessionID,
		AssetID:        assetID,
		MediaRevision:  mediaRev,
		PolicyVersion:  principal.User.PolicyVersion,
		AuthGen:        principal.User.AuthGen,
		AllowedPrefix:  fmt.Sprintf("/media/v1/assets/%d/", assetID),
		AllowDirect:    plan.Tier == playback.TierDirectPlay || principal.User.AllowDownload,
		AllowTranscode: principal.User.AllowTranscode && plan.Tier != playback.TierDirectPlay,
		AllowDownload:  principal.User.AllowDownload,
	}
	switch plan.Tier {
	case playback.TierWindowTranscode:
		claims.MaxVideoWidth = plan.TargetWidth
		claims.MaxVideoHeight = plan.TargetHeight
		claims.MaxBitrateBPS = plan.TargetBitrateBPS
		if principal.User.MaxBitrateBPS > 0 && (claims.MaxBitrateBPS == 0 || principal.User.MaxBitrateBPS < claims.MaxBitrateBPS) {
			claims.MaxBitrateBPS = principal.User.MaxBitrateBPS
		}
		if plan.SubtitleDelivery == playback.SubtitleBurnIn {
			claims.AllowedProfile = plan.ProfileHash
		}
	case playback.TierDemuxedHybrid, playback.TierCMAFRemux:
		claims.MaxVideoWidth = plan.TargetWidth
		claims.MaxVideoHeight = plan.TargetHeight
		claims.MaxBitrateBPS = principal.User.MaxBitrateBPS
	}
	return claims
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
