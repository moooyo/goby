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
	"github.com/moooyo/goby/internal/core/collections"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
)

// GET/POST /emby/Items/{itemId}/PlaybackInfo
func (a *Adapter) handlePlaybackInfo(w http.ResponseWriter, r *http.Request) {
	if a.catalog == nil || a.mediaPlane == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "playback services unavailable")
		return
	}
	itemID, ok := parsePathID(w, r, "itemId", "itemId")
	if !ok {
		return
	}

	var req playbackInfoRequest
	if err := decodeEmbyJSON(w, r, &req, true); err != nil {
		writeEmbyDecodeError(w, err, "invalid PlaybackInfo JSON body")
		return
	}

	// Merge query parameters (Emby clients pass fields in either query or body).
	q := r.URL.Query()
	req.UserID = firstNonEmpty(req.UserID, queryParam(q, "UserId"))
	req.MediaSourceID = firstNonEmpty(req.MediaSourceID, queryParam(q, "MediaSourceId"))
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
	if req.IsPlayback == nil {
		req.IsPlayback = queryBoolPtr(q, "IsPlayback")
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

	principal, _ := principalFromContext(r.Context())
	_, access, ok := a.resolveAccess(w, r, req.UserID)
	if !ok {
		return
	}

	var requestedAssetID int64
	if req.MediaSourceID != "" {
		if parsed, err := ParseFlexibleID(req.MediaSourceID); err == nil {
			requestedAssetID = parsed
		}
	}

	clientCap := translateDeviceProfile(req.DeviceProfile, req)
	allowTranscode := principal.User.AllowTranscode
	if req.EnableTranscoding != nil && !*req.EnableTranscoding {
		allowTranscode = false
	}
	startMS := ticksToMS(req.StartTimeTicks)

	isProbeOnly := (req.IsPlayback != nil && !*req.IsPlayback) || (r.Method == http.MethodGet && req.IsPlayback == nil)
	var (
		playbackID    int64
		renegotiate   bool
		staleProbeIDs []int64
		err           error
	)
	if !isProbeOnly && a.playstate != nil && principal.User.MaxActiveSessions > 0 && principal.SessionID > 0 {
		now := a.now().UTC()
		var activeMatch playstate.ActiveStream
		for _, st := range a.playstate.ActiveStreamsForUser(principal.User.ID, now) {
			if st.SessionID != principal.SessionID || st.PlaybackID <= 0 {
				continue
			}
			if st.State == playstate.PlaybackStatePlanned {
				staleProbeIDs = append(staleProbeIDs, st.PlaybackID)
				continue
			}
			if st.ItemID == itemID && (activeMatch.PlaybackID == 0 || st.UpdatedAt >= activeMatch.UpdatedAt) {
				activeMatch = st
			}
		}
		if activeMatch.PlaybackID > 0 {
			playbackID = activeMatch.PlaybackID
			renegotiate = true
		}
	}
	if playbackID == 0 {
		playbackID, err = playstate.NewPlaybackID()
	}
	if err != nil || (!isProbeOnly && a.playstate == nil && principal.User.MaxActiveSessions > 0) {
		writeEmbyError(w, http.StatusServiceUnavailable, "cannot reserve playback")
		return
	}
	planCtx := r.Context()
	if isProbeOnly {
		planCtx = mediaplane.WithColdOriginDenied(planCtx)
	}
	planned, err := a.playbackFacade.PlanAllSources(planCtx, playback.AllSourcesRequest{
		PlaybackID:           playbackID,
		SkipConcurrencyCheck: isProbeOnly || a.playstate != nil,
		ProbeOnly:            isProbeOnly,
		Protocol:             "emby",
		Principal:            principal,
		Access:               access,
		ItemID:               itemID,
		RequestedAssetID:     requestedAssetID,
		Client:               clientCap,
		PreferredAudioIdx:    req.AudioStreamIndex,
		PreferredSubIdx:      req.SubtitleStreamIndex,
		AllowTranscode:       &allowTranscode,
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

	if !isProbeOnly && len(planned.Sources) > 0 {
		// Release superseded unpresented PlaybackInfo probes for the same auth
		// session before admitting the new reservation so detail-page browsing or
		// track-dropdown re-probes never trigger spurious 429 concurrency errors.
		if !renegotiate && a.playstate != nil {
			for _, oldID := range staleProbeIDs {
				a.playstate.ReleasePlayback(r.Context(), oldID)
			}
		}
		src := planned.Sources[0]
		_, err = a.playbackFacade.AdmitPlayback(r.Context(), playback.AdmitPlaybackRequest{
			Principal:         principal,
			PlaybackID:        playbackID,
			Renegotiate:       renegotiate,
			ItemID:            itemID,
			AssetID:           src.Asset.ID,
			Tier:              string(src.Plan.Tier),
			LogicalDurationMS: src.Asset.DurationMS,
			PositionMS:        startMS,
		})
		if errors.Is(err, playstate.ErrConcurrencyLimit) {
			w.Header().Set("Retry-After", "5")
			writeEmbyError(w, http.StatusTooManyRequests, "maximum concurrent playback sessions reached")
			return
		}
		if err != nil {
			writeEmbyError(w, http.StatusServiceUnavailable, "cannot reserve playback")
			return
		}
	}

	var subProfiles []embySubtitleProfile
	if req.DeviceProfile != nil {
		subProfiles = req.DeviceProfile.SubtitleProfiles
	}
	var signSub func(itemID, assetID int64, streamIndex int32) string
	if !isProbeOnly {
		signSub = func(itemID, assetID int64, streamIndex int32) string {
			return a.mintSubtitleTicket(principal, itemID, assetID, streamIndex)
		}
	}

	mediaSources := make([]mediaSourceDto, 0, len(planned.Sources))
	for _, src := range planned.Sources {
		assetToken := src.Ticket
		if isProbeOnly {
			assetToken = ""
		}
		mediaSources = append(mediaSources, buildPlannedMediaSource(planned.Detail.ID, src.VersionLabel, src.Asset, src.Plan, subProfiles, assetToken, signSub, startMS))
	}

	writeJSON(w, http.StatusOK, playbackInfoResponse{
		MediaSources:  mediaSources,
		PlaySessionID: EncodeHex32(playbackID),
	})
}

func buildPlannedMediaSource(
	itemID int64,
	label string,
	asset catalog.MediaAsset,
	plan playback.MediaPlan,
	subProfiles []embySubtitleProfile,
	assetToken string,
	signSub func(itemID, assetID int64, streamIndex int32) string,
	startMS int64,
) mediaSourceDto {
	ms := mediaSourceDto{
		Protocol:     "File",
		ID:           EncodeHex32(asset.ID),
		Path:         asset.RelPath,
		Type:         "Default",
		Container:    asset.Container,
		Size:         asset.FileSize,
		Name:         label,
		RunTimeTicks: msToTicks(asset.DurationMS),
		Bitrate:      asset.BitrateBPS,
		MediaStreams: buildEmbyMediaStreams(itemID, asset.ID, asset.Container, asset.Streams, &plan, subProfiles, signSub),
	}
	if plan.SelectedAudioIdx >= 0 {
		idx := plan.SelectedAudioIdx
		ms.DefaultAudioStreamIdx = &idx
	}
	if plan.SelectedSubIdx >= 0 {
		idx := plan.SelectedSubIdx
		ms.DefaultSubStreamIdx = &idx
	}

	streamURL := ""
	if assetToken != "" {
		streamURL = mediaplane.BuildStreamURL(asset.ID, plan, assetToken, startMS)
	}
	if plan.Tier == playback.TierDirectPlay {
		ms.SupportsDirectPlay = true
		ms.SupportsDirectStream = true
		ms.DirectStreamURL = streamURL
		return ms
	}

	ms.SupportsTranscoding = true
	ms.TranscodingSubProtocol = "hls"
	ms.TranscodingContainer = "mp4"
	ms.TranscodingURL = streamURL
	switch plan.Tier {
	case playback.TierCMAFRemux:
		ms.SupportsDirectStream = true
		ms.DirectStreamURL = streamURL
	case playback.TierDemuxedHybrid:
		ms.SupportsDirectStream = true
	}
	return ms
}

func buildEmbyMediaStreams(
	itemID, assetID int64,
	container string,
	streams []catalog.MediaStream,
	plan *playback.MediaPlan,
	subProfiles []embySubtitleProfile,
	signSub func(itemID, assetID int64, streamIndex int32) string,
) []mediaStreamDto {
	out := make([]mediaStreamDto, 0, len(streams))
	itemHex := EncodeHex32(itemID)
	assetHex := EncodeHex32(assetID)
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
				if signSub != nil {
					if tok := signSub(itemID, assetID, st.StreamIndex); tok != "" {
						deliveryURL += "?" + ticket.QueryParam + "=" + url.QueryEscape(tok)
					}
				}
				dto.DeliveryURL = deliveryURL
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
	a.serveDirectStream(w, r, false)
}

// GET/HEAD /emby/Audio/{itemId}/stream, /stream.{ext}, /original, /original.{ext}, and /universal
func (a *Adapter) handleAudioStream(w http.ResponseWriter, r *http.Request) {
	a.serveDirectStream(w, r, true)
}

func (a *Adapter) serveDirectStream(w http.ResponseWriter, r *http.Request, isAudio bool) {
	streamFile := r.PathValue("streamFile")
	isOriginal := streamFile == "original" || strings.HasPrefix(streamFile, "original.")
	validFile := isOriginal || streamFile == "stream" || strings.HasPrefix(streamFile, "stream.") || (isAudio && streamFile == "universal")
	if !validFile {
		writeEmbyError(w, http.StatusNotFound, "not found")
		return
	}
	if a.catalog == nil || a.mediaPlane == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "media service unavailable")
		return
	}

	itemID, ok := parsePathID(w, r, "itemId", "itemId")
	if !ok {
		return
	}
	principal, access, _ := a.principalAndAccess(r.Context())
	q := r.URL.Query()
	asset, err := a.deliveryAsset(r.Context(), access, itemID, queryParam(q, "MediaSourceId"), 0)
	if err != nil {
		writeCatalogError(w, err)
		return
	}
	if asset.ID <= 0 {
		writeEmbyError(w, http.StatusNotFound, "no playable asset found")
		return
	}

	staticParam := strings.TrimSpace(queryParam(q, "Static"))
	needsTranscode := strings.EqualFold(staticParam, "false")
	if !isAudio && !needsTranscode && !isOriginal && !strings.EqualFold(staticParam, "true") {
		needsTranscode = strings.TrimSpace(queryParam(q, "VideoCodec")) != "" ||
			strings.TrimSpace(queryParam(q, "AudioCodec")) != "" ||
			queryInt64(q, "MaxStreamingBitrate", 0) > 0 ||
			queryInt64(q, "VideoBitRate", 0) > 0
	}
	if needsTranscode {
		writeEmbyError(w, http.StatusNotImplemented, "progressive transcoding is unsupported; use HLS transcoding")
		return
	}
	if principal.User.MaxBitrateBPS > 0 && asset.BitrateBPS > principal.User.MaxBitrateBPS && !principal.User.AllowDownload {
		writeEmbyError(w, http.StatusForbidden, "asset bitrate exceeds user maximum streaming bitrate")
		return
	}

	if principal.User.MaxActiveSessions > 0 {
		if a.playstate == nil {
			writeEmbyError(w, http.StatusServiceUnavailable, "cannot reserve playback")
			return
		}
		var playSessionID int64
		if rawPSID := strings.TrimSpace(queryParam(q, "PlaySessionId")); rawPSID != "" {
			if parsed, _, ok := parseOrDerivePlaySessionID(rawPSID, principal.User.ID, principal.SessionID); ok && parsed > 0 {
				playSessionID = parsed
			}
		}
		now := a.now().UTC()
		hasSlot := false
		for _, st := range a.playstate.ActiveStreamsForUser(principal.User.ID, now) {
			if principal.SessionID > 0 {
				if st.SessionID == principal.SessionID && st.ItemID == itemID {
					hasSlot = true
					break
				}
			} else if playSessionID > 0 && st.PlaybackID == playSessionID && st.ItemID == itemID {
				hasSlot = true
				break
			}
		}
		if !hasSlot {
			ephemeralID, idErr := playstate.NewPlaybackID()
			if idErr != nil {
				writeEmbyError(w, http.StatusServiceUnavailable, "cannot reserve playback")
				return
			}
			_, admitErr := a.playbackFacade.AdmitPlayback(r.Context(), playback.AdmitPlaybackRequest{
				Principal:  principal,
				PlaybackID: ephemeralID,
				ItemID:     itemID,
				AssetID:    asset.ID,
				Tier:       string(playback.TierDirectPlay),
			})
			if errors.Is(admitErr, playstate.ErrConcurrencyLimit) {
				w.Header().Set("Retry-After", "5")
				writeEmbyError(w, http.StatusTooManyRequests, "maximum concurrent playback sessions reached")
				return
			}
			if admitErr != nil {
				writeEmbyError(w, http.StatusServiceUnavailable, "cannot reserve playback")
				return
			}
			defer a.playstate.ReleasePlayback(context.WithoutCancel(r.Context()), ephemeralID)
		}
	}

	a.admitAndServeDirect(w, r, principal, asset.ID, "")
}

func (a *Adapter) admitAndServeDirect(w http.ResponseWriter, r *http.Request, principal identity.Principal, assetID int64, contentDisposition string) {
	tw, release, err := a.mediaPlane.AdmitMediaHTTP(w, r, principal.User.ID, principal.SessionID)
	if err != nil {
		writeMediaPlaneError(w, err)
		return
	}
	defer release()

	if contentDisposition != "" {
		w.Header().Set("Content-Disposition", contentDisposition)
	}
	serveErr := a.mediaPlane.ServeDirect(r.Context(), tw, r, assetID)
	if serveErr != nil {
		if contentDisposition != "" {
			w.Header().Del("Content-Disposition")
		}
		writeMediaPlaneError(tw, serveErr)
		return
	}
	if contentDisposition == "" && a.diagnostics != nil && r.Method == http.MethodGet && r.Context().Err() == nil {
		a.diagnostics.Observe(principal.SessionID, 0, assetID, "file", "", false)
	}
}

// DELETE /emby/Videos/ActiveEncodings
func (a *Adapter) handleDeleteActiveEncodings(w http.ResponseWriter, r *http.Request) {
	principal, ok := principalFromContext(r.Context())
	if !ok {
		writeEmbyError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	rawPlaySessionID := strings.TrimSpace(rawQueryParamCI(r.URL.RawQuery, "PlaySessionId"))
	if rawPlaySessionID == "" {
		if a.playstate != nil {
			now := a.now().UTC()
			for _, st := range a.playstate.ActiveStreamsForUser(principal.User.ID, now) {
				if st.PlaybackID > 0 && (principal.SessionID <= 0 || st.SessionID == principal.SessionID) {
					a.playbackFacade.ReleasePlaybackSession(st.PlaybackID)
				}
			}
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}

	parsedID, derived, parsedOK := parseOrDerivePlaySessionID(rawPlaySessionID, principal.User.ID, principal.SessionID)
	if !parsedOK || parsedID <= 0 {
		writeEmbyError(w, http.StatusBadRequest, "invalid PlaySessionId")
		return
	}
	allowed := principal.User.IsAdmin() || derived || parsedID == principal.SessionID
	if !allowed && a.playstate != nil {
		if stream, exists := a.playstate.GetPlaybackInstance(parsedID, a.now().UTC()); exists && stream.UserID == principal.User.ID {
			allowed = true
		}
	}
	if !allowed {
		writeEmbyError(w, http.StatusForbidden, "cannot cancel another user's encoding session")
		return
	}

	a.playbackFacade.ReleasePlaybackSession(parsedID)
	w.WriteHeader(http.StatusNoContent)
}

func extractItemImageBlobKey(sum catalog.ItemSummary, imageType string) (string, bool) {
	switch imageType {
	case "primary", "thumb", "logo", "banner", "box", "disc":
		return sum.PosterBlobKey, true
	case "backdrop", "art":
		return sum.BackdropBlobKey, true
	default:
		return "", false
	}
}

func (a *Adapter) resolveImageTarget(ctx context.Context, access catalog.UserAccess, rawItemID, imageType string) (blobKey string, supported bool, err error) {
	if entityID, isEntity := DecodeEntityID(rawItemID); isEntity {
		entity, entErr := a.catalog.GetEntity(ctx, access, entityID)
		if entErr != nil {
			return "", false, entErr
		}
		return entity.ImageBlobKey, imageType == "primary" || imageType == "thumb", nil
	}
	itemID, parseErr := ParseFlexibleID(rawItemID)
	if parseErr != nil {
		return "", false, parseErr
	}
	summary, sumErr := a.resolveItemSummary(ctx, access, itemID)
	if sumErr != nil {
		return "", false, sumErr
	}
	blobKey, supported = extractItemImageBlobKey(summary, imageType)
	return blobKey, supported, nil
}

// GET/HEAD /emby/Items/{itemId}/Images/{imageType}
func (a *Adapter) handleItemImage(w http.ResponseWriter, r *http.Request) {
	if a.mediaPlane == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "media service unavailable")
		return
	}
	rawItemID := strings.TrimSpace(r.PathValue("itemId"))
	imageType := strings.ToLower(strings.TrimSpace(r.PathValue("imageType")))
	if colID, isCol := decodeEmbyCollectionID(rawItemID); isCol {
		if a.collections == nil {
			writeEmbyError(w, http.StatusNotFound, "collection not found")
			return
		}
		authRes, ok := a.authorizeEmbyMediaRequest(w, r, embyMediaAuthOptions{
			AllowBlobTicket: true,
			ExpectedAssetID: colID,
		})
		if !ok {
			return
		}
		if imageType != "primary" && imageType != "thumb" {
			writeEmbyError(w, http.StatusNotFound, "unsupported image type")
			return
		}
		detail, err := a.collections.Get(r.Context(), collections.Actor{
			UserID:  authRes.Access.UserID,
			IsAdmin: authRes.Access.AllLibraries,
		}, colID)
		if err != nil {
			writeEmbyCollectionsError(w, err)
			return
		}
		blobKey := detail.Collection.PosterBlobKey
		if blobKey == "" {
			writeEmbyError(w, http.StatusNotFound, "image not found")
			return
		}
		if authRes.SuppliedBlobKey != "" && blobKey != authRes.SuppliedBlobKey {
			writeEmbyError(w, http.StatusForbidden, "ticket scope mismatch")
			return
		}
		if err := a.mediaPlane.ServeImage(r.Context(), w, r, parseImageRequest(r, blobKey)); err != nil {
			writeMediaPlaneError(w, err)
		}
		return
	}

	if a.catalog == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "media service unavailable")
		return
	}
	var expectedID int64
	isLib := false
	if entID, isEnt := DecodeEntityID(rawItemID); isEnt {
		expectedID = entID
	} else if libID, okLib := DecodeLibraryID(rawItemID); okLib {
		expectedID = libID
		isLib = true
	} else {
		itemID, ok := parsePathID(w, r, "itemId", "itemId")
		if !ok {
			return
		}
		expectedID = itemID
	}

	authRes, ok := a.authorizeEmbyMediaRequest(w, r, embyMediaAuthOptions{
		AllowBlobTicket: true,
		ExpectedAssetID: expectedID,
	})
	if !ok {
		return
	}
	if isLib {
		writeEmbyError(w, http.StatusNotFound, "image not found")
		return
	}

	blobKey, supported, err := a.resolveImageTarget(r.Context(), authRes.Access, rawItemID, imageType)
	if err != nil {
		writeCatalogError(w, err)
		return
	}
	if !supported {
		writeEmbyError(w, http.StatusNotFound, "unsupported image type")
		return
	}
	if blobKey == "" {
		writeEmbyError(w, http.StatusNotFound, "image not found")
		return
	}
	if authRes.SuppliedBlobKey != "" && blobKey != authRes.SuppliedBlobKey {
		writeEmbyError(w, http.StatusForbidden, "ticket scope mismatch")
		return
	}

	if err := a.mediaPlane.ServeImage(r.Context(), w, r, parseImageRequest(r, blobKey)); err != nil {
		writeMediaPlaneError(w, err)
	}
}

func (a *Adapter) resolveItemSummary(ctx context.Context, access catalog.UserAccess, itemID int64) (catalog.ItemSummary, error) {
	return a.catalog.GetItemStaticSummary(ctx, access, itemID)
}

// GET/HEAD /emby/Items/{itemId}/Download and /emby/Items/{itemId}/File
func (a *Adapter) handleItemDownload(w http.ResponseWriter, r *http.Request) {
	if a.catalog == nil || a.mediaPlane == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "media service unavailable")
		return
	}
	principal, access, _ := a.principalAndAccess(r.Context())
	if !principal.User.AllowDownload {
		writeEmbyError(w, http.StatusForbidden, "content downloading is disabled for this user")
		return
	}
	itemID, ok := parsePathID(w, r, "itemId", "itemId")
	if !ok {
		return
	}

	asset, err := a.deliveryAsset(r.Context(), access, itemID, rawQueryParamCI(r.URL.RawQuery, "MediaSourceId"), 0)
	if err != nil {
		writeCatalogError(w, err)
		return
	}
	if asset.ID <= 0 {
		writeEmbyError(w, http.StatusNotFound, "no downloadable asset found")
		return
	}

	filename := strings.TrimSpace(path.Base(strings.ReplaceAll(asset.RelPath, "\\", "/")))
	if filename == "" || filename == "." || filename == "/" {
		ext := firstNonEmpty(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(asset.Container)), "."), "bin")
		filename = fmt.Sprintf("item-%d.%s", itemID, ext)
	}
	a.admitAndServeDirect(w, r, principal, asset.ID, mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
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
		if wVal, err := strconv.Atoi(rawWidth); err != nil || wVal <= 0 {
			writeEmbyError(w, http.StatusBadRequest, "invalid trickplay width")
			return
		}
	}
	if bifFile := strings.ToLower(strings.TrimSpace(r.PathValue("bifFile"))); bifFile != "" && !strings.HasSuffix(bifFile, ".bif") {
		writeEmbyError(w, http.StatusNotFound, "not found")
		return
	}
	itemID, ok := parsePathID(w, r, "itemId", "itemId")
	if !ok {
		return
	}

	authRes, ok := a.authorizeEmbyMediaRequest(w, r, embyMediaAuthOptions{AllowZeroPolicy: true})
	if !ok {
		return
	}
	access := authRes.Access
	requiredID := authRes.TicketAssetID

	asset, err := a.deliveryAsset(r.Context(), access, itemID, rawQueryParamCI(r.URL.RawQuery, "MediaSourceId"), requiredID)
	if err != nil {
		writeCatalogError(w, err)
		return
	}
	if requiredID > 0 && asset.ID != requiredID {
		writeEmbyError(w, http.StatusForbidden, "ticket asset does not belong to item")
		return
	}
	if asset.ID <= 0 {
		writeEmbyError(w, http.StatusNotFound, "no playable asset found")
		return
	}
	if err := a.mediaPlane.ServeTrickplayBIF(r.Context(), w, r, asset.ID); err != nil {
		writeMediaPlaneError(w, err)
	}
}

// A ticket-bound asset must match exactly. A client preference instead falls
// back to the last default asset, or the first asset if there is no default.
func (a *Adapter) deliveryAsset(ctx context.Context, access catalog.UserAccess, itemID int64, raw string, requiredID int64) (catalog.DeliveryAsset, error) {
	want := requiredID
	if want <= 0 && strings.TrimSpace(raw) != "" {
		if id, err := ParseFlexibleID(raw); err == nil {
			want = id
		}
	}
	var selected catalog.DeliveryAsset
	found := false
	err := a.catalog.VisitDeliveryAssets(ctx, access, itemID, func(asset catalog.DeliveryAsset) bool {
		if want > 0 && want == asset.ID {
			selected = asset
			return false
		}
		if requiredID <= 0 && (!found || asset.IsDefault) {
			selected, found = asset, true
		}
		return true
	})
	return selected, err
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
