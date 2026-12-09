package plex

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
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

func (a *Adapter) handleUniversalTranscodeStart(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if a.cfg.Catalog == nil || a.cfg.MediaPlane == nil {
		http.Error(w, "playback services unavailable", http.StatusServiceUnavailable)
		return
	}

	access := userAccessFromPrincipal(principal)
	_, asset, plan, err := a.planUniversalTranscode(r.Context(), r, principal, access, true)
	if err != nil {
		writePlaybackPlanError(w, err)
		return
	}

	tok, _, err := a.cfg.MediaPlane.MintAssetTicket(ticket.Claims{
		UserID:        principal.User.ID,
		SessionID:     principal.SessionID,
		AssetID:       asset.ID,
		MediaRevision: asset.MediaRevision,
		PolicyVersion: principal.User.PolicyVersion,
	}, a.cfg.TicketTTL)
	if err != nil {
		http.Error(w, "failed to mint media ticket", http.StatusInternalServerError)
		return
	}

	rawQuery := ticket.QueryParam + "=" + url.QueryEscape(tok)
	if offsetSec, parseErr := parseOptionalFloat64(r.URL.Query().Get("offset")); parseErr == nil && offsetSec > 0 {
		rawQuery += "&start_ms=" + strconv.FormatInt(int64(offsetSec*1000), 10)
	}

	// Delegate in-process to mediaplane.Service (zero HTTP 302 redirects).
	buf := newBufferedResponseWriter()
	var basePath string
	var serveErr error

	switch plan.Tier {
	case playback.TierDirectPlay, playback.TierCMAFRemux:
		basePath = fmt.Sprintf("/media/v1/assets/%d/remux/", asset.ID)
		serveErr = a.cfg.MediaPlane.ServeRemuxMaster(r.Context(), buf, r, asset.ID, rawQuery)
	case playback.TierDemuxedHybrid:
		basePath = fmt.Sprintf("/media/v1/assets/%d/hybrid/%s/", asset.ID, plan.ProfileHash)
		serveErr = a.cfg.MediaPlane.ServeHybridMaster(r.Context(), buf, r, asset.ID, plan.ProfileHash, rawQuery)
	default:
		basePath = fmt.Sprintf("/media/v1/assets/%d/transcode/%s/", asset.ID, plan.ProfileHash)
		serveErr = a.cfg.MediaPlane.ServeTranscodePlaylist(r.Context(), buf, r, asset.ID, plan.ProfileHash, rawQuery)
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
	detail, _, plan, err := a.planUniversalTranscode(r.Context(), r, principal, access, false)
	if err != nil {
		writePlaybackPlanError(w, err)
		return
	}

	w.Header().Set("X-Goby-Playback-Tier", string(plan.Tier))
	meta := a.detailToPlexMetadata(r.Context(), access, detail)
	writeContainer(w, r, MediaContainer{
		Size:       1,
		Identifier: "com.plexapp.plugins.library",
		Metadata:   []PlexMetadata{meta},
	})
}

func (a *Adapter) handlePartFile(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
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

	access := userAccessFromPrincipal(principal)

	var owningItemID int64
	var owningLibID int64
	if a.cfg.AssetItemID != nil {
		if id, ok := a.cfg.AssetItemID(r.Context(), assetID); ok && id > 0 {
			owningItemID = id
		}
	}
	if owningItemID <= 0 {
		meta, metaErr := a.cfg.MediaPlane.ResolveAssetMeta(r.Context(), assetID)
		if metaErr != nil {
			writeMediaPlaneError(w, metaErr)
			return
		}
		owningItemID = meta.ItemID
		owningLibID = meta.LibraryID
	}
	if owningLibID <= 0 && a.cfg.AssetLibraryID != nil {
		if libID, ok := a.cfg.AssetLibraryID(r.Context(), assetID); ok && libID > 0 {
			owningLibID = libID
		}
	}
	if owningLibID > 0 && !access.AllowsLibrary(owningLibID) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}

	// If the caller also supplied ?ratingKey=, ensure it refers to the same owning
	// item so a restricted client cannot substitute an allowed ratingKey.
	if rawRK := strings.TrimSpace(r.URL.Query().Get("ratingKey")); rawRK != "" {
		rkItemID, rkErr := parseRatingKey(rawRK)
		if rkErr != nil {
			http.Error(w, "invalid ratingKey", http.StatusBadRequest)
			return
		}
		if owningItemID > 0 && rkItemID != owningItemID {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if owningItemID <= 0 {
			owningItemID = rkItemID
		}
	}

	if owningItemID <= 0 {
		// Fail closed: cannot verify owning item's library grants, parental rating, or blocked tags.
		http.Error(w, "forbidden", http.StatusForbidden)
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
) (*catalog.ItemDetail, catalog.MediaAsset, playback.MediaPlan, error) {
	q := r.URL.Query()
	rawTarget := strings.TrimSpace(q.Get("path"))
	if rawTarget == "" {
		rawTarget = strings.TrimSpace(q.Get("ratingKey"))
	}
	itemID, err := parseRatingKey(rawTarget)
	if err != nil {
		return nil, catalog.MediaAsset{}, playback.MediaPlan{}, errInvalidTranscodeTarget
	}

	detail, err := a.cfg.Catalog.GetDetail(ctx, access, itemID)
	if err != nil {
		return nil, catalog.MediaAsset{}, playback.MediaPlan{}, err
	}

	mediaIndex := parseIntParam(r, "", "mediaIndex", 0)
	partIndex := parseIntParam(r, "", "partIndex", 0)
	asset, ok := selectAsset(detail, mediaIndex, partIndex)
	if !ok {
		return nil, catalog.MediaAsset{}, playback.MediaPlan{}, catalog.ErrNotFound
	}

	cap := buildClientCapability(r, preferCMAFHLS)
	desc := assetToDescriptor(asset)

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

	planStart := time.Now()
	plan, err := playback.Plan(playback.PlanRequest{
		Asset:             desc,
		Client:            cap,
		PreferredAudioIdx: prefAudio,
		PreferredSubIdx:   prefSub,
		UserMaxBitrateBPS: principal.User.MaxBitrateBPS,
		AllowTranscode:    principal.User.AllowTranscode,
	})
	if err != nil {
		return nil, catalog.MediaAsset{}, playback.MediaPlan{}, fmt.Errorf("%w: %v", errTranscodeDisallowed, err)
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
	if a.cfg.MediaPlane != nil && (plan.Tier == playback.TierDemuxedHybrid || plan.Tier == playback.TierWindowTranscode) {
		burnSubIdx := -1
		if plan.SubtitleDelivery == playback.SubtitleBurnIn {
			burnSubIdx = plan.SelectedSubIdx
		}
		a.cfg.MediaPlane.RegisterTranscodeSpec(plan.ProfileHash, mediaplane.TranscodeSpec{
			VideoCodec:       plan.TargetVideoCodec,
			AudioCodec:       plan.TargetAudioCodec,
			TargetWidth:      plan.TargetWidth,
			TargetHeight:     plan.TargetHeight,
			VideoBitrateBPS:  plan.TargetBitrateBPS,
			AudioChannels:    plan.TargetChannels,
			TargetBitDepth:   plan.TargetBitDepth,
			ToneMapSDR:       plan.ToneMapSDR,
			SelectedAudioIdx: plan.SelectedAudioIdx,
			BurnSubtitleIdx:  burnSubIdx,
		})
	}
	return detail, asset, plan, nil
}

func selectAsset(detail *catalog.ItemDetail, mediaIndex, partIndex int) (catalog.MediaAsset, bool) {
	if detail == nil || len(detail.Versions) == 0 {
		return catalog.MediaAsset{}, false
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
		return catalog.MediaAsset{}, false
	}
	if partIndex < 0 || partIndex >= len(ver.Assets) {
		partIndex = 0
	}
	return ver.Assets[partIndex], true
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

	return cap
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
