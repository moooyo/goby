package apiv1

import (
	"errors"
	"net/http"
	"strings"

	"github.com/moooyo/goby/internal/api/httpedge"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/cmaf/hls"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
)

// PlaybackSelection enumerates version/asset selection modes on POST /api/v1/playback/sessions.
type PlaybackSelection string

// PlaybackStopReason enumerates terminal playback stop reasons on POST /api/v1/playback/stop.
type PlaybackStopReason string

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
	TrackSourceAssetID   int64                     `json:"track_source_asset_id,omitempty"`
	RequireSubtitle      bool                      `json:"require_subtitle,omitempty"`
	Selection            PlaybackSelection         `json:"selection,omitempty"`
	PlaybackID           string                    `json:"playback_id,omitempty"`
	CreateOpID           string                    `json:"create_op_id,omitempty"`
	IntentRevision       int64                     `json:"intent_revision,omitempty"`
	ItemID               int64                     `json:"item_id"`
	VersionID            int64                     `json:"version_id,omitempty"`
	AssetID              int64                     `json:"asset_id,omitempty"`
	PreferredAudioIdx    *int                      `json:"preferred_audio_idx,omitempty"`
	PreferredSubIdx      *int                      `json:"preferred_sub_idx,omitempty"`
	PreferredAudioLang   string                    `json:"preferred_audio_lang,omitempty"`
	PreferredSubLang     string                    `json:"preferred_sub_lang,omitempty"`
	PreferredSubDisabled bool                      `json:"preferred_sub_disabled,omitempty"`
	StartPositionMS      *int64                    `json:"start_position_ms,omitempty"`
	ForceTranscode       bool                      `json:"force_transcode,omitempty"`
	Client               playback.ClientCapability `json:"client"`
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
	InitMP4B64         string `json:"init_mp4_b64,omitempty"`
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
	InitMP4B64         string `json:"init_mp4_b64,omitempty"`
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
	InitMP4B64         string `json:"init_mp4_b64,omitempty"`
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
	TerminalOpID string             `json:"terminal_op_id"`
	Reason       PlaybackStopReason `json:"reason"`
	DurationMS   int64              `json:"duration_ms,omitempty"` // Client observation only. Never the completion denominator.
}

func (req PlaybackProgressRequest) instanceID() (int64, error) {
	if req.EventSeq <= 0 || req.IntentRevision <= 0 || req.PlanRevision <= 0 || req.Presented == nil {
		return 0, playstate.ErrInvalidPlaybackID
	}
	return playstate.ParsePlaybackID(req.PlaybackID)
}

func playbackInstanceError(err error) error {
	switch {
	case errors.Is(err, playstate.ErrConcurrencyLimit),
		errors.Is(err, playstate.ErrPlaybackNotFound),
		errors.Is(err, playstate.ErrPlaybackMismatch),
		errors.Is(err, playstate.ErrPlaybackTerminal),
		errors.Is(err, playstate.ErrStaleIntentRevision),
		errors.Is(err, playstate.ErrStaleStop),
		errors.Is(err, playstate.ErrTerminalOpConflict),
		errors.Is(err, playstate.ErrInvalidPlaybackID),
		errors.Is(err, playstate.ErrInvalidStopReason):
		return err
	default:
		return httpedge.NewError(http.StatusServiceUnavailable, "playback_unavailable", "could not commit playback event")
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

func (h *Handler) handlePlaybackCapabilities(_ http.ResponseWriter, _ *http.Request, _ identity.Principal, _ httpedge.NoBody) (CapabilitiesResponse, error) {
	ladder := make([]RenditionInfo, len(playback.StandardLadder))
	for i, r := range playback.StandardLadder {
		ladder[i] = RenditionInfo{
			Name:       r.Name,
			Width:      r.Width,
			Height:     r.Height,
			BitrateBPS: r.BitrateBPS,
		}
	}
	parallelLimit := mediaplane.DefaultMaxDownloadsPerUser
	if h.mediaPlane != nil {
		parallelLimit = h.mediaPlane.ParallelLimit()
	}
	return CapabilitiesResponse{
		ParallelLimit:    parallelLimit,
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
	}, nil
}

func (h *Handler) handleCreatePlaybackSession(_ http.ResponseWriter, r *http.Request, principal identity.Principal, req CreatePlaybackSessionRequest) (PlaybackSessionResponse, error) {
	if h.catalog == nil || h.mediaPlane == nil || h.playbackFacade == nil {
		return PlaybackSessionResponse{}, httpedge.ServiceUnavailable("playback services unavailable")
	}
	if req.ItemID <= 0 {
		return PlaybackSessionResponse{}, httpedge.BadRequest("valid item_id and playback payload are required")
	}

	now := h.now().UTC()
	access := userAccessFromPrincipal(principal)
	if req.TrackSourceAssetID < 0 || (req.TrackSourceAssetID > 0 && (req.PlaybackID == "" || req.VersionID == 0 || req.AssetID != 0)) || req.IntentRevision < 0 || req.VersionID < 0 || req.AssetID < 0 || len(req.CreateOpID) > 128 || (req.PlaybackID != "" && (req.IntentRevision <= 0 || req.CreateOpID != "")) {
		return PlaybackSessionResponse{}, httpedge.BadRequest("invalid playback identity or revision")
	}
	selection := playback.SelectionAuto
	switch {
	case req.Selection == "" && (req.VersionID > 0 || req.AssetID > 0), req.Selection == "asset" && req.AssetID > 0, req.Selection == "version" && req.VersionID > 0 && req.AssetID == 0:
		selection = playback.SelectionPinned
	case (req.Selection == "" || req.Selection == "auto") && req.VersionID == 0 && req.AssetID == 0:
	default:
		return PlaybackSessionResponse{}, httpedge.NewError(http.StatusBadRequest, "invalid_selection", "selection does not match version_id or asset_id")
	}
	var id int64
	var err error
	if req.PlaybackID != "" {
		id, err = playstate.ParsePlaybackID(req.PlaybackID)
	} else {
		id, err = playstate.NewPlaybackID()
	}
	if err != nil {
		return PlaybackSessionResponse{}, playbackInstanceError(err)
	}
	if h.playstate == nil && (principal.User.MaxActiveSessions > 0 || req.PlaybackID != "") {
		return PlaybackSessionResponse{}, playbackInstanceError(playstate.ErrAdmissionUnavailable)
	}
	parallelLimit := h.mediaPlane.ParallelLimit()
	if parallelLimit == 1 {
		req.Client.PreferParallelBuffering = false
	}
	planned, err := h.playbackFacade.PlanSingle(r.Context(), playback.SingleSessionRequest{
		TrackSourceAssetID:   req.TrackSourceAssetID,
		StartPositionMS:      req.StartPositionMS,
		IntentRevision:       max(1, req.IntentRevision),
		PlaybackID:           id,
		SelectionMode:        selection,
		SkipConcurrencyCheck: h.playstate != nil,
		Protocol:             "native",
		Principal:            principal,
		Access:               access,
		ItemID:               req.ItemID,
		VersionID:            req.VersionID,
		AssetID:              req.AssetID,
		Client:               req.Client,
		PreferredAudioIdx:    req.PreferredAudioIdx,
		PreferredSubIdx:      req.PreferredSubIdx,
		PreferredAudioLang:   req.PreferredAudioLang,
		PreferredSubLang:     req.PreferredSubLang,
		PreferredSubDisabled: req.PreferredSubDisabled,
		RequireSubtitle:      req.RequireSubtitle,
		ForceTranscode:       req.ForceTranscode,
		AllowedPrefixFn: func(_, assetID int64, _ playback.MediaPlan) string {
			return mediaplane.AssetPrefix(assetID)
		},
	})
	if err != nil {
		switch {
		case errors.Is(err, playback.ErrServiceUnavailable):
			return PlaybackSessionResponse{}, httpedge.ServiceUnavailable("playback services unavailable")
		case errors.Is(err, playback.ErrConcurrencyLimit):
			return PlaybackSessionResponse{}, httpedge.NewError(http.StatusTooManyRequests, "concurrency_limit", "maximum concurrent playback sessions reached").WithHeader("Retry-After", "5")
		case errors.Is(err, playback.ErrNotPlayable):
			return PlaybackSessionResponse{}, httpedge.NewError(http.StatusUnprocessableEntity, "not_playable", "catalog item is not directly playable")
		case errors.Is(err, playback.ErrIncompletePresentation):
			return PlaybackSessionResponse{}, httpedge.NewError(http.StatusUnprocessableEntity, "incomplete_presentation", err.Error())
		case errors.Is(err, playback.ErrAssetNotFound):
			return PlaybackSessionResponse{}, httpedge.NewError(http.StatusNotFound, "asset_not_found", "no playable media asset found for item")
		case errors.Is(err, playback.ErrTranscodeDisallowed):
			return PlaybackSessionResponse{}, httpedge.NewError(http.StatusForbidden, "transcode_disallowed", err.Error())
		case errors.Is(err, playback.ErrUnplayableProfile):
			return PlaybackSessionResponse{}, httpedge.NewError(http.StatusUnprocessableEntity, "unplayable_profile", err.Error())
		case errors.Is(err, playback.ErrTicketSignFailed):
			return PlaybackSessionResponse{}, httpedge.NewError(http.StatusInternalServerError, "ticket_sign_failed", "failed to sign media ticket")
		default:
			return PlaybackSessionResponse{}, err
		}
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
			return PlaybackSessionResponse{}, httpedge.NewError(http.StatusUnprocessableEntity, "timeline_unavailable", "cannot resolve playback window")
		}
	}
	admitted, err := h.playbackFacade.AdmitPlayback(r.Context(), playback.AdmitPlaybackRequest{
		Principal:         principal,
		PlaybackID:        id,
		Renegotiate:       req.PlaybackID != "",
		CreateOpID:        req.CreateOpID,
		ItemID:            detail.ID,
		AssetID:           asset.ID,
		Tier:              string(plan.Tier),
		LogicalDurationMS: durationMS,
		PositionMS:        positionMS,
		IntentRevision:    max(1, req.IntentRevision),
		Claims:            &planned.Claims,
	})
	if err != nil {
		if errors.Is(err, playback.ErrTicketSignFailed) {
			return PlaybackSessionResponse{}, httpedge.NewError(http.StatusInternalServerError, "ticket_sign_failed", "failed to renew media ticket")
		}
		return PlaybackSessionResponse{}, playbackInstanceError(err)
	}
	admission := admitted.Admission
	if admitted.RemintedTicket != "" {
		tok = admitted.RemintedTicket
	}
	streamURL := mediaplane.BuildStreamURL(asset.ID, plan, tok, 0)

	audioTracks := make([]AudioTrackDTO, 0)
	subTracks := make([]SubtitleTrackDTO, 0)
	blobClaims := blobClaimsForPrincipal(principal)

	var (
		fontAtts []mediaplane.AttachmentMeta
		fontURLs []string
	)
	if len(asset.Attachments) > 0 {
		fontAtts = make([]mediaplane.AttachmentMeta, 0, len(asset.Attachments))
		seenFontBlobs := make(map[string]struct{}, len(asset.Attachments))
		for _, att := range asset.Attachments {
			if att.BlobKey == "" || !mediaplane.IsFontAttachment(att.Filename, att.MimeType) {
				continue
			}
			if _, dup := seenFontBlobs[att.BlobKey]; dup {
				continue
			}
			seenFontBlobs[att.BlobKey] = struct{}{}
			fontAtts = append(fontAtts, mediaplane.AttachmentMeta{
				Filename: att.Filename,
				MimeType: att.MimeType,
				BlobKey:  att.BlobKey,
			})
			if signedURL, bErr := h.mediaPlane.SignedDerivedBlobURL(att.BlobKey, blobClaims, h.ticketTTL); bErr == nil {
				fontURLs = append(fontURLs, signedURL)
			}
		}
	}
	fontAssetMeta := mediaplane.AssetMeta{
		AssetID:       asset.ID,
		RelPath:       asset.RelPath,
		Container:     asset.Container,
		DurationMS:    asset.DurationMS,
		MediaRevision: asset.MediaRevision,
		Attachments:   fontAtts,
	}

	var unextractedEmbeddedSubIndices []int
	isMKVAsset := strings.EqualFold(asset.Container, "mkv") ||
		strings.EqualFold(asset.Container, "matroska") ||
		strings.EqualFold(asset.Container, "webm") ||
		strings.HasSuffix(strings.ToLower(asset.RelPath), ".mkv") ||
		strings.HasSuffix(strings.ToLower(asset.RelPath), ".webm")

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
			plannedLiveURL := false
			if h.mediaPlane != nil {
				subMeta := mediaplane.SubtitleMeta{
					Index:      int(st.StreamIndex),
					Codec:      st.Codec,
					Language:   st.Language,
					Title:      st.Title,
					IsExternal: st.IsExternal,
					BlobKey:    st.BlobKey,
				}
				if subDTO.URL == "" {
					if liveURL := h.mediaPlane.PlanLiveSubtitleURL(fontAssetMeta, subMeta, tok); liveURL != "" {
						subDTO.URL = liveURL
						plannedLiveURL = true
					}
				}
				if int(st.StreamIndex) == plan.SelectedSubIdx {
					subDTO.FontURLs = h.mediaPlane.PlanSubtitleFontURLs(r.Context(), fontAssetMeta, subMeta, tok)
				}
				if mURL := h.mediaPlane.PlanPGSManifestURL(fontAssetMeta, subMeta, tok); mURL != "" {
					subDTO.ManifestURL = mURL
				}
			}
			if !st.IsExternal && st.BlobKey == "" && st.StreamIndex >= 0 {
				codecLower := strings.ToLower(strings.TrimSpace(st.Codec))
				isPGS := codecLower == "pgs" || codecLower == "pgssub" || codecLower == "hdmv_pgs_subtitle" || codecLower == "sup"
				needsBurnIn := plan.SubtitleDelivery == playback.SubtitleBurnIn && int(st.StreamIndex) == plan.SelectedSubIdx
				if !(isMKVAsset && isPGS) && (!plannedLiveURL || needsBurnIn) {
					unextractedEmbeddedSubIndices = append(unextractedEmbeddedSubIndices, int(st.StreamIndex))
				}
			}
			subTracks = append(subTracks, subDTO)
		}
	}
	if len(unextractedEmbeddedSubIndices) > 0 && h.onEmbeddedSubtitlesNeeded != nil && asset.ID > 0 {
		libID := asset.LibraryID
		if libID <= 0 {
			libID = detail.LibraryID
		}
		h.onEmbeddedSubtitlesNeeded(libID, detail.ID, asset.ID, asset.RelPath, asset.MediaRevision, unextractedEmbeddedSubIndices)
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

	nativeStream := buildNativeStreamManifest(asset, plan, req.Client, tok, partDuration)
	if nativeStream != nil {
		if hasSubWindow {
			if !remuxWindow {
				anchor = segStartMS
			}
			nativeStream.setWindowAnchor(segStartMS, anchor)
		}
		populateInlineInitSegments(r.Context(), h.mediaPlane, nativeStream, asset, plan, hasSubWindow, segStartMS, segEndMS)
	}
	return PlaybackSessionResponse{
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
	}, nil
}

func (h *Handler) handlePlaybackProgress(_ http.ResponseWriter, r *http.Request, principal identity.Principal, req PlaybackProgressRequest) (httpedge.NoBody, error) {
	if h.playstate == nil {
		return httpedge.NoBody{}, httpedge.ServiceUnavailable("playstate service unavailable")
	}
	if req.ItemID <= 0 || req.PositionMS < 0 {
		return httpedge.NoBody{}, httpedge.BadRequest("valid item_id and non-negative position_ms are required")
	}
	if h.catalog != nil {
		if err := h.catalog.CheckItemAccess(r.Context(), userAccessFromPrincipal(principal), req.ItemID); err != nil {
			return httpedge.NoBody{}, err
		}
	}

	id, err := req.instanceID()
	if err != nil {
		return httpedge.NoBody{}, playbackInstanceError(err)
	}
	state := playstate.PlaybackStatePlanned
	if *req.Presented {
		state = playstate.NormalizePlaybackState("", req.Paused)
	}
	result := h.playstate.ReportPlaybackProgress(r.Context(), playstate.PlaybackProgressReport{
		PlaybackID: id, AuthSessionID: principal.SessionID, UserID: principal.User.ID, ItemID: req.ItemID, AssetID: req.AssetID, Tier: req.Tier,
		PositionMS: req.PositionMS, Paused: req.Paused, State: state, EventSeq: req.EventSeq, IntentRevision: req.IntentRevision, PlanRevision: req.PlanRevision, Presented: *req.Presented,
		MaxActiveSessions: principal.User.MaxActiveSessions, Now: h.now().UTC(),
	})
	if !result.Accepted && result.RejectReason != playstate.RejectDuplicateSeq {
		if result.RejectReason == playstate.RejectConcurrencyLimit {
			return httpedge.NoBody{}, playbackInstanceError(playstate.ErrConcurrencyLimit)
		}
		if result.RejectReason == playstate.RejectPrincipalMismatch || result.RejectReason == playstate.RejectUnknownPlayback {
			return httpedge.NoBody{}, playbackInstanceError(playstate.ErrPlaybackMismatch)
		}
		return httpedge.NoBody{}, httpedge.Conflict("stale_playback", string(result.RejectReason))
	}
	if result.Accepted && *req.Presented {
		h.diagnostics.Observe(id, req.IntentRevision, req.AssetID, "", "", true)
	}
	return httpedge.NoBody{}, nil
}

func (h *Handler) handlePlaybackStop(_ http.ResponseWriter, r *http.Request, principal identity.Principal, req PlaybackStopRequest) (PlaystateResponse, error) {
	if h.catalog == nil || h.playstate == nil {
		return PlaystateResponse{}, httpedge.ServiceUnavailable("playstate service unavailable")
	}
	if req.ItemID <= 0 || req.PositionMS < 0 {
		return PlaystateResponse{}, httpedge.BadRequest("valid item_id and non-negative position_ms are required")
	}

	id, err := req.instanceID()
	if err != nil {
		return PlaystateResponse{}, playbackInstanceError(err)
	}
	reason, err := playstate.NormalizeStopReason(string(req.Reason))
	if err != nil || strings.TrimSpace(string(req.Reason)) == "" || reason == playstate.StopReasonExpired || strings.TrimSpace(req.TerminalOpID) == "" || len(req.TerminalOpID) > 128 {
		return PlaystateResponse{}, playbackInstanceError(playstate.ErrInvalidStopReason)
	}
	if err = h.catalog.CheckItemAccess(r.Context(), userAccessFromPrincipal(principal), req.ItemID); err != nil {
		return PlaystateResponse{}, err
	}
	result, err := h.playbackFacade.StopPlayback(r.Context(), playstate.StopPlaybackRequest{
		PlaybackID: id, TerminalOpID: req.TerminalOpID, AuthSessionID: principal.SessionID, UserID: principal.User.ID, ItemID: req.ItemID, AssetID: req.AssetID, DeliveryTier: req.Tier,
		PositionMS: req.PositionMS, Reason: reason, EventSeq: req.EventSeq, IntentRevision: req.IntentRevision, PlanRevision: req.PlanRevision, Presented: req.Presented, Now: h.now().UTC(),
	}, 0)
	if err != nil {
		return PlaystateResponse{}, playbackInstanceError(err)
	}
	return playstateResponseFromCore(result.State), nil
}

func (h *Handler) handleSetWatched(_ http.ResponseWriter, r *http.Request, principal identity.Principal, req WatchedRequest) (PlaystateResponse, error) {
	if h.playstate == nil {
		return PlaystateResponse{}, httpedge.ServiceUnavailable("playstate service unavailable")
	}
	itemID, ok := httpedge.ParsePositiveID(r.PathValue("itemId"))
	if !ok {
		return PlaystateResponse{}, httpedge.BadRequest("invalid itemId")
	}
	if h.catalog != nil {
		if err := h.catalog.CheckItemAccess(r.Context(), userAccessFromPrincipal(principal), itemID); err != nil {
			return PlaystateResponse{}, err
		}
	}

	watched := true
	if req.Watched != nil {
		watched = *req.Watched
	}
	st, err := h.playstate.SetWatched(r.Context(), principal.User.ID, itemID, watched, h.now().UTC())
	if err != nil {
		return PlaystateResponse{}, httpedge.InternalError("failed to update watched state")
	}
	return playstateResponseFromCore(st), nil
}

func (h *Handler) handleSetFavorite(_ http.ResponseWriter, r *http.Request, principal identity.Principal, req FavoriteRequest) (PlaystateResponse, error) {
	if h.playstate == nil {
		return PlaystateResponse{}, httpedge.ServiceUnavailable("playstate service unavailable")
	}
	itemID, ok := httpedge.ParsePositiveID(r.PathValue("itemId"))
	if !ok {
		return PlaystateResponse{}, httpedge.BadRequest("invalid itemId")
	}
	if h.catalog != nil {
		if err := h.catalog.CheckItemAccess(r.Context(), userAccessFromPrincipal(principal), itemID); err != nil {
			return PlaystateResponse{}, err
		}
	}

	favorite := true
	if req.Favorite != nil {
		favorite = *req.Favorite
	}
	st, err := h.playstate.SetFavorite(r.Context(), principal.User.ID, itemID, favorite)
	if err != nil {
		return PlaystateResponse{}, httpedge.InternalError("failed to update favorite state")
	}
	return playstateResponseFromCore(st), nil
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
