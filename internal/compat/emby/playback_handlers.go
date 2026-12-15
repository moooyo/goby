package emby

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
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

	playbackID, err := playstate.NewPlaybackID()
	if err != nil || (a.playstate == nil && principal.User.MaxActiveSessions > 0) {
		writeEmbyError(w, http.StatusServiceUnavailable, "cannot reserve playback")
		return
	}
	planned, err := a.playbackFacade.PlanAllSources(r.Context(), playback.AllSourcesRequest{
		PlaybackID:           playbackID,
		SkipConcurrencyCheck: a.playstate != nil,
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

	if len(planned.Sources) > 0 && a.playstate != nil {
		src := planned.Sources[0]
		_, err = a.playstate.AdmitPlayback(r.Context(), playstate.AdmitPlaybackRequest{
			PlaybackID:        playbackID,
			AuthSessionID:     principal.SessionID,
			UserID:            principal.User.ID,
			ItemID:            itemID,
			AssetID:           src.Asset.ID,
			Tier:              string(src.Plan.Tier),
			LogicalDurationMS: src.Asset.DurationMS,
			PositionMS:        startMS,
			MaxActiveSessions: principal.User.MaxActiveSessions,
			StrictAdmission:   principal.User.MaxActiveSessions > 0,
			Now:               a.now().UTC(),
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
	signSub := func(itemID, assetID int64, streamIndex int32) string {
		return a.mintSubtitleTicket(principal, itemID, assetID, streamIndex)
	}

	mediaSources := make([]mediaSourceDto, 0, len(planned.Sources))
	for _, src := range planned.Sources {
		mediaSources = append(mediaSources, buildPlannedMediaSource(planned.Detail.ID, src.VersionLabel, src.Asset, src.Plan, subProfiles, src.Ticket, signSub, startMS))
	}

	writeJSON(w, http.StatusOK, playbackInfoResponse{
		MediaSources:  mediaSources,
		PlaySessionID: idcodec.EncodeHex32(playbackID),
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

	if plan.Tier == playback.TierDirectPlay {
		ms.SupportsDirectPlay = true
		ms.SupportsDirectStream = true
		ms.DirectStreamURL = fmt.Sprintf("/media/v1/assets/%d/direct?%s=%s", asset.ID, ticket.QueryParam, escapedTok)
		return ms
	}

	startParam := ""
	if startMS > 0 {
		startParam = fmt.Sprintf("&start_ms=%d", startMS)
	}
	ms.SupportsTranscoding = true
	ms.TranscodingSubProtocol = "hls"
	ms.TranscodingContainer = "mp4"

	switch plan.Tier {
	case playback.TierCMAFRemux:
		remuxURL := fmt.Sprintf("/media/v1/assets/%d/remux/master.m3u8?%s=%s%s", asset.ID, ticket.QueryParam, escapedTok, startParam)
		ms.SupportsDirectStream = true
		ms.DirectStreamURL = remuxURL
		ms.TranscodingURL = remuxURL
	case playback.TierDemuxedHybrid:
		ms.SupportsDirectStream = true
		ms.TranscodingURL = fmt.Sprintf("/media/v1/assets/%d/hybrid/%s/master.m3u8?%s=%s%s",
			asset.ID, url.PathEscape(plan.ProfileHash), ticket.QueryParam, escapedTok, startParam)
	default: // playback.TierWindowTranscode
		audioParam := ""
		if plan.AudioProfileHash != "" {
			audioParam = "&audio_profile=" + url.QueryEscape(plan.AudioProfileHash)
		}
		ms.TranscodingURL = fmt.Sprintf("/media/v1/assets/%d/transcode/%s/master.m3u8?%s=%s%s%s",
			asset.ID, url.PathEscape(plan.ProfileHash), ticket.QueryParam, escapedTok, startParam, audioParam)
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
	principal, _ := principalFromContext(r.Context())
	q := r.URL.Query()
	asset, err := a.deliveryAsset(r.Context(), userAccessFromUser(principal.User), itemID, queryParam(q, "MediaSourceId"), 0)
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

	a.admitAndServeDirect(w, r, principal, asset.ID, "")
}

type mediaStatusWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (mw *mediaStatusWriter) WriteHeader(code int) {
	if mw.wroteHeader {
		return
	}
	mw.status = code
	mw.wroteHeader = true
	mw.ResponseWriter.WriteHeader(code)
}

func (mw *mediaStatusWriter) Write(p []byte) (int, error) {
	if !mw.wroteHeader {
		mw.WriteHeader(http.StatusOK)
	}
	return mw.ResponseWriter.Write(p)
}

type writerOnly struct {
	io.Writer
}

// ReadFrom delegates directly to the underlying ResponseWriter when it
// implements io.ReaderFrom so kernel sendfile(2) zero-copy is preserved.
func (mw *mediaStatusWriter) ReadFrom(src io.Reader) (int64, error) {
	if !mw.wroteHeader {
		mw.WriteHeader(http.StatusOK)
	}
	if rf, ok := mw.ResponseWriter.(io.ReaderFrom); ok {
		return rf.ReadFrom(src)
	}
	return io.Copy(writerOnly{mw}, src)
}

func (mw *mediaStatusWriter) Flush() {
	if f, ok := mw.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (mw *mediaStatusWriter) Unwrap() http.ResponseWriter {
	return mw.ResponseWriter
}

func (a *Adapter) serveMediaObserved(
	w http.ResponseWriter,
	r *http.Request,
	recordHistogram bool,
	serve func(dst http.ResponseWriter) error,
) error {
	if a.observeMediaRequest == nil {
		err := serve(w)
		if err != nil {
			writeMediaPlaneError(w, err)
		}
		return err
	}
	start := time.Now()
	mw := &mediaStatusWriter{ResponseWriter: w, status: http.StatusOK}
	err := serve(mw)
	if err != nil {
		writeMediaPlaneError(mw, err)
	}
	a.observeMediaRequest(r.Method, mw.status, time.Since(start), recordHistogram)
	return err
}

func (a *Adapter) admitAndServeDirect(w http.ResponseWriter, r *http.Request, principal identity.Principal, assetID int64, contentDisposition string) {
	tw, release, err := a.mediaPlane.AdmitMediaHTTP(w, r, principal.User.ID, principal.SessionID)
	if err != nil {
		start := time.Now()
		if a.observeMediaRequest != nil {
			mw := &mediaStatusWriter{ResponseWriter: w, status: http.StatusOK}
			writeMediaPlaneError(mw, err)
			a.observeMediaRequest(r.Method, mw.status, time.Since(start), false)
			return
		}
		writeMediaPlaneError(w, err)
		return
	}
	defer release()

	if contentDisposition != "" {
		w.Header().Set("Content-Disposition", contentDisposition)
	}
	serveErr := a.serveMediaObserved(tw, r, false, func(dst http.ResponseWriter) error {
		err := a.mediaPlane.ServeDirect(r.Context(), dst, r, assetID)
		if err != nil && contentDisposition != "" {
			w.Header().Del("Content-Disposition")
		}
		return err
	})
	if serveErr == nil && contentDisposition == "" && a.diagnostics != nil && r.Method == http.MethodGet && r.Context().Err() == nil {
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

	targetSessionID := principal.SessionID
	if rawPlaySessionID := strings.TrimSpace(queryParam(r.URL.Query(), "PlaySessionId")); rawPlaySessionID != "" {
		if parsedID, err := idcodec.ParseFlexibleID(rawPlaySessionID); err == nil && parsedID > 0 {
			allowed := principal.User.IsAdmin() || parsedID == principal.SessionID
			if !allowed && a.playstate != nil {
				if stream, ok := a.playstate.GetPlaybackInstance(parsedID, a.now().UTC()); ok && stream.UserID == principal.User.ID {
					allowed = true
				}
			}
			if !allowed {
				writeEmbyError(w, http.StatusForbidden, "cannot cancel another user's encoding session")
				return
			}
			targetSessionID = parsedID
		}
	}

	if a.releaseSession != nil && targetSessionID > 0 {
		a.releaseSession(targetSessionID)
	}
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

func (a *Adapter) resolveImageTarget(ctx context.Context, access catalog.UserAccess, itemID int64, imageType string) (summary catalog.ItemSummary, blobKey string, supported, isEntity bool, err error) {
	summary, err = a.resolveItemSummary(ctx, access, itemID)
	if err == nil {
		blobKey, supported = extractItemImageBlobKey(summary, imageType)
		return summary, blobKey, supported, false, nil
	}
	if errors.Is(err, catalog.ErrNotFound) {
		if entity, entErr := a.catalog.GetEntity(ctx, itemID); entErr == nil {
			supported = imageType == "primary" || imageType == "thumb"
			return catalog.ItemSummary{}, entity.ImageBlobKey, supported, true, nil
		}
	}
	return catalog.ItemSummary{}, "", false, false, err
}

// GET/HEAD /emby/Items/{itemId}/Images/{imageType}
func (a *Adapter) handleItemImage(w http.ResponseWriter, r *http.Request) {
	if a.catalog == nil || a.mediaPlane == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "media service unavailable")
		return
	}
	itemID, ok := parsePathID(w, r, "itemId", "itemId")
	if !ok {
		return
	}
	imageType := strings.ToLower(strings.TrimSpace(r.PathValue("imageType")))

	if tok := extractEmbyToken(r); tok != "" {
		p, ok := a.resolveEmbyToken(w, r, tok)
		if !ok {
			return
		}
		_, blobKey, supported, _, err := a.resolveImageTarget(r.Context(), userAccessFromUser(p.User), itemID, imageType)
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
		_ = a.serveMediaObserved(w, r, true, func(dst http.ResponseWriter) error {
			return a.mediaPlane.ServeImage(r.Context(), dst, r, parseImageRequest(r, blobKey))
		})
		return
	}

	ticketTok := ticket.ExtractQueryParam(r.URL.RawQuery, ticket.QueryParam)
	if ticketTok == "" {
		writeEmbyError(w, http.StatusUnauthorized, "missing authentication token")
		return
	}
	if a.identity == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "identity service unavailable")
		return
	}

	var (
		u               identity.User
		suppliedBlobKey string
	)
	if strings.HasPrefix(ticketTok, "b1.") {
		q := r.URL.Query()
		suppliedBlobKey = firstNonEmpty(queryParam(q, "tag"), queryParam(q, "blob"))
		if suppliedBlobKey == "" {
			writeEmbyError(w, http.StatusUnauthorized, "invalid or expired ticket")
			return
		}
		// Verify object-bound b1 HMAC + revocation cache BEFORE any catalog or identity lookup.
		u, ok = a.authorizeBlobTicketForUser(w, r, suppliedBlobKey)
		if !ok {
			return
		}
	} else {
		// Verify path-scoped t1 HMAC + revocation cache BEFORE any catalog or identity lookup.
		claims, err := a.mediaPlane.AuthorizeRequest(r)
		if err != nil {
			if errors.Is(err, mediaplane.ErrForbidden) {
				writeEmbyError(w, http.StatusForbidden, "ticket scope mismatch")
			} else {
				writeEmbyError(w, http.StatusUnauthorized, "invalid or expired ticket")
			}
			return
		}
		if claims.AssetID != itemID {
			writeEmbyError(w, http.StatusForbidden, "ticket scope mismatch")
			return
		}
		u, ok = a.verifyTicketUser(w, r, claims.UserID, claims.PolicyVersion, false)
		if !ok {
			return
		}
	}

	_, blobKey, supported, _, err := a.resolveImageTarget(r.Context(), userAccessFromUser(u), itemID, imageType)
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
	if suppliedBlobKey != "" && blobKey != suppliedBlobKey {
		writeEmbyError(w, http.StatusForbidden, "ticket scope mismatch")
		return
	}

	_ = a.serveMediaObserved(w, r, true, func(dst http.ResponseWriter) error {
		return a.mediaPlane.ServeImage(r.Context(), dst, r, parseImageRequest(r, blobKey))
	})
}

func (a *Adapter) resolveItemSummary(ctx context.Context, access catalog.UserAccess, itemID int64) (catalog.ItemSummary, error) {
	summary, err := a.catalog.GetItemSummary(ctx, access, itemID)
	if err == nil || errors.Is(err, catalog.ErrForbidden) {
		return summary, err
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
	itemID, ok := parsePathID(w, r, "itemId", "itemId")
	if !ok {
		return
	}

	asset, err := a.deliveryAsset(r.Context(), userAccessFromUser(principal.User), itemID, queryParam(r.URL.Query(), "MediaSourceId"), 0)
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

	var access catalog.UserAccess
	var requiredID int64
	if tok := extractEmbyToken(r); tok != "" {
		p, ok := a.resolveEmbyToken(w, r, tok)
		if !ok {
			return
		}
		access = userAccessFromUser(p.User)
	} else if ticket.ExtractQueryParam(r.URL.RawQuery, ticket.QueryParam) != "" {
		if a.identity == nil {
			writeEmbyError(w, http.StatusServiceUnavailable, "identity service unavailable")
			return
		}
		claims, err := a.mediaPlane.AuthorizeRequest(r)
		if err != nil {
			if errors.Is(err, mediaplane.ErrForbidden) {
				writeEmbyError(w, http.StatusForbidden, "ticket scope mismatch")
			} else {
				writeEmbyError(w, http.StatusUnauthorized, "invalid or expired ticket")
			}
			return
		}
		u, ok := a.verifyTicketUser(w, r, claims.UserID, claims.PolicyVersion, true)
		if !ok {
			return
		}
		access = userAccessFromUser(u)
		requiredID = claims.AssetID
	} else {
		writeEmbyError(w, http.StatusUnauthorized, "missing authentication token")
		return
	}

	asset, err := a.deliveryAsset(r.Context(), access, itemID, queryParam(r.URL.Query(), "MediaSourceId"), requiredID)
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
	_ = a.serveMediaObserved(w, r, true, func(dst http.ResponseWriter) error {
		return a.mediaPlane.ServeTrickplayBIF(r.Context(), dst, r, asset.ID)
	})
}

// A ticket-bound asset must match exactly. A client preference instead falls
// back to the last default asset, or the first asset if there is no default.
func (a *Adapter) deliveryAsset(ctx context.Context, access catalog.UserAccess, itemID int64, raw string, requiredID int64) (catalog.DeliveryAsset, error) {
	want := requiredID
	if want <= 0 && strings.TrimSpace(raw) != "" {
		if id, err := idcodec.ParseFlexibleID(raw); err == nil {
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
