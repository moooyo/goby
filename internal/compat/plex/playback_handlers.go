package plex

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/subtitle"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
)

func (a *Adapter) handleTimeline(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if a.cfg.Playstate == nil {
		http.Error(w, "playstate service unavailable", http.StatusServiceUnavailable)
		return
	}
	q := r.URL.Query()
	rawKey := strings.TrimSpace(q.Get("ratingKey"))
	if rawKey == "" {
		rawKey = strings.TrimSpace(q.Get("key"))
	}
	itemID, err := parseRatingKey(rawKey)
	if err != nil {
		http.Error(w, "invalid ratingKey", http.StatusBadRequest)
		return
	}

	posMS, err := parseOptionalInt64(q.Get("time"))
	if err != nil || posMS < 0 {
		http.Error(w, "invalid time", http.StatusBadRequest)
		return
	}
	durMS, err := parseOptionalInt64(q.Get("duration"))
	if err != nil || durMS < 0 {
		http.Error(w, "invalid duration", http.StatusBadRequest)
		return
	}

	access := userAccessFromPrincipal(principal)
	if a.cfg.Catalog != nil {
		item, itemErr := a.cfg.Catalog.GetItemSummary(r.Context(), access, itemID)
		if itemErr != nil {
			writeCatalogError(w, itemErr)
			return
		}
		if durMS == 0 && item.DurationMS > 0 {
			durMS = item.DurationMS
		}
	}

	state := strings.ToLower(strings.TrimSpace(q.Get("state")))
	now := a.now()
	switch state {
	case "stopped":
		if _, err := a.cfg.Playstate.ReportStopped(r.Context(), principal.SessionID, principal.User.ID, itemID, posMS, durMS, now); err != nil {
			http.Error(w, "failed to record stopped state", http.StatusInternalServerError)
			return
		}
	default:
		a.cfg.Playstate.ReportHeartbeat(r.Context(), playstate.ActiveStream{
			SessionID:  principal.SessionID,
			UserID:     principal.User.ID,
			ItemID:     itemID,
			Tier:       "plex",
			PositionMS: posMS,
			Paused:     state == "paused",
		}, now)
	}

	writeContainer(w, r, MediaContainer{Size: 0})
}

func (a *Adapter) handleScrobble(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	a.handleSetWatched(w, r, principal, true)
}

func (a *Adapter) handleUnscrobble(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	a.handleSetWatched(w, r, principal, false)
}

func (a *Adapter) handleSetWatched(w http.ResponseWriter, r *http.Request, principal identity.Principal, watched bool) {
	if a.cfg.Playstate == nil {
		http.Error(w, "playstate service unavailable", http.StatusServiceUnavailable)
		return
	}
	q := r.URL.Query()
	rawKey := strings.TrimSpace(q.Get("key"))
	if rawKey == "" {
		rawKey = strings.TrimSpace(q.Get("ratingKey"))
	}
	itemID, err := parseRatingKey(rawKey)
	if err != nil {
		http.Error(w, "invalid key", http.StatusBadRequest)
		return
	}

	access := userAccessFromPrincipal(principal)
	if a.cfg.Catalog != nil {
		if _, itemErr := a.cfg.Catalog.GetItemSummary(r.Context(), access, itemID); itemErr != nil {
			writeCatalogError(w, itemErr)
			return
		}
	}

	if _, err := a.cfg.Playstate.SetWatched(r.Context(), principal.User.ID, itemID, watched, a.now()); err != nil {
		http.Error(w, "failed to update watched state", http.StatusInternalServerError)
		return
	}
	writeContainer(w, r, MediaContainer{Size: 0})
}

func (a *Adapter) checkMaxActiveSessions(w http.ResponseWriter, principal identity.Principal) bool {
	if a.cfg.Playstate == nil || principal.User.MaxActiveSessions <= 0 {
		return true
	}
	now := a.now()
	activeCount := a.cfg.Playstate.ActiveCountForUser(principal.User.ID, now)
	if activeCount < principal.User.MaxActiveSessions {
		return true
	}
	for _, st := range a.cfg.Playstate.ActiveStreams(now) {
		if st.UserID == principal.User.ID && st.SessionID == principal.SessionID {
			return true
		}
	}
	w.Header().Set("Retry-After", "5")
	http.Error(w, "maximum concurrent playback sessions reached", http.StatusTooManyRequests)
	return false
}

func (a *Adapter) handleUniversalTranscodeStart(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if a.cfg.Catalog == nil || a.cfg.MediaPlane == nil {
		http.Error(w, "playback services unavailable", http.StatusServiceUnavailable)
		return
	}
	if !a.checkMaxActiveSessions(w, principal) {
		return
	}

	access := userAccessFromPrincipal(principal)
	_, asset, segStartMS, segEndMS, hasSubWindow, plan, err := a.planUniversalTranscode(r.Context(), r, principal, access, true)
	if err != nil {
		writePlaybackPlanError(w, err)
		return
	}

	claims := ticket.Claims{
		UserID:         principal.User.ID,
		SessionID:      principal.SessionID,
		AssetID:        asset.ID,
		MediaRevision:  asset.MediaRevision,
		PolicyVersion:  principal.User.PolicyVersion,
		AuthGen:        principal.User.AuthGen,
		AllowDirect:    plan.Tier == playback.TierDirectPlay || principal.User.AllowDownload,
		AllowTranscode: principal.User.AllowTranscode,
		AllowDownload:  principal.User.AllowDownload,
	}
	if hasSubWindow {
		claims.SegmentStartMS = segStartMS
		claims.SegmentEndMS = segEndMS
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
	case playback.TierDemuxedHybrid, playback.TierCMAFRemux, playback.TierDirectPlay:
		claims.MaxVideoWidth = plan.TargetWidth
		claims.MaxVideoHeight = plan.TargetHeight
		claims.MaxBitrateBPS = principal.User.MaxBitrateBPS
	}
	tok, _, err := a.cfg.MediaPlane.MintAssetTicket(claims, a.cfg.TicketTTL)
	if err != nil {
		http.Error(w, "failed to mint media ticket", http.StatusInternalServerError)
		return
	}

	rawQuery := ticket.QueryParam + "=" + url.QueryEscape(tok)
	if offsetSec, parseErr := parseOptionalFloat64(r.URL.Query().Get("offset")); parseErr == nil && offsetSec > 0 {
		rawQuery += "&start_ms=" + strconv.FormatInt(int64(offsetSec*1000), 10)
	}
	if plan.AudioProfileHash != "" {
		rawQuery += "&audio_profile=" + url.QueryEscape(plan.AudioProfileHash)
	}

	// Delegate in-process to mediaplane.Service (zero HTTP 302 redirects).
	buf := newBufferedResponseWriter()
	var basePath string
	var serveErr error
	serveCtx := mediaplane.WithTicketClaims(r.Context(), claims)

	switch plan.Tier {
	case playback.TierDirectPlay, playback.TierCMAFRemux:
		basePath = fmt.Sprintf("/media/v1/assets/%d/remux/", asset.ID)
		serveErr = a.cfg.MediaPlane.ServeRemuxMaster(serveCtx, buf, r, asset.ID, rawQuery)
	case playback.TierDemuxedHybrid:
		basePath = fmt.Sprintf("/media/v1/assets/%d/hybrid/%s/", asset.ID, plan.ProfileHash)
		serveErr = a.cfg.MediaPlane.ServeHybridMaster(serveCtx, buf, r, asset.ID, plan.ProfileHash, rawQuery)
	default:
		basePath = fmt.Sprintf("/media/v1/assets/%d/transcode/%s/", asset.ID, plan.ProfileHash)
		serveErr = a.cfg.MediaPlane.ServeTranscodeMaster(serveCtx, buf, r, asset.ID, plan.ProfileHash, rawQuery)
	}
	if serveErr != nil {
		writeMediaPlaneError(w, serveErr)
		return
	}

	rewritten := rewriteRelativePlaylistURIs(buf.body.Bytes(), basePath)
	for k, vals := range buf.header {
		if strings.EqualFold(k, "Content-Length") {
			continue
		}
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.Header().Set("X-Goby-Playback-Tier", string(plan.Tier))
	w.Header().Set("Content-Length", strconv.Itoa(len(rewritten)))
	status := buf.status
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(rewritten)
	}
}

func (a *Adapter) handleUniversalTranscodeDecision(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if a.cfg.Catalog == nil {
		http.Error(w, "catalog service unavailable", http.StatusServiceUnavailable)
		return
	}
	access := userAccessFromPrincipal(principal)
	detail, selectedAsset, _, _, _, plan, err := a.planUniversalTranscode(r.Context(), r, principal, access, false)
	if err != nil {
		writePlaybackPlanError(w, err)
		return
	}

	w.Header().Set("X-Goby-Playback-Tier", string(plan.Tier))
	meta := a.detailToPlexMetadata(r.Context(), access, detail)

	partDecision := "transcode"
	videoDecision := "transcode"
	audioDecision := "transcode"
	var (
		generalText    = "Direct play not available; Conversion OK."
		directPlayCode = 3000
		directPlayText = "App cannot direct play this item. Direct play is disabled or incompatible."
		transcodeCode  = 1001
		transcodeText  = "Direct play not available; Conversion OK."
	)
	switch plan.Tier {
	case playback.TierDirectPlay:
		partDecision = "directplay"
		videoDecision = "copy"
		audioDecision = "copy"
		generalText = "Direct play OK."
		directPlayCode = 1000
		directPlayText = "Direct play OK."
		transcodeCode = 1001
		transcodeText = "Direct play not available; Conversion OK."
	case playback.TierCMAFRemux:
		videoDecision = "copy"
		audioDecision = "copy"
	case playback.TierDemuxedHybrid:
		videoDecision = "copy"
		audioDecision = "transcode"
	}

	for mi := range meta.Media {
		for pi := range meta.Media[mi].Part {
			if selectedAsset.ID > 0 && meta.Media[mi].Part[pi].ID != selectedAsset.ID {
				continue
			}
			meta.Media[mi].Part[pi].Decision = partDecision
			for si := range meta.Media[mi].Part[pi].Stream {
				st := &meta.Media[mi].Part[pi].Stream[si]
				switch st.StreamType {
				case 1:
					st.Decision = videoDecision
				case 2:
					if plan.SelectedAudioIdx < 0 || int(st.Index) == plan.SelectedAudioIdx {
						st.Decision = audioDecision
					}
				case 3:
					if plan.SelectedSubIdx >= 0 && int(st.Index) == plan.SelectedSubIdx {
						if plan.SubtitleDelivery == playback.SubtitleBurnIn {
							st.Decision = "burn"
						} else {
							st.Decision = "copy"
						}
					}
				}
			}
		}
	}

	writeContainer(w, r, MediaContainer{
		Size:                   1,
		Identifier:             "com.plexapp.plugins.library",
		GeneralDecisionCode:    1000,
		GeneralDecisionText:    generalText,
		DirectPlayDecisionCode: directPlayCode,
		DirectPlayDecisionText: directPlayText,
		TranscodeDecisionCode:  transcodeCode,
		TranscodeDecisionText:  transcodeText,
		Metadata:               []PlexMetadata{meta},
	})
}

func (a *Adapter) handleUniversalTranscodePing(w http.ResponseWriter, r *http.Request, _ identity.Principal) {
	writeContainer(w, r, MediaContainer{Size: 0})
}

func (a *Adapter) handleUniversalTranscodeStop(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if a.cfg.ReleaseSession != nil && principal.SessionID > 0 {
		a.cfg.ReleaseSession(principal.SessionID)
	}
	writeContainer(w, r, MediaContainer{Size: 0})
}

// resolveAuthorizedAssetOwner performs fail-closed library and item-level RBAC
// validation for an assetID (checking library grants, MaxParentalRating, and BlockedTags).
func (a *Adapter) resolveAuthorizedAssetOwner(
	ctx context.Context,
	r *http.Request,
	access catalog.UserAccess,
	assetID int64,
) (owningItemID int64, status int, msg string) {
	var owningLibID int64
	if a.cfg.AssetItemID != nil {
		if id, ok := a.cfg.AssetItemID(ctx, assetID); ok && id > 0 {
			owningItemID = id
		}
	}
	if owningItemID <= 0 {
		meta, metaErr := a.cfg.MediaPlane.ResolveAssetMeta(ctx, assetID)
		if metaErr != nil {
			switch {
			case errors.Is(metaErr, mediaplane.ErrAssetNotFound):
				return 0, http.StatusNotFound, "not found"
			case errors.Is(metaErr, mediaplane.ErrForbidden):
				return 0, http.StatusForbidden, "forbidden"
			default:
				return 0, http.StatusInternalServerError, "internal server error"
			}
		}
		owningItemID = meta.ItemID
		owningLibID = meta.LibraryID
	}
	if owningLibID <= 0 && a.cfg.AssetLibraryID != nil {
		if libID, ok := a.cfg.AssetLibraryID(ctx, assetID); ok && libID > 0 {
			owningLibID = libID
		}
	}
	if owningLibID > 0 && !access.AllowsLibrary(owningLibID) {
		return 0, http.StatusForbidden, "forbidden"
	}

	// If the caller also supplied ?ratingKey=, ensure it refers to the same owning
	// item so a restricted client cannot substitute an allowed ratingKey.
	if rawRK := strings.TrimSpace(r.URL.Query().Get("ratingKey")); rawRK != "" {
		rkItemID, rkErr := parseRatingKey(rawRK)
		if rkErr != nil {
			return 0, http.StatusBadRequest, "invalid ratingKey"
		}
		if owningItemID > 0 && rkItemID != owningItemID {
			return 0, http.StatusForbidden, "forbidden"
		}
		if owningItemID <= 0 {
			owningItemID = rkItemID
		}
	}

	if owningItemID <= 0 {
		return 0, http.StatusForbidden, "forbidden"
	}
	return owningItemID, 0, ""
}

const maxPlexSubtitleBytes = 64 << 20 // 64 MiB cap

// GET/HEAD /library/streams/{assetId}/{streamIndex}
func (a *Adapter) handleLibraryStream(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if a.cfg.MediaPlane == nil {
		http.Error(w, "mediaplane service unavailable", http.StatusServiceUnavailable)
		return
	}
	if a.cfg.Catalog == nil {
		http.Error(w, "catalog service unavailable", http.StatusServiceUnavailable)
		return
	}

	assetID, err := strconv.ParseInt(r.PathValue("assetId"), 10, 64)
	if err != nil || assetID <= 0 {
		http.Error(w, "invalid assetId", http.StatusBadRequest)
		return
	}
	streamIndex, err := strconv.Atoi(strings.TrimSpace(r.PathValue("streamIndex")))
	if err != nil || streamIndex < 0 {
		http.Error(w, "invalid streamIndex", http.StatusBadRequest)
		return
	}

	access := userAccessFromPrincipal(principal)
	owningItemID, status, msg := a.resolveAuthorizedAssetOwner(r.Context(), r, access, assetID)
	if status != 0 {
		http.Error(w, msg, status)
		return
	}

	// Enforce item-level RBAC (library grants, MaxParentalRating, BlockedTags) via GetDetail.
	detail, err := a.cfg.Catalog.GetDetail(r.Context(), access, owningItemID)
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	var subStream catalog.MediaStream
	found := false
	for _, ver := range detail.Versions {
		for _, asset := range ver.Assets {
			if asset.ID != assetID {
				continue
			}
			for _, st := range asset.Streams {
				if strings.EqualFold(st.Kind, "subtitle") && int(st.StreamIndex) == streamIndex {
					subStream = st
					found = true
					break
				}
			}
			if found {
				break
			}
		}
		if found {
			break
		}
	}
	if !found {
		http.Error(w, "subtitle stream not found", http.StatusNotFound)
		return
	}
	if subStream.BlobKey == "" {
		if subStream.IsExternal {
			http.Error(w, "subtitle stream not found", http.StatusNotFound)
			return
		}
		reqFmt := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
		if reqFmt == "" {
			reqFmt = strings.ToLower(strings.TrimSpace(subStream.Codec))
		}
		if err := a.cfg.MediaPlane.ServeEmbeddedSubtitle(r.Context(), w, r, assetID, streamIndex, reqFmt); err != nil {
			if errors.Is(err, mediaplane.ErrTrackNotFound) {
				http.Error(w, "subtitle stream not found", http.StatusNotFound)
				return
			}
			writeMediaPlaneError(w, err)
		}
		return
	}

	raw, err := a.readBlobBytes(r.Context(), subStream.BlobKey, maxPlexSubtitleBytes)
	if err != nil {
		writeMediaPlaneError(w, err)
		return
	}

	out := raw
	outFmt := strings.ToLower(strings.TrimSpace(subStream.Codec))
	if reqFmt := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format"))); reqFmt != "" && reqFmt != outFmt {
		converted, convErr := subtitle.Convert(outFmt, reqFmt, raw)
		if convErr != nil {
			http.Error(w, "unsupported subtitle conversion", http.StatusUnsupportedMediaType)
			return
		}
		out = converted
		outFmt = reqFmt
	}

	w.Header().Set("Content-Type", subtitle.ContentType(outFmt))
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Header().Set("Content-Length", strconv.Itoa(len(out)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(out)
	}
}

func (a *Adapter) handlePartFile(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	fileName := strings.TrimSpace(r.PathValue("fileName"))
	if fileName != "" && fileName != "file" && (!strings.HasPrefix(fileName, "file.") || len(fileName) <= len("file.")) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if a.cfg.MediaPlane == nil {
		http.Error(w, "mediaplane service unavailable", http.StatusServiceUnavailable)
		return
	}
	if a.cfg.Catalog == nil {
		http.Error(w, "catalog service unavailable", http.StatusServiceUnavailable)
		return
	}
	if !a.checkMaxActiveSessions(w, principal) {
		return
	}
	assetID, err := strconv.ParseInt(r.PathValue("assetId"), 10, 64)
	if err != nil || assetID <= 0 {
		http.Error(w, "invalid assetId", http.StatusBadRequest)
		return
	}

	access := userAccessFromPrincipal(principal)
	owningItemID, status, msg := a.resolveAuthorizedAssetOwner(r.Context(), r, access, assetID)
	if status != 0 {
		http.Error(w, msg, status)
		return
	}

	// Always validate item-level access (library grants, MaxParentalRating, BlockedTags)
	// regardless of whether the client supplied ?ratingKey=.
	if _, itemErr := a.cfg.Catalog.GetItemSummary(r.Context(), access, owningItemID); itemErr != nil {
		if errors.Is(itemErr, catalog.ErrNotFound) {
			if _, detErr := a.cfg.Catalog.GetDetail(r.Context(), access, owningItemID); detErr != nil {
				writeCatalogError(w, detErr)
				return
			}
		} else {
			writeCatalogError(w, itemErr)
			return
		}
	}

	// Delegate directly in-process to mediaplane.Service.ServeDirect (zero HTTP 302 redirects).
	if err := a.cfg.MediaPlane.ServeDirect(r.Context(), w, r, assetID); err != nil {
		writeMediaPlaneError(w, err)
	}
}

func (a *Adapter) handleMetadataThumb(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	a.serveMetadataArtwork(w, r, principal, false)
}

func (a *Adapter) handleMetadataArt(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	a.serveMetadataArtwork(w, r, principal, true)
}

func (a *Adapter) serveMetadataArtwork(w http.ResponseWriter, r *http.Request, principal identity.Principal, backdrop bool) {
	if a.cfg.Catalog == nil || a.cfg.MediaPlane == nil {
		http.Error(w, "artwork services unavailable", http.StatusServiceUnavailable)
		return
	}
	itemID, err := parseRatingKey(r.PathValue("ratingKey"))
	if err != nil {
		http.Error(w, "invalid ratingKey", http.StatusBadRequest)
		return
	}
	access := userAccessFromPrincipal(principal)
	item, err := a.cfg.Catalog.GetItemSummary(r.Context(), access, itemID)
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	blobKey := item.PosterBlobKey
	if backdrop {
		blobKey = item.BackdropBlobKey
	}
	if blobKey == "" {
		http.Error(w, "artwork not found", http.StatusNotFound)
		return
	}

	// Delegate directly in-process to mediaplane.Service.ServeBlob (zero HTTP 302 redirects).
	if err := a.cfg.MediaPlane.ServeBlob(r.Context(), w, r, blobKey); err != nil {
		writeMediaPlaneError(w, err)
	}
}

// --- Universal Transcode planning helpers ---

var (
	errInvalidTranscodeTarget = errors.New("plex: invalid transcode target")
	errTranscodeDisallowed    = errors.New("plex: transcoding disallowed")
)

func (a *Adapter) planUniversalTranscode(
	ctx context.Context,
	r *http.Request,
	principal identity.Principal,
	access catalog.UserAccess,
	preferCMAFHLS bool,
) (*catalog.ItemDetail, catalog.MediaAsset, int64, int64, bool, playback.MediaPlan, error) {
	q := r.URL.Query()
	rawTarget := strings.TrimSpace(q.Get("path"))
	if rawTarget == "" {
		rawTarget = strings.TrimSpace(q.Get("ratingKey"))
	}
	itemID, err := parseRatingKey(rawTarget)
	if err != nil {
		return nil, catalog.MediaAsset{}, 0, 0, false, playback.MediaPlan{}, errInvalidTranscodeTarget
	}

	detail, err := a.cfg.Catalog.GetDetail(ctx, access, itemID)
	if err != nil {
		return nil, catalog.MediaAsset{}, 0, 0, false, playback.MediaPlan{}, err
	}

	mediaIndex := parseIntParam(r, "", "mediaIndex", 0)
	partIndex := parseIntParam(r, "", "partIndex", 0)
	asset, segStartMS, segEndMS, hasSubWindow, ok := selectAssetWithWindow(detail, mediaIndex, partIndex)
	if !ok {
		return nil, catalog.MediaAsset{}, 0, 0, false, playback.MediaPlan{}, catalog.ErrNotFound
	}

	cap := buildClientCapability(r, preferCMAFHLS || hasSubWindow)
	desc := assetToDescriptor(asset)
	if hasSubWindow && segEndMS > segStartMS {
		desc.DurationMS = segEndMS - segStartMS
	}

	var prefAudio *int
	if raw := strings.TrimSpace(q.Get("audioStreamIndex")); raw != "" {
		if idx, convErr := strconv.Atoi(raw); convErr == nil {
			prefAudio = &idx
		}
	}
	var prefSub *int
	if raw := strings.TrimSpace(q.Get("subtitleStreamIndex")); raw != "" {
		if idx, convErr := strconv.Atoi(raw); convErr == nil {
			prefSub = &idx
		}
	}

	serverVideoCodecs := a.cfg.ServerVideoCodecs
	if a.cfg.ServerVideoCodecsProvider != nil {
		serverVideoCodecs = a.cfg.ServerVideoCodecsProvider()
	}
	planStart := time.Now()
	plan, err := playback.Plan(playback.PlanRequest{
		Asset:             desc,
		Client:            cap,
		PreferredAudioIdx: prefAudio,
		PreferredSubIdx:   prefSub,
		UserMaxBitrateBPS: principal.User.MaxBitrateBPS,
		AllowTranscode:    principal.User.AllowTranscode,
		ServerVideoCodecs: serverVideoCodecs,
		GridDurationMS:    a.cfg.GridDurationMS,
	})
	if err != nil {
		return nil, catalog.MediaAsset{}, 0, 0, false, playback.MediaPlan{}, fmt.Errorf("%w: %v", errTranscodeDisallowed, err)
	}
	a.cfg.Diagnostics.Record(playback.TraceFromPlan(
		"plex",
		principal.User.ID,
		principal.SessionID,
		detail.ID,
		desc,
		plan,
		time.Since(planStart),
		a.now(),
	))
	return detail, asset, segStartMS, segEndMS, hasSubWindow, plan, nil
}

func selectAssetWithWindow(detail *catalog.ItemDetail, mediaIndex, partIndex int) (catalog.MediaAsset, int64, int64, bool, bool) {
	if detail == nil || len(detail.Versions) == 0 {
		return catalog.MediaAsset{}, 0, 0, false, false
	}
	verIdx := mediaIndex
	if verIdx < 0 || verIdx >= len(detail.Versions) {
		verIdx = 0
		for i, v := range detail.Versions {
			if v.IsDefault {
				verIdx = i
				break
			}
		}
	}
	ver := detail.Versions[verIdx]
	if len(ver.Assets) == 0 {
		return catalog.MediaAsset{}, 0, 0, false, false
	}
	if partIndex < 0 || partIndex >= len(ver.Assets) {
		partIndex = 0
	}
	asset := ver.Assets[partIndex]
	for _, seg := range ver.Segments {
		if seg.AssetID != asset.ID {
			continue
		}
		end := seg.EndMS
		if end <= 0 && asset.DurationMS > seg.StartMS {
			end = asset.DurationMS
		}
		if seg.StartMS > 0 || (end > 0 && asset.DurationMS > 0 && end < asset.DurationMS) {
			return asset, seg.StartMS, end, true, true
		}
		break
	}
	return asset, 0, 0, false, true
}

func assetToDescriptor(asset catalog.MediaAsset) playback.AssetDescriptor {
	desc := playback.AssetDescriptor{
		AssetID:       asset.ID,
		MediaRevision: asset.MediaRevision,
		Container:     asset.Container,
		DurationMS:    asset.DurationMS,
		BitrateBPS:    asset.BitrateBPS,
	}
	for _, st := range asset.Streams {
		switch strings.ToLower(st.Kind) {
		case "video":
			if desc.Video == nil {
				ct := strings.ToLower(strings.TrimSpace(st.ColorTransfer))
				isHDR := ct == "smpte2084" || ct == "arib-std-b67" || ct == "pq" || ct == "hlg"
				desc.Video = &playback.VideoStream{
					Index:       int(st.StreamIndex),
					Codec:       st.Codec,
					Profile:     st.Profile,
					BitDepth:    int(st.BitDepth),
					Chroma:      st.Chroma,
					Width:       int(st.Width),
					Height:      int(st.Height),
					HDR:         isHDR || st.DVProfile > 0,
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
				IsExternal: st.IsExternal || st.BlobKey != "",
			})
		}
	}
	return desc
}

// buildClientCapability translates Plex Universal Transcode query parameters
// and X-Plex-* headers into Goby's protocol-neutral playback.ClientCapability.
func buildClientCapability(r *http.Request, preferCMAFHLS bool) playback.ClientCapability {
	q := r.URL.Query()
	platform := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Plex-Platform")))
	if platform == "" {
		platform = strings.ToLower(strings.TrimSpace(q.Get("X-Plex-Platform")))
	}
	product := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Plex-Product")))
	if product == "" {
		product = strings.ToLower(strings.TrimSpace(q.Get("X-Plex-Product")))
	}

	isWeb := strings.Contains(platform, "chrome") ||
		strings.Contains(platform, "firefox") ||
		strings.Contains(platform, "safari") ||
		strings.Contains(platform, "edge") ||
		strings.Contains(product, "plex web")

	cap := playback.ClientCapability{
		Containers:       []string{"cmaf", "mp4"},
		VideoCodecs:      []string{"h264", "hevc"},
		AudioCodecs:      []string{"aac", "ac3", "eac3", "opus"},
		MaxAudioChannels: 6,
		SupportsHDR:      !isWeb,
		SupportsDV:       !isWeb,
		Supports10Bit:    !isWeb,
		ClientASS:        !isWeb,
		ClientPGS:        !isWeb,
		ClientVTT:        true,
		PreferCMAFHLS:    preferCMAFHLS,
	}

	if isWeb {
		cap.VideoCodecs = []string{"h264"}
		cap.AudioCodecs = []string{"aac", "opus"}
		cap.MaxAudioChannels = 2
	}

	// directPlay=1 allows mkv container direct play when not forcing CMAF HLS.
	if q.Get("directPlay") == "1" {
		cap.Containers = append(cap.Containers, "mkv")
	} else if q.Get("directPlay") == "0" {
		cap.PreferCMAFHLS = true
	}

	// directStream=0 forces full video transcode (Tier 3) by restricting video codecs
	// unless the client explicitly overrides videoCodec.
	if q.Get("directStream") == "0" {
		cap.Supports10Bit = false
		cap.SupportsHDR = false
		cap.SupportsDV = false
	}

	// directStreamAudio=0 restricts audio codecs to stereo AAC (triggering Tier 2 Hybrid
	// when video is compatible and audio is incompatible such as TrueHD/DTS).
	if q.Get("directStreamAudio") == "0" {
		cap.AudioCodecs = []string{"aac"}
		cap.MaxAudioChannels = 2
	}

	// Explicit codec overrides from Plex query params.
	if vc := strings.TrimSpace(q.Get("videoCodec")); vc != "" {
		cap.VideoCodecs = splitCleanCSV(vc)
	}
	if ac := strings.TrimSpace(q.Get("audioCodec")); ac != "" {
		cap.AudioCodecs = splitCleanCSV(ac)
	}

	// maxVideoBitrate in Plex Universal Transcode is in kbps.
	if rawKbps := strings.TrimSpace(q.Get("maxVideoBitrate")); rawKbps != "" {
		if kbps, err := strconv.ParseInt(rawKbps, 10, 64); err == nil && kbps > 0 {
			cap.MaxBitrateBPS = kbps * 1000
		}
	}

	// videoResolution format: "1920x1080".
	if rawRes := strings.TrimSpace(q.Get("videoResolution")); rawRes != "" {
		if wStr, hStr, ok := strings.Cut(strings.ToLower(rawRes), "x"); ok {
			if wVal, err := strconv.Atoi(strings.TrimSpace(wStr)); err == nil && wVal > 0 {
				cap.MaxWidth = wVal
			}
			if hVal, err := strconv.Atoi(strings.TrimSpace(hStr)); err == nil && hVal > 0 {
				cap.MaxHeight = hVal
			}
		}
	}

	if ch := parseIntParam(r, "", "audioChannels", 0); ch > 0 {
		cap.MaxAudioChannels = ch
	}

	if strings.EqualFold(strings.TrimSpace(q.Get("subtitles")), "burn") {
		cap.ClientASS = false
		cap.ClientPGS = false
		cap.ClientVTT = false
	}

	// Parse X-Plex-Client-Profile-Extra directives from header or query param.
	profileExtra := strings.TrimSpace(r.Header.Get("X-Plex-Client-Profile-Extra"))
	if profileExtra == "" {
		profileExtra = strings.TrimSpace(q.Get("X-Plex-Client-Profile-Extra"))
	}
	if profileExtra != "" {
		applyPlexClientProfileExtra(&cap, profileExtra)
	}

	return cap
}

type profileExtraDirective struct {
	name   string
	params url.Values
}

func parseProfileExtraDirectives(raw string) []profileExtraDirective {
	var out []profileExtraDirective
	i := 0
	for i < len(raw) {
		for i < len(raw) && (raw[i] == '+' || raw[i] == ';' || raw[i] == ' ' || raw[i] == '\t') {
			i++
		}
		if i >= len(raw) {
			break
		}
		open := strings.IndexByte(raw[i:], '(')
		if open < 0 {
			break
		}
		name := strings.ToLower(strings.TrimSpace(raw[i : i+open]))
		startArgs := i + open + 1
		closeRel := strings.IndexByte(raw[startArgs:], ')')
		if closeRel < 0 {
			break
		}
		inner := raw[startArgs : startArgs+closeRel]
		i = startArgs + closeRel + 1

		if name == "" {
			continue
		}
		params, err := url.ParseQuery(inner)
		if err != nil {
			params = parseLooseKeyValues(inner)
		}
		out = append(out, profileExtraDirective{
			name:   name,
			params: params,
		})
	}
	return out
}

func parseLooseKeyValues(raw string) url.Values {
	out := make(url.Values)
	for _, pair := range strings.Split(raw, "&") {
		if k, v, ok := strings.Cut(pair, "="); ok {
			k = strings.TrimSpace(k)
			if k != "" {
				out.Add(k, strings.TrimSpace(v))
			}
		}
	}
	return out
}

func applyPlexClientProfileExtra(cap *playback.ClientCapability, raw string) {
	directives := parseProfileExtraDirectives(raw)
	for _, d := range directives {
		switch d.name {
		case "add-direct-play-profile":
			applyExtraDirectPlayProfile(cap, d.params)
		case "add-limitation":
			applyExtraLimitation(cap, d.params)
		case "append-transcode-target-codec", "add-transcode-target-audio-codec":
			applyExtraTranscodeTargetCodec(cap, d.params)
		}
	}
}

func applyExtraDirectPlayProfile(cap *playback.ClientCapability, params url.Values) {
	pType := strings.ToLower(strings.TrimSpace(params.Get("type")))
	if pType != "" && pType != "videoprofile" {
		return
	}
	containers := splitCleanLowerCSV(params.Get("container"))
	videoCodecs := splitCleanLowerCSV(params.Get("videoCodec"))
	audioCodecs := splitCleanLowerCSV(params.Get("audioCodec"))
	if len(containers) == 0 && len(videoCodecs) == 0 && len(audioCodecs) == 0 {
		return
	}

	// Preserve the base client profile as the first structured DirectPlayProfile
	// before appending extra profiles so combinations remain non-Cartesian.
	if len(cap.DirectPlayProfiles) == 0 {
		cap.DirectPlayProfiles = append(cap.DirectPlayProfiles, playback.ContainerProfile{
			Containers:  slices.Clone(cap.Containers),
			VideoCodecs: slices.Clone(cap.VideoCodecs),
			AudioCodecs: slices.Clone(cap.AudioCodecs),
		})
	}

	profVideo := videoCodecs
	if len(profVideo) == 0 {
		profVideo = slices.Clone(cap.VideoCodecs)
	}
	profAudio := audioCodecs
	if len(profAudio) == 0 {
		profAudio = slices.Clone(cap.AudioCodecs)
	}
	profCont := containers
	if len(profCont) == 0 {
		profCont = slices.Clone(cap.Containers)
	}

	cap.DirectPlayProfiles = append(cap.DirectPlayProfiles, playback.ContainerProfile{
		Containers:  profCont,
		VideoCodecs: profVideo,
		AudioCodecs: profAudio,
	})
	cap.Containers = appendUniqueLower(cap.Containers, containers...)
	cap.VideoCodecs = appendUniqueLower(cap.VideoCodecs, videoCodecs...)
	cap.AudioCodecs = appendUniqueLower(cap.AudioCodecs, audioCodecs...)
}

func applyExtraLimitation(cap *playback.ClientCapability, params url.Values) {
	scope := strings.ToLower(strings.TrimSpace(params.Get("scope")))
	scopeName := normalizePlexCodec(params.Get("scopeName"))
	limType := strings.ToLower(strings.TrimSpace(params.Get("type")))
	name := strings.ToLower(strings.TrimSpace(params.Get("name")))
	val := strings.TrimSpace(params.Get("value"))
	if name == "" || val == "" {
		return
	}

	isGlobal := scopeName == "" || scopeName == "*"

	switch scope {
	case "", "videocodec":
		if isGlobal {
			applyGlobalPlexLimitation(cap, limType, name, val)
			return
		}
		if cap.VideoConstraints == nil {
			cap.VideoConstraints = make(map[string]playback.CodecConstraint)
		}
		c, existed := cap.VideoConstraints[scopeName]
		if !existed {
			// Inherit base HDR/DV defaults so adding a width/level limit does not
			// unintentionally disable HDR/DV on capable clients.
			c.SupportsHDR = cap.SupportsHDR
			c.SupportsDV = cap.SupportsDV
		}
		applyVideoCodecPlexLimitation(&c, cap, scopeName, limType, name, val)
		cap.VideoConstraints[scopeName] = c

	case "videoaudiocodec", "audiocodec":
		if name == "audio.channels" && limType == "upperbound" {
			if ch, err := strconv.Atoi(val); err == nil && ch > 0 {
				if isGlobal {
					if cap.MaxAudioChannels == 0 || ch < cap.MaxAudioChannels {
						cap.MaxAudioChannels = ch
					}
				} else {
					if cap.AudioConstraints == nil {
						cap.AudioConstraints = make(map[string]playback.CodecConstraint)
					}
					ac := cap.AudioConstraints[scopeName]
					if ac.MaxAudioChannels == 0 || ch < ac.MaxAudioChannels {
						ac.MaxAudioChannels = ch
					}
					cap.AudioConstraints[scopeName] = ac
				}
			}
		}
	}
}

func applyGlobalPlexLimitation(cap *playback.ClientCapability, limType, name, val string) {
	switch name {
	case "video.width":
		if limType == "upperbound" {
			if w, err := strconv.Atoi(val); err == nil && w > 0 && (cap.MaxWidth == 0 || w < cap.MaxWidth) {
				cap.MaxWidth = w
			}
		}
	case "video.height":
		if limType == "upperbound" {
			if h, err := strconv.Atoi(val); err == nil && h > 0 && (cap.MaxHeight == 0 || h < cap.MaxHeight) {
				cap.MaxHeight = h
			}
		}
	case "video.bitdepth":
		switch limType {
		case "upperbound":
			if bd, err := strconv.Atoi(val); err == nil && bd > 0 {
				cap.Supports10Bit = bd >= 10
			}
		case "notmatch":
			if bd, err := strconv.Atoi(val); err == nil && bd >= 10 {
				cap.Supports10Bit = false
			}
		}
	case "video.bitrate":
		if limType == "upperbound" {
			if kbps, err := strconv.ParseInt(val, 10, 64); err == nil && kbps > 0 {
				bps := kbps * 1000
				if cap.MaxBitrateBPS == 0 || bps < cap.MaxBitrateBPS {
					cap.MaxBitrateBPS = bps
				}
			}
		}
	case "video.level":
		if limType == "upperbound" {
			if maxW, maxH, ok := plexVideoLevelCeiling("h264", val); ok {
				if cap.MaxWidth == 0 || maxW < cap.MaxWidth {
					cap.MaxWidth = maxW
				}
				if cap.MaxHeight == 0 || maxH < cap.MaxHeight {
					cap.MaxHeight = maxH
				}
			}
		}
	case "video.colortrc", "video.hdr":
		lower := strings.ToLower(val)
		if limType == "notmatch" && (strings.Contains(lower, "smpte2084") || strings.Contains(lower, "arib-std-b67") || strings.Contains(lower, "pq") || strings.Contains(lower, "hlg") || strings.Contains(lower, "hdr")) {
			cap.SupportsHDR = false
		}
	case "video.dovipresent", "video.doviprofile":
		lower := strings.ToLower(val)
		if (limType == "notmatch" && (lower == "1" || lower == "true")) || (limType == "match" && (lower == "0" || lower == "false")) {
			cap.SupportsDV = false
		}
	}
}

func applyVideoCodecPlexLimitation(dst *playback.CodecConstraint, cap *playback.ClientCapability, codec, limType, name, val string) {
	switch name {
	case "video.width":
		if limType == "upperbound" {
			if w, err := strconv.Atoi(val); err == nil && w > 0 && (dst.MaxWidth == 0 || w < dst.MaxWidth) {
				dst.MaxWidth = w
			}
		}
	case "video.height":
		if limType == "upperbound" {
			if h, err := strconv.Atoi(val); err == nil && h > 0 && (dst.MaxHeight == 0 || h < dst.MaxHeight) {
				dst.MaxHeight = h
			}
		}
	case "video.bitdepth":
		switch limType {
		case "upperbound":
			if bd, err := strconv.Atoi(val); err == nil && bd > 0 && (dst.MaxBitDepth == 0 || bd < dst.MaxBitDepth) {
				dst.MaxBitDepth = bd
			}
		case "notmatch":
			if bd, err := strconv.Atoi(val); err == nil && bd >= 10 && (dst.MaxBitDepth == 0 || dst.MaxBitDepth > 8) {
				dst.MaxBitDepth = 8
			}
		}
	case "video.bitrate":
		if limType == "upperbound" {
			if kbps, err := strconv.ParseInt(val, 10, 64); err == nil && kbps > 0 {
				bps := kbps * 1000
				if cap.MaxBitrateBPS == 0 || bps < cap.MaxBitrateBPS {
					cap.MaxBitrateBPS = bps
				}
			}
		}
	case "video.level":
		if limType == "upperbound" {
			if maxW, maxH, ok := plexVideoLevelCeiling(codec, val); ok {
				if dst.MaxWidth == 0 || maxW < dst.MaxWidth {
					dst.MaxWidth = maxW
				}
				if dst.MaxHeight == 0 || maxH < dst.MaxHeight {
					dst.MaxHeight = maxH
				}
			}
		}
	case "video.colortrc", "video.hdr":
		lower := strings.ToLower(val)
		if limType == "notmatch" && (strings.Contains(lower, "smpte2084") || strings.Contains(lower, "arib-std-b67") || strings.Contains(lower, "pq") || strings.Contains(lower, "hlg") || strings.Contains(lower, "hdr")) {
			dst.SupportsHDR = false
		}
	case "video.dovipresent", "video.doviprofile":
		lower := strings.ToLower(val)
		if (limType == "notmatch" && (lower == "1" || lower == "true")) || (limType == "match" && (lower == "0" || lower == "false")) {
			dst.SupportsDV = false
		}
	}
}

func applyExtraTranscodeTargetCodec(cap *playback.ClientCapability, params url.Values) {
	pType := strings.ToLower(strings.TrimSpace(params.Get("type")))
	if pType != "" && pType != "videoprofile" {
		return
	}
	if vcs := splitCleanLowerCSV(params.Get("videoCodec")); len(vcs) > 0 {
		cap.VideoCodecs = appendUniqueLower(cap.VideoCodecs, vcs...)
	}
	if acs := splitCleanLowerCSV(params.Get("audioCodec")); len(acs) > 0 {
		cap.AudioCodecs = appendUniqueLower(cap.AudioCodecs, acs...)
	}
}

func plexVideoLevelCeiling(codec, val string) (int, int, bool) {
	lvl, err := strconv.Atoi(strings.TrimSpace(val))
	if err != nil || lvl <= 0 {
		return 0, 0, false
	}
	switch normalizePlexCodec(codec) {
	case "hevc":
		switch {
		case lvl <= 93:
			return 1280, 720, true
		case lvl <= 123:
			return 1920, 1080, true
		case lvl <= 153:
			return 3840, 2160, true
		default:
			return 0, 0, false
		}
	default:
		switch {
		case lvl <= 30:
			return 720, 576, true
		case lvl <= 31:
			return 1280, 720, true
		case lvl <= 42:
			return 1920, 1080, true
		case lvl <= 52:
			return 3840, 2160, true
		default:
			return 0, 0, false
		}
	}
}

func normalizePlexCodec(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "avc", "avc1":
		return "h264"
	case "h265", "hvc1", "hev1":
		return "hevc"
	case "matroska":
		return "mkv"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func splitCleanLowerCSV(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := normalizePlexCodec(p); s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

func appendUniqueLower(dst []string, vals ...string) []string {
	for _, v := range vals {
		nv := normalizePlexCodec(v)
		if nv != "" && !slices.Contains(dst, nv) {
			dst = append(dst, nv)
		}
	}
	return dst
}

func splitCleanCSV(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func parseOptionalInt64(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	return strconv.ParseInt(raw, 10, 64)
}

func parseOptionalFloat64(raw string) (float64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	return strconv.ParseFloat(raw, 64)
}

// rewriteRelativePlaylistURIs rewrites relative HLS playlist/map/segment URIs
// against basePath (e.g. "/media/v1/assets/101/remux/") so follow-up requests
// resolve directly to the stateless HMAC-verified mediaplane routes.
func rewriteRelativePlaylistURIs(playlist []byte, basePath string) []byte {
	if basePath == "" || len(playlist) == 0 {
		return playlist
	}
	if !strings.HasSuffix(basePath, "/") {
		basePath += "/"
	}

	lines := strings.Split(string(playlist), "\n")
	var out strings.Builder
	out.Grow(len(playlist) + len(lines)*len(basePath))

	for i, line := range lines {
		if i > 0 {
			out.WriteByte('\n')
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			out.WriteString(line)
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			out.WriteString(rewriteTagURI(line, basePath))
			continue
		}
		if strings.HasPrefix(trimmed, "/") || strings.Contains(trimmed, "://") {
			out.WriteString(line)
			continue
		}
		out.WriteString(basePath)
		out.WriteString(trimmed)
	}
	return []byte(out.String())
}

func rewriteTagURI(line, basePath string) string {
	const needle = `URI="`
	idx := strings.Index(line, needle)
	if idx < 0 {
		return line
	}
	valStart := idx + len(needle)
	endRel := strings.IndexByte(line[valStart:], '"')
	if endRel < 0 {
		return line
	}
	uri := line[valStart : valStart+endRel]
	if uri == "" || strings.HasPrefix(uri, "/") || strings.Contains(uri, "://") {
		return line
	}
	return line[:valStart] + basePath + uri + line[valStart+endRel:]
}

type bufferedResponseWriter struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func newBufferedResponseWriter() *bufferedResponseWriter {
	return &bufferedResponseWriter{header: make(http.Header)}
}

func (b *bufferedResponseWriter) Header() http.Header { return b.header }

func (b *bufferedResponseWriter) WriteHeader(code int) {
	if b.status == 0 {
		b.status = code
	}
}

func (b *bufferedResponseWriter) Write(p []byte) (int, error) {
	if b.status == 0 {
		b.status = http.StatusOK
	}
	return b.body.Write(p)
}

func writePlaybackPlanError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errInvalidTranscodeTarget):
		http.Error(w, "invalid transcode target", http.StatusBadRequest)
	case errors.Is(err, errTranscodeDisallowed), errors.Is(err, catalog.ErrForbidden):
		http.Error(w, "forbidden", http.StatusForbidden)
	case errors.Is(err, catalog.ErrNotFound):
		http.Error(w, "not found", http.StatusNotFound)
	default:
		http.Error(w, "internal server error", http.StatusInternalServerError)
	}
}

func writeMediaPlaneError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, mediaplane.ErrUnauthorized), errors.Is(err, mediaplane.ErrTicketRevoked):
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	case errors.Is(err, mediaplane.ErrForbidden):
		http.Error(w, "forbidden", http.StatusForbidden)
	case errors.Is(err, mediaplane.ErrAssetNotFound), errors.Is(err, mediaplane.ErrBlobNotFound),
		errors.Is(err, mediaplane.ErrTrackNotFound), errors.Is(err, mediaplane.ErrInvalidSegment):
		http.Error(w, "not found", http.StatusNotFound)
	case errors.Is(err, mediaplane.ErrInvalidRequest):
		http.Error(w, "bad request", http.StatusBadRequest)
	case errors.Is(err, mediaplane.ErrPoolExhausted), errors.Is(err, mediaplane.ErrNoTranscoder):
		w.Header().Set("Retry-After", "2")
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
	default:
		http.Error(w, "internal server error", http.StatusInternalServerError)
	}
}
