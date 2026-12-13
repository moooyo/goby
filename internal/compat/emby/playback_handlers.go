package emby

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/kernel/idcodec"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
)

// POST /emby/Items/{itemId}/PlaybackInfo
func (a *Adapter) handlePlaybackInfo(w http.ResponseWriter, r *http.Request) {
	if a.catalog == nil || a.mediaPlane == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "playback services unavailable")
		return
	}
	principal, _ := principalFromContext(r.Context())

	itemID, err := idcodec.ParseFlexibleID(r.PathValue("itemId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid itemId")
		return
	}

	var req playbackInfoRequest
	if err := decodeEmbyJSON(w, r, &req, true); err != nil {
		writeEmbyDecodeError(w, err, "invalid PlaybackInfo JSON body")
		return
	}

	// Merge query parameters (Emby clients pass fields in either query or body).
	q := r.URL.Query()
	if req.UserID == "" {
		req.UserID = queryParam(q, "UserId")
	}
	if req.MaxStreamingBitrate <= 0 {
		req.MaxStreamingBitrate = queryInt64(q, "MaxStreamingBitrate", 0)
	}
	if req.StartTimeTicks <= 0 {
		req.StartTimeTicks = queryInt64(q, "StartTimeTicks", 0)
	}
	if req.AudioStreamIndex == nil {
		req.AudioStreamIndex = queryIntPtr(q, "AudioStreamIndex")
	}
	if req.SubtitleStreamIndex == nil {
		req.SubtitleStreamIndex = queryIntPtr(q, "SubtitleStreamIndex")
	}
	if req.MediaSourceID == "" {
		req.MediaSourceID = queryParam(q, "MediaSourceId")
	}
	if req.EnableDirectPlay == nil {
		req.EnableDirectPlay = queryBoolPtr(q, "EnableDirectPlay")
	}
	if req.EnableDirectStream == nil {
		req.EnableDirectStream = queryBoolPtr(q, "EnableDirectStream")
	}
	if req.EnableTranscoding == nil {
		req.EnableTranscoding = queryBoolPtr(q, "EnableTranscoding")
	}

	_, access, status, msg := a.resolveUserAccess(r.Context(), principal, req.UserID)
	if status != 0 {
		writeEmbyError(w, status, msg)
		return
	}

	var requestedAssetID int64
	if strings.TrimSpace(req.MediaSourceID) != "" {
		if parsed, err := idcodec.ParseFlexibleID(req.MediaSourceID); err == nil {
			requestedAssetID = parsed
		}
	}

	clientCap := translateDeviceProfile(req.DeviceProfile, req)
	allowTranscode := principal.User.AllowTranscode
	if req.EnableTranscoding != nil && !*req.EnableTranscoding {
		allowTranscode = false
	}
	startMS := ticksToMS(req.StartTimeTicks)

	planned, err := a.playbackFacade.PlanAllSources(r.Context(), playback.AllSourcesRequest{
		Protocol:          "emby",
		Principal:         principal,
		Access:            access,
		ItemID:            itemID,
		RequestedAssetID:  requestedAssetID,
		Client:            clientCap,
		PreferredAudioIdx: req.AudioStreamIndex,
		PreferredSubIdx:   req.SubtitleStreamIndex,
		AllowTranscode:    &allowTranscode,
		AllowedPrefixFn: func(detItemID, _ int64, plan playback.MediaPlan) string {
			if plan.Tier == playback.TierCMAFRemux && plan.DeliveryContainer == playback.ContainerMPEGTS {
				return fmt.Sprintf("/emby/videos/%s/remux-ts/", strings.ToLower(idcodec.EncodeHex32(detItemID)))
			}
			return ""
		},
	})
	if err != nil {
		switch {
		case errors.Is(err, playback.ErrServiceUnavailable):
			writeEmbyError(w, http.StatusServiceUnavailable, "playback services unavailable")
		case errors.Is(err, playback.ErrConcurrencyLimit):
			w.Header().Set("Retry-After", "5")
			writeEmbyError(w, http.StatusTooManyRequests, "maximum concurrent playback sessions reached")
		case errors.Is(err, playback.ErrTranscodeDisallowed), errors.Is(err, playback.ErrUnplayableProfile):
			writeEmbyError(w, http.StatusForbidden, err.Error())
		case errors.Is(err, playback.ErrTicketSignFailed):
			writeEmbyError(w, http.StatusInternalServerError, "failed to sign media ticket")
		default:
			writeCatalogError(w, err)
		}
		return
	}

	var subProfiles []embySubtitleProfile
	if req.DeviceProfile != nil {
		subProfiles = req.DeviceProfile.SubtitleProfiles
	}
	signBlob := func(blobKey string) string {
		return a.mintSubtitleBlobTicket(principal, blobKey)
	}

	mediaSources := make([]mediaSourceDto, 0, len(planned.Sources))
	for _, src := range planned.Sources {
		ms := buildPlannedMediaSource(planned.Detail.ID, src.VersionLabel, src.Asset, src.Plan, subProfiles, src.Ticket, signBlob, startMS)
		mediaSources = append(mediaSources, ms)
	}

	writeJSON(w, http.StatusOK, playbackInfoResponse{
		MediaSources:  mediaSources,
		PlaySessionID: idcodec.EncodeHex32(principal.SessionID),
	})
}

func buildPlannedMediaSource(
	itemID int64,
	label string,
	asset catalog.MediaAsset,
	plan playback.MediaPlan,
	subProfiles []embySubtitleProfile,
	assetToken string,
	signBlob func(blobKey string) string,
	startMS int64,
) mediaSourceDto {
	escapedTok := url.QueryEscape(assetToken)
	ms := mediaSourceDto{
		Protocol:     "File",
		ID:           idcodec.EncodeHex32(asset.ID),
		Path:         asset.RelPath,
		Type:         "Default",
		Container:    asset.Container,
		Size:         asset.FileSize,
		Name:         label,
		RunTimeTicks: msToTicks(asset.DurationMS),
		Bitrate:      asset.BitrateBPS,
		MediaStreams: buildEmbyMediaStreams(itemID, asset.ID, asset.Container, asset.Streams, &plan, subProfiles, signBlob),
	}
	if plan.SelectedAudioIdx >= 0 {
		idx := plan.SelectedAudioIdx
		ms.DefaultAudioStreamIdx = &idx
	}
	if plan.SelectedSubIdx >= 0 {
		idx := plan.SelectedSubIdx
		ms.DefaultSubStreamIdx = &idx
	}

	startParam := ""
	if startMS > 0 {
		startParam = fmt.Sprintf("&start_ms=%d", startMS)
	}

	switch plan.Tier {
	case playback.TierDirectPlay:
		ms.SupportsDirectPlay = true
		ms.SupportsDirectStream = true
		ms.SupportsTranscoding = false
		ms.DirectStreamURL = fmt.Sprintf("/media/v1/assets/%d/direct?%s=%s", asset.ID, ticket.QueryParam, escapedTok)

	case playback.TierCMAFRemux:
		if plan.DeliveryContainer == playback.ContainerMPEGTS {
			itemHex := idcodec.EncodeHex32(itemID)
			assetHex := idcodec.EncodeHex32(asset.ID)
			tsURL := fmt.Sprintf("/emby/Videos/%s/remux-ts/master.m3u8?MediaSourceId=%s&%s=%s%s",
				itemHex, assetHex, ticket.QueryParam, escapedTok, startParam)
			if plan.SelectedAudioIdx >= 0 {
				tsURL += fmt.Sprintf("&AudioStreamIndex=%d", plan.SelectedAudioIdx)
			}
			ms.SupportsDirectPlay = false
			ms.SupportsDirectStream = true
			ms.SupportsTranscoding = true
			ms.DirectStreamURL = tsURL
			ms.TranscodingURL = tsURL
			ms.TranscodingSubProtocol = "hls"
			ms.TranscodingContainer = "ts"
		} else {
			remuxURL := fmt.Sprintf("/media/v1/assets/%d/remux/master.m3u8?%s=%s%s", asset.ID, ticket.QueryParam, escapedTok, startParam)
			ms.SupportsDirectPlay = false
			ms.SupportsDirectStream = true
			ms.SupportsTranscoding = true
			ms.DirectStreamURL = remuxURL
			ms.TranscodingURL = remuxURL
			ms.TranscodingSubProtocol = "hls"
			ms.TranscodingContainer = "mp4"
		}

	case playback.TierDemuxedHybrid:
		if plan.DeliveryContainer == playback.ContainerMPEGTS {
			hybridTSURL := fmt.Sprintf("/media/v1/assets/%d/hybrid-ts/%s/master.m3u8?%s=%s%s",
				asset.ID, url.PathEscape(plan.ProfileHash), ticket.QueryParam, escapedTok, startParam)
			if plan.SelectedAudioIdx >= 0 {
				hybridTSURL += fmt.Sprintf("&AudioStreamIndex=%d", plan.SelectedAudioIdx)
			}
			ms.SupportsDirectPlay = false
			ms.SupportsDirectStream = true
			ms.SupportsTranscoding = true
			ms.TranscodingURL = hybridTSURL
			ms.TranscodingSubProtocol = "hls"
			ms.TranscodingContainer = "ts"
		} else {
			hybridURL := fmt.Sprintf("/media/v1/assets/%d/hybrid/%s/master.m3u8?%s=%s%s",
				asset.ID, url.PathEscape(plan.ProfileHash), ticket.QueryParam, escapedTok, startParam)
			ms.SupportsDirectPlay = false
			ms.SupportsDirectStream = true
			ms.SupportsTranscoding = true
			ms.TranscodingURL = hybridURL
			ms.TranscodingSubProtocol = "hls"
			ms.TranscodingContainer = "mp4"
		}

	default: // playback.TierWindowTranscode
		audioParam := ""
		if plan.AudioProfileHash != "" {
			audioParam = "&audio_profile=" + url.QueryEscape(plan.AudioProfileHash)
		}
		if plan.DeliveryContainer == playback.ContainerMPEGTS {
			transcodeTSURL := fmt.Sprintf("/media/v1/assets/%d/transcode-ts/%s/master.m3u8?%s=%s%s%s",
				asset.ID, url.PathEscape(plan.ProfileHash), ticket.QueryParam, escapedTok, startParam, audioParam)
			ms.SupportsDirectPlay = false
			ms.SupportsDirectStream = false
			ms.SupportsTranscoding = true
			ms.TranscodingURL = transcodeTSURL
			ms.TranscodingSubProtocol = "hls"
			ms.TranscodingContainer = "ts"
		} else {
			transcodeURL := fmt.Sprintf("/media/v1/assets/%d/transcode/%s/master.m3u8?%s=%s%s%s",
				asset.ID, url.PathEscape(plan.ProfileHash), ticket.QueryParam, escapedTok, startParam, audioParam)
			ms.SupportsDirectPlay = false
			ms.SupportsDirectStream = false
			ms.SupportsTranscoding = true
			ms.TranscodingURL = transcodeURL
			ms.TranscodingSubProtocol = "hls"
			ms.TranscodingContainer = "mp4"
		}
	}

	return ms
}

func buildEmbyMediaStreams(
	itemID int64,
	assetID int64,
	container string,
	streams []catalog.MediaStream,
	plan *playback.MediaPlan,
	subProfiles []embySubtitleProfile,
	signBlob func(blobKey string) string,
) []mediaStreamDto {
	out := make([]mediaStreamDto, 0, len(streams))
	itemHex := idcodec.EncodeHex32(itemID)
	assetHex := idcodec.EncodeHex32(assetID)
	for _, st := range streams {
		dto := mediaStreamDto{
			Codec:         st.Codec,
			Language:      st.Language,
			Title:         st.Title,
			Type:          mapStreamKindToEmby(st.Kind),
			Index:         st.StreamIndex,
			IsDefault:     st.IsDefault,
			IsForced:      st.IsForced,
			IsExternal:    st.IsExternal || st.BlobKey != "",
			Height:        st.Height,
			Width:         st.Width,
			Profile:       st.Profile,
			BitDepth:      st.BitDepth,
			Channels:      st.Channels,
			ChannelLayout: st.ChannelLayout,
			SampleRate:    st.SampleRate,
			ColorSpace:    st.ColorSpace,
			ColorTransfer: st.ColorTransfer,
		}
		if strings.EqualFold(st.Kind, "subtitle") {
			isText := isTextSubtitleCodec(st.Codec)
			dto.DisplayTitle = buildSubtitleDisplayTitle(st)
			dto.IsTextSubtitleStream = isText
			dto.SupportsExternalStream = isText || st.IsExternal || st.BlobKey != ""
			if plan != nil && plan.SelectedSubIdx == int(st.StreamIndex) && plan.SubtitleDelivery == playback.SubtitleBurnIn {
				dto.DeliveryMethod = "Encode"
			} else if st.BlobKey != "" {
				dto.DeliveryMethod = "External"
				fmtExt := chooseExternalSubtitleFormat(st.Codec, st.Language, container, subProfiles)
				deliveryURL := fmt.Sprintf("/emby/Videos/%s/%s/Subtitles/%d/Stream.%s", itemHex, assetHex, st.StreamIndex, fmtExt)
				if signBlob != nil {
					if tok := signBlob(st.BlobKey); tok != "" {
						deliveryURL += "?" + ticket.QueryParam + "=" + url.QueryEscape(tok)
					}
				}
				dto.DeliveryURL = deliveryURL
				dto.IsExternalURL = false
			}
		}
		out = append(out, dto)
	}
	return out
}

func mapStreamKindToEmby(kind string) string {
	switch strings.ToLower(kind) {
	case "video":
		return "Video"
	case "audio":
		return "Audio"
	case "subtitle":
		return "Subtitle"
	default:
		return "Data"
	}
}

// --- Direct In-Process Zero-Copy MediaPlane Delegation (Zero 302 Redirects) ---

// GET/HEAD /emby/Videos/{itemId}/stream (and /stream.{ext}, /original, /original.{ext})
func (a *Adapter) handleVideoStream(w http.ResponseWriter, r *http.Request) {
	streamFile := r.PathValue("streamFile")
	isOriginal := streamFile == "original" || strings.HasPrefix(streamFile, "original.")
	if !isOriginal && streamFile != "stream" && !strings.HasPrefix(streamFile, "stream.") {
		writeEmbyError(w, http.StatusNotFound, "not found")
		return
	}
	if a.catalog == nil || a.mediaPlane == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "media service unavailable")
		return
	}

	principal, _ := principalFromContext(r.Context())
	itemID, err := idcodec.ParseFlexibleID(r.PathValue("itemId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid itemId")
		return
	}

	access := userAccessFromUser(principal.User)
	detail, err := a.catalog.GetDetailStatic(r.Context(), access, itemID)
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	q := r.URL.Query()
	assetID := selectAssetID(detail.Versions, queryParam(q, "MediaSourceId"))
	if assetID <= 0 {
		writeEmbyError(w, http.StatusNotFound, "no playable asset found")
		return
	}

	staticParam := strings.ToLower(strings.TrimSpace(queryParam(q, "Static")))
	wantVideoCodec := strings.TrimSpace(queryParam(q, "VideoCodec"))
	wantAudioCodec := strings.TrimSpace(queryParam(q, "AudioCodec"))
	wantBitrate := queryInt64(q, "MaxStreamingBitrate", 0)
	if wantBitrate <= 0 {
		wantBitrate = queryInt64(q, "VideoBitRate", 0)
	}
	needsProgressive := staticParam == "false" ||
		(!isOriginal && staticParam != "true" && (wantVideoCodec != "" || wantAudioCodec != "" || wantBitrate > 0))

	if !needsProgressive {
		// Direct in-process zero-copy delegation (NO HTTP 302 redirect).
		if err := a.mediaPlane.ServeDirect(r.Context(), w, r, assetID); err != nil {
			writeMediaPlaneError(w, err)
		}
		return
	}

	if !principal.User.AllowTranscode {
		writeEmbyError(w, http.StatusForbidden, "transcoding disallowed for user")
		return
	}

	container := ""
	if ext, ok := strings.CutPrefix(streamFile, "stream."); ok && ext != "" {
		container = strings.ToLower(strings.TrimSpace(ext))
	}
	if container == "" {
		container = strings.ToLower(strings.TrimSpace(queryParam(q, "Container")))
	}
	if container == "" {
		container = "mp4"
	}

	audioIdx := -1
	if p := queryIntPtr(q, "AudioStreamIndex"); p != nil && *p >= 0 {
		audioIdx = *p
	}

	vcodec := normalizeEmbyCodec(wantVideoCodec)
	if vcodec == "" {
		vcodec = "h264"
	}
	acodec := normalizeEmbyCodec(wantAudioCodec)
	if acodec == "" {
		acodec = "aac"
	}
	targetW := queryInt(q, "MaxWidth", 0)
	if targetW <= 0 {
		targetW = queryInt(q, "Width", 0)
	}
	targetH := queryInt(q, "MaxHeight", 0)
	if targetH <= 0 {
		targetH = queryInt(q, "Height", 0)
	}
	targetBitrate := wantBitrate
	if principal.User.MaxBitrateBPS > 0 && (targetBitrate <= 0 || principal.User.MaxBitrateBPS < targetBitrate) {
		targetBitrate = principal.User.MaxBitrateBPS
	}
	audioCh := queryInt(q, "MaxAudioChannels", 0)
	if audioCh <= 0 {
		audioCh = queryInt(q, "AudioChannels", 2)
	}
	profileHash := playback.EncodeProfileToken(playback.ProfileSpec{
		Label:            "prog",
		VideoCodec:       vcodec,
		AudioCodec:       acodec,
		TargetWidth:      targetW,
		TargetHeight:     targetH,
		VideoBitrateBPS:  targetBitrate,
		AudioChannels:    audioCh,
		TargetBitDepth:   8,
		SelectedAudioIdx: audioIdx,
		BurnSubtitleIdx:  -1,
	})

	startMS := ticksToMS(queryInt64(q, "StartTimeTicks", 0))
	claims := ticket.Claims{
		UserID:         principal.User.ID,
		SessionID:      principal.SessionID,
		AssetID:        assetID,
		PolicyVersion:  principal.User.PolicyVersion,
		AuthGen:        principal.User.AuthGen,
		AllowTranscode: true,
		MaxVideoWidth:  targetW,
		MaxVideoHeight: targetH,
		MaxBitrateBPS:  targetBitrate,
	}
	progReq := mediaplane.ProgressiveRequest{
		ProfileHash:   profileHash,
		AudioTrackIdx: audioIdx,
		StartMS:       startMS,
		Container:     container,
	}
	if err := a.mediaPlane.ServeProgressive(r.Context(), w, r, claims, assetID, progReq); err != nil {
		writeMediaPlaneError(w, err)
	}
}

// GET/HEAD /emby/Audio/{itemId}/stream, /stream.{ext}, /original, /original.{ext}, and /universal
func (a *Adapter) handleAudioStream(w http.ResponseWriter, r *http.Request) {
	streamFile := r.PathValue("streamFile")
	if streamFile != "stream" &&
		!strings.HasPrefix(streamFile, "stream.") &&
		streamFile != "original" &&
		!strings.HasPrefix(streamFile, "original.") &&
		streamFile != "universal" {
		writeEmbyError(w, http.StatusNotFound, "not found")
		return
	}
	if a.catalog == nil || a.mediaPlane == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "media service unavailable")
		return
	}

	principal, _ := principalFromContext(r.Context())
	itemID, err := idcodec.ParseFlexibleID(r.PathValue("itemId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid itemId")
		return
	}

	access := userAccessFromUser(principal.User)
	detail, err := a.catalog.GetDetailStatic(r.Context(), access, itemID)
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	assetID := selectAssetID(detail.Versions, queryParam(r.URL.Query(), "MediaSourceId"))
	if assetID <= 0 {
		writeEmbyError(w, http.StatusNotFound, "no playable asset found")
		return
	}

	if err := a.mediaPlane.ServeDirect(r.Context(), w, r, assetID); err != nil {
		writeMediaPlaneError(w, err)
	}
}

// GET/HEAD /emby/Videos/{itemId}/remux-ts/master.m3u8
func (a *Adapter) handleVideoRemuxTSMaster(w http.ResponseWriter, r *http.Request) {
	assetID, claims, hasClaims, status, msg := a.resolveEmbyRemuxTSAsset(r)
	if status != 0 {
		writeEmbyError(w, status, msg)
		return
	}
	ctx := r.Context()
	if hasClaims {
		ctx = mediaplane.WithTicketClaims(ctx, claims)
	}
	if err := a.mediaPlane.ServeRemuxTSMaster(ctx, w, r, assetID, r.URL.RawQuery); err != nil {
		writeMediaPlaneError(w, err)
	}
}

// GET/HEAD /emby/Videos/{itemId}/remux-ts/{track}/main.m3u8
func (a *Adapter) handleVideoRemuxTSPlaylist(w http.ResponseWriter, r *http.Request) {
	assetID, claims, hasClaims, status, msg := a.resolveEmbyRemuxTSAsset(r)
	if status != 0 {
		writeEmbyError(w, status, msg)
		return
	}
	ctx := r.Context()
	if hasClaims {
		ctx = mediaplane.WithTicketClaims(ctx, claims)
	}
	track := r.PathValue("track")
	if err := a.mediaPlane.ServeRemuxTSPlaylist(ctx, w, r, assetID, track, r.URL.RawQuery); err != nil {
		writeMediaPlaneError(w, err)
	}
}

// GET/HEAD /emby/Videos/{itemId}/remux-ts/{track}/seg/{segment}
func (a *Adapter) handleVideoRemuxTSSegment(w http.ResponseWriter, r *http.Request) {
	assetID, claims, hasClaims, status, msg := a.resolveEmbyRemuxTSAsset(r)
	if status != 0 {
		writeEmbyError(w, status, msg)
		return
	}
	ctx := r.Context()
	if hasClaims {
		ctx = mediaplane.WithTicketClaims(ctx, claims)
	}
	track := r.PathValue("track")
	segIdx, err := mediaplane.ParseTSSegmentIndex(r.PathValue("segment"))
	if err != nil {
		writeMediaPlaneError(w, err)
		return
	}
	if err := a.mediaPlane.ServeRemuxTSSegment(ctx, w, r, assetID, track, segIdx); err != nil {
		writeMediaPlaneError(w, err)
	}
}

func (a *Adapter) resolveEmbyRemuxTSAsset(r *http.Request) (int64, ticket.Claims, bool, int, string) {
	if a.catalog == nil || a.mediaPlane == nil || a.identity == nil {
		return 0, ticket.Claims{}, false, http.StatusServiceUnavailable, "media service unavailable"
	}
	itemID, err := idcodec.ParseFlexibleID(r.PathValue("itemId"))
	if err != nil {
		return 0, ticket.Claims{}, false, http.StatusBadRequest, "invalid itemId"
	}

	if ticket.ExtractQueryParam(r.URL.RawQuery, ticket.QueryParam) != "" {
		claims, err := a.mediaPlane.AuthorizeRequest(r)
		if err != nil {
			if errors.Is(err, mediaplane.ErrForbidden) {
				return 0, ticket.Claims{}, false, http.StatusForbidden, "ticket scope mismatch"
			}
			return 0, ticket.Claims{}, false, http.StatusUnauthorized, "invalid or expired ticket"
		}
		u, err := a.identity.GetUser(r.Context(), claims.UserID)
		if err != nil {
			return 0, ticket.Claims{}, false, http.StatusUnauthorized, "invalid ticket user"
		}
		if u.Disabled {
			return 0, ticket.Claims{}, false, http.StatusForbidden, "user account disabled"
		}
		if claims.PolicyVersion < u.PolicyVersion {
			return 0, ticket.Claims{}, false, http.StatusUnauthorized, "stale ticket policy"
		}
		detail, err := a.catalog.GetDetailStatic(r.Context(), userAccessFromUser(u), itemID)
		if err != nil {
			if errors.Is(err, catalog.ErrForbidden) {
				return 0, ticket.Claims{}, false, http.StatusForbidden, "access denied"
			}
			if errors.Is(err, catalog.ErrNotFound) {
				return 0, ticket.Claims{}, false, http.StatusNotFound, "item not found"
			}
			return 0, ticket.Claims{}, false, http.StatusInternalServerError, "catalog error"
		}
		if !detailContainsAsset(detail.Versions, claims.AssetID) {
			return 0, ticket.Claims{}, false, http.StatusForbidden, "asset does not belong to item"
		}
		if rawMSID := strings.TrimSpace(queryParam(r.URL.Query(), "MediaSourceId")); rawMSID != "" {
			if reqAssetID, parseErr := idcodec.ParseFlexibleID(rawMSID); parseErr == nil && reqAssetID > 0 && reqAssetID != claims.AssetID {
				return 0, ticket.Claims{}, false, http.StatusForbidden, "ticket asset mismatch"
			}
		}
		return claims.AssetID, claims, true, 0, ""
	}

	tok := extractEmbyToken(r)
	if tok == "" {
		return 0, ticket.Claims{}, false, http.StatusUnauthorized, "missing authentication token"
	}
	p, err := a.identity.ResolveToken(r.Context(), tok)
	if err != nil {
		if errors.Is(err, identity.ErrDisabled) {
			return 0, ticket.Claims{}, false, http.StatusForbidden, "user account disabled"
		}
		return 0, ticket.Claims{}, false, http.StatusUnauthorized, "invalid or expired token"
	}
	detail, err := a.catalog.GetDetailStatic(r.Context(), userAccessFromUser(p.User), itemID)
	if err != nil {
		if errors.Is(err, catalog.ErrForbidden) {
			return 0, ticket.Claims{}, false, http.StatusForbidden, "access denied"
		}
		if errors.Is(err, catalog.ErrNotFound) {
			return 0, ticket.Claims{}, false, http.StatusNotFound, "item not found"
		}
		return 0, ticket.Claims{}, false, http.StatusInternalServerError, "catalog error"
	}
	assetID := selectAssetID(detail.Versions, queryParam(r.URL.Query(), "MediaSourceId"))
	if assetID <= 0 {
		return 0, ticket.Claims{}, false, http.StatusNotFound, "no playable asset found"
	}
	return assetID, ticket.Claims{}, false, 0, ""
}

func detailContainsAsset(versions []catalog.MediaVersion, assetID int64) bool {
	if assetID <= 0 {
		return false
	}
	for _, v := range versions {
		for _, a := range v.Assets {
			if a.ID == assetID {
				return true
			}
		}
	}
	return false
}

// DELETE /emby/Videos/ActiveEncodings
func (a *Adapter) handleDeleteActiveEncodings(w http.ResponseWriter, r *http.Request) {
	principal, ok := principalFromContext(r.Context())
	if !ok {
		writeEmbyError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	q := r.URL.Query()
	targetSessionID := principal.SessionID

	if rawPlaySessionID := strings.TrimSpace(queryParam(q, "PlaySessionId")); rawPlaySessionID != "" {
		if parsedID, err := idcodec.ParseFlexibleID(rawPlaySessionID); err == nil && parsedID > 0 {
			if !a.canControlSession(principal, parsedID) {
				writeEmbyError(w, http.StatusForbidden, "cannot cancel another user's encoding session")
				return
			}
			targetSessionID = parsedID
		}
	} else if rawDeviceID := strings.TrimSpace(queryParam(q, "DeviceId")); rawDeviceID != "" && !strings.EqualFold(rawDeviceID, principal.DeviceID) {
		now := a.now().UTC()
		var matchedOwn int64
		var matchedOther int64
		a.remoteMu.RLock()
		for sid, rc := range a.remoteCaps {
			if a.isRemoteCapExpired(rc, now) {
				continue
			}
			if !strings.EqualFold(rc.DeviceID, rawDeviceID) {
				continue
			}
			if rc.UserID == principal.User.ID || principal.User.IsAdmin() {
				matchedOwn = sid
				break
			}
			matchedOther = sid
		}
		a.remoteMu.RUnlock()

		if matchedOwn > 0 {
			targetSessionID = matchedOwn
		} else if matchedOther > 0 {
			writeEmbyError(w, http.StatusForbidden, "cannot cancel another user's encoding session")
			return
		}
	}

	if a.releaseSession != nil && targetSessionID > 0 {
		a.releaseSession(targetSessionID)
	}
	w.WriteHeader(http.StatusNoContent)
}

// GET/HEAD /emby/Items/{itemId}/Images/{imageType}
func (a *Adapter) handleItemImage(w http.ResponseWriter, r *http.Request) {
	if a.catalog == nil || a.mediaPlane == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "media service unavailable")
		return
	}

	itemID, err := idcodec.ParseFlexibleID(r.PathValue("itemId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid itemId")
		return
	}

	imageType := strings.ToLower(strings.TrimSpace(r.PathValue("imageType")))
	extractBlobKey := func(sum catalog.ItemSummary) (string, bool) {
		switch imageType {
		case "primary", "thumb", "logo", "banner", "box", "disc":
			return sum.PosterBlobKey, true
		case "backdrop", "art":
			return sum.BackdropBlobKey, true
		default:
			return "", false
		}
	}

	if tok := extractEmbyToken(r); tok != "" {
		if a.identity == nil {
			writeEmbyError(w, http.StatusServiceUnavailable, "identity service unavailable")
			return
		}
		p, err := a.identity.ResolveToken(r.Context(), tok)
		if err != nil {
			if errors.Is(err, identity.ErrDisabled) {
				writeEmbyError(w, http.StatusForbidden, "user account disabled")
				return
			}
			writeEmbyError(w, http.StatusUnauthorized, "invalid or expired token")
			return
		}
		access := userAccessFromUser(p.User)
		summary, err := a.resolveItemSummary(r.Context(), access, itemID)
		if err != nil {
			if errors.Is(err, catalog.ErrNotFound) {
				if entity, entErr := a.catalog.GetEntity(r.Context(), itemID); entErr == nil {
					if imageType != "primary" && imageType != "thumb" {
						writeEmbyError(w, http.StatusNotFound, "unsupported image type")
						return
					}
					if entity.ImageBlobKey == "" {
						writeEmbyError(w, http.StatusNotFound, "image not found")
						return
					}
					if err := a.mediaPlane.ServeImage(r.Context(), w, r, parseImageRequest(r, entity.ImageBlobKey)); err != nil {
						writeMediaPlaneError(w, err)
					}
					return
				}
			}
			writeCatalogError(w, err)
			return
		}
		blobKey, supported := extractBlobKey(summary)
		if !supported {
			writeEmbyError(w, http.StatusNotFound, "unsupported image type")
			return
		}
		if blobKey == "" {
			writeEmbyError(w, http.StatusNotFound, "image not found")
			return
		}
		if err := a.mediaPlane.ServeImage(r.Context(), w, r, parseImageRequest(r, blobKey)); err != nil {
			writeMediaPlaneError(w, err)
		}
		return
	}

	if ticket.ExtractQueryParam(r.URL.RawQuery, ticket.QueryParam) == "" {
		writeEmbyError(w, http.StatusUnauthorized, "missing authentication token")
		return
	}
	if a.identity == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "identity service unavailable")
		return
	}

	// Fast-reject malformed, unknown-epoch, and expired b1 tickets BEFORE any
	// catalog or identity lookup to prevent pre-auth DB lookup amplification.
	if !a.precheckBlobTicket(r) {
		writeEmbyError(w, http.StatusUnauthorized, "invalid or expired ticket")
		return
	}

	// Resolve target blobKey from catalog index (UserID=0 avoids user hydration)
	// and verify the object-bound HMAC + revocation cache BEFORE any identity DB lookup.
	var (
		summary     catalog.ItemSummary
		blobKey     string
		supported   bool
		isEntityImg bool
	)
	summary, err = a.resolveItemSummary(r.Context(), catalog.UserAccess{AllLibraries: true}, itemID)
	if err != nil {
		if errors.Is(err, catalog.ErrNotFound) {
			if entity, entErr := a.catalog.GetEntity(r.Context(), itemID); entErr == nil && (imageType == "primary" || imageType == "thumb") && entity.ImageBlobKey != "" {
				blobKey = entity.ImageBlobKey
				supported = true
				isEntityImg = true
			}
		}
		if !isEntityImg {
			writeEmbyError(w, http.StatusUnauthorized, "invalid or expired ticket")
			return
		}
	} else {
		blobKey, supported = extractBlobKey(summary)
	}
	if !supported || blobKey == "" {
		writeEmbyError(w, http.StatusUnauthorized, "invalid or expired ticket")
		return
	}

	claims, err := a.mediaPlane.AuthorizeBlobRequest(r, blobKey)
	if err != nil {
		if errors.Is(err, mediaplane.ErrForbidden) {
			writeEmbyError(w, http.StatusForbidden, "ticket scope mismatch")
			return
		}
		writeEmbyError(w, http.StatusUnauthorized, "invalid or expired ticket")
		return
	}

	u, err := a.identity.GetUser(r.Context(), claims.UserID)
	if err != nil {
		writeEmbyError(w, http.StatusUnauthorized, "invalid ticket user")
		return
	}
	if u.Disabled {
		writeEmbyError(w, http.StatusForbidden, "user account disabled")
		return
	}
	if claims.PolicyVersion < u.PolicyVersion {
		writeEmbyError(w, http.StatusUnauthorized, "stale ticket policy")
		return
	}
	if !isEntityImg && !userAccessFromUser(u).AllowsItem(&summary) {
		writeEmbyError(w, http.StatusForbidden, "forbidden")
		return
	}

	// Direct in-process image/blob delivery via unified mediaplane imaging (NO HTTP 302 redirect).
	if err := a.mediaPlane.ServeImage(r.Context(), w, r, parseImageRequest(r, blobKey)); err != nil {
		writeMediaPlaneError(w, err)
	}
}

func (a *Adapter) resolveItemSummary(ctx context.Context, access catalog.UserAccess, itemID int64) (catalog.ItemSummary, error) {
	summary, err := a.catalog.GetItemSummary(ctx, access, itemID)
	if err == nil {
		return summary, nil
	}
	if errors.Is(err, catalog.ErrForbidden) {
		return catalog.ItemSummary{}, err
	}
	detail, detErr := a.catalog.GetDetailStatic(ctx, access, itemID)
	if detErr != nil {
		return catalog.ItemSummary{}, detErr
	}
	return detail.ItemSummary, nil
}

// GET/HEAD /emby/Items/{itemId}/Download and /emby/Items/{itemId}/File
func (a *Adapter) handleItemDownload(w http.ResponseWriter, r *http.Request) {
	if a.catalog == nil || a.mediaPlane == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "media service unavailable")
		return
	}

	principal, _ := principalFromContext(r.Context())
	if !principal.User.AllowDownload {
		writeEmbyError(w, http.StatusForbidden, "content downloading is disabled for this user")
		return
	}

	itemID, err := idcodec.ParseFlexibleID(r.PathValue("itemId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid itemId")
		return
	}

	detail, err := a.catalog.GetDetailStatic(r.Context(), userAccessFromUser(principal.User), itemID)
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	asset, ok := selectAsset(detail.Versions, queryParam(r.URL.Query(), "MediaSourceId"))
	if !ok || asset.ID <= 0 {
		writeEmbyError(w, http.StatusNotFound, "no downloadable asset found")
		return
	}

	filename := strings.TrimSpace(path.Base(strings.ReplaceAll(asset.RelPath, "\\", "/")))
	if filename == "" || filename == "." || filename == "/" {
		ext := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(asset.Container)), ".")
		if ext == "" {
			ext = "bin"
		}
		filename = fmt.Sprintf("item-%d.%s", itemID, ext)
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))

	if err := a.mediaPlane.ServeDirect(r.Context(), w, r, asset.ID); err != nil {
		w.Header().Del("Content-Disposition")
		writeMediaPlaneError(w, err)
	}
}

// GET/HEAD /emby/Videos/{itemId}/Trickplay/{width}/{index}.bif
// GET/HEAD /emby/Videos/{itemId}/Trickplay.bif
// GET/HEAD /emby/Videos/{itemId}/index.bif
// GET/HEAD /emby/Items/{itemId}/Trickplay.bif
func (a *Adapter) handleTrickplayBIF(w http.ResponseWriter, r *http.Request) {
	if a.catalog == nil || a.mediaPlane == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "media service unavailable")
		return
	}

	if rawWidth := strings.TrimSpace(r.PathValue("width")); rawWidth != "" {
		wVal, err := strconv.Atoi(rawWidth)
		if err != nil || wVal <= 0 {
			writeEmbyError(w, http.StatusBadRequest, "invalid trickplay width")
			return
		}
	}
	if bifFile := strings.ToLower(strings.TrimSpace(r.PathValue("bifFile"))); bifFile != "" {
		if !strings.HasSuffix(bifFile, ".bif") {
			writeEmbyError(w, http.StatusNotFound, "not found")
			return
		}
	}

	itemID, err := idcodec.ParseFlexibleID(r.PathValue("itemId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid itemId")
		return
	}

	var assetID int64
	if tok := extractEmbyToken(r); tok != "" {
		if a.identity == nil {
			writeEmbyError(w, http.StatusServiceUnavailable, "identity service unavailable")
			return
		}
		p, err := a.identity.ResolveToken(r.Context(), tok)
		if err != nil {
			if errors.Is(err, identity.ErrDisabled) {
				writeEmbyError(w, http.StatusForbidden, "user account disabled")
				return
			}
			writeEmbyError(w, http.StatusUnauthorized, "invalid or expired token")
			return
		}
		detail, err := a.catalog.GetDetailStatic(r.Context(), userAccessFromUser(p.User), itemID)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		assetID = selectAssetID(detail.Versions, queryParam(r.URL.Query(), "MediaSourceId"))
	} else if ticket.ExtractQueryParam(r.URL.RawQuery, ticket.QueryParam) != "" {
		if a.identity == nil {
			writeEmbyError(w, http.StatusServiceUnavailable, "identity service unavailable")
			return
		}
		claims, err := a.mediaPlane.AuthorizeRequest(r)
		if err != nil {
			if errors.Is(err, mediaplane.ErrForbidden) {
				writeEmbyError(w, http.StatusForbidden, "ticket scope mismatch")
				return
			}
			writeEmbyError(w, http.StatusUnauthorized, "invalid or expired ticket")
			return
		}
		if claims.UserID <= 0 {
			writeEmbyError(w, http.StatusUnauthorized, "invalid ticket user")
			return
		}
		u, err := a.identity.GetUser(r.Context(), claims.UserID)
		if err != nil {
			writeEmbyError(w, http.StatusUnauthorized, "invalid ticket user")
			return
		}
		if u.Disabled {
			writeEmbyError(w, http.StatusForbidden, "user account disabled")
			return
		}
		if claims.PolicyVersion > 0 && claims.PolicyVersion < u.PolicyVersion {
			writeEmbyError(w, http.StatusUnauthorized, "stale ticket policy")
			return
		}
		access := userAccessFromUser(u)
		detail, err := a.catalog.GetDetailStatic(r.Context(), access, itemID)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		if claims.AssetID > 0 {
			if !assetBelongsToVersions(detail.Versions, claims.AssetID) {
				writeEmbyError(w, http.StatusForbidden, "ticket asset does not belong to item")
				return
			}
			assetID = claims.AssetID
		} else {
			assetID = selectAssetID(detail.Versions, queryParam(r.URL.Query(), "MediaSourceId"))
		}
	} else {
		writeEmbyError(w, http.StatusUnauthorized, "missing authentication token")
		return
	}

	if assetID <= 0 {
		writeEmbyError(w, http.StatusNotFound, "no playable asset found")
		return
	}

	if err := a.mediaPlane.ServeTrickplayBIF(r.Context(), w, r, assetID); err != nil {
		writeMediaPlaneError(w, err)
	}
}

func assetBelongsToVersions(versions []catalog.MediaVersion, assetID int64) bool {
	for _, v := range versions {
		for _, asset := range v.Assets {
			if asset.ID == assetID {
				return true
			}
		}
	}
	return false
}

func selectAsset(versions []catalog.MediaVersion, rawMediaSourceID string) (catalog.MediaAsset, bool) {
	var wantID int64
	if strings.TrimSpace(rawMediaSourceID) != "" {
		if id, err := idcodec.ParseFlexibleID(rawMediaSourceID); err == nil {
			wantID = id
		}
	}
	var fallback catalog.MediaAsset
	var hasFallback bool
	for _, v := range versions {
		for _, asset := range v.Assets {
			if wantID > 0 && asset.ID == wantID {
				return asset, true
			}
			if !hasFallback || v.IsDefault {
				fallback = asset
				hasFallback = true
			}
		}
	}
	return fallback, hasFallback
}

func selectAssetID(versions []catalog.MediaVersion, rawMediaSourceID string) int64 {
	asset, ok := selectAsset(versions, rawMediaSourceID)
	if !ok {
		return 0
	}
	return asset.ID
}

func writeMediaPlaneError(w http.ResponseWriter, err error) {
	if err == nil || errors.Is(err, context.Canceled) {
		return
	}
	switch {
	case errors.Is(err, mediaplane.ErrUnauthorized), errors.Is(err, mediaplane.ErrTicketRevoked):
		writeEmbyError(w, http.StatusUnauthorized, "unauthorized")
	case errors.Is(err, mediaplane.ErrForbidden):
		writeEmbyError(w, http.StatusForbidden, "forbidden")
	case errors.Is(err, mediaplane.ErrAssetNotFound), errors.Is(err, mediaplane.ErrBlobNotFound), errors.Is(err, mediaplane.ErrTrackNotFound), errors.Is(err, mediaplane.ErrInvalidSegment):
		writeEmbyError(w, http.StatusNotFound, "not found")
	case errors.Is(err, mediaplane.ErrInvalidRequest):
		writeEmbyError(w, http.StatusBadRequest, "invalid request")
	case errors.Is(err, mediaplane.ErrPoolExhausted), errors.Is(err, mediaplane.ErrNoTranscoder):
		w.Header().Set("Retry-After", "2")
		writeEmbyError(w, http.StatusServiceUnavailable, "transcode service unavailable")
	default:
		writeEmbyError(w, http.StatusInternalServerError, "media delivery error")
	}
}
