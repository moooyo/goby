package emby

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/kernel/idcodec"
	"github.com/moooyo/goby/internal/kernel/subtitle"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
)

const (
	subtitleCacheControl = "private, max-age=86400"
	maxSubtitleBytes     = 64 << 20 // 64 MiB safety cap for in-memory subtitle conversion
)

// GET/HEAD /emby/Videos/{itemId}/{mediaSourceId}/Subtitles/{index}/Stream.{format}
// GET/HEAD /emby/Videos/{itemId}/{mediaSourceId}/Subtitles/{index}/{startPosTicks}/Stream.{format}
func (a *Adapter) handleVideoSubtitle(w http.ResponseWriter, r *http.Request) {
	if a.catalog == nil || a.mediaPlane == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "subtitle service unavailable")
		return
	}

	streamFile := strings.ToLower(strings.TrimSpace(r.PathValue("streamFile")))
	format, ok := strings.CutPrefix(streamFile, "stream.")
	if !ok || format == "" {
		writeEmbyError(w, http.StatusNotFound, "not found")
		return
	}

	var startPosTicks int64
	if rawStart := strings.TrimSpace(r.PathValue("startPosTicks")); rawStart != "" {
		v, err := strconv.ParseInt(rawStart, 10, 64)
		if err != nil || v < 0 {
			writeEmbyError(w, http.StatusBadRequest, "invalid startPosTicks")
			return
		}
		startPosTicks = v
	}

	itemID, ok := parsePathID(w, r, "itemId", "itemId")
	if !ok {
		return
	}
	mediaSourceID, ok := parsePathID(w, r, "mediaSourceId", "mediaSourceId")
	if !ok {
		return
	}
	streamIndex, err := strconv.Atoi(strings.TrimSpace(r.PathValue("index")))
	if err != nil || streamIndex < 0 {
		writeEmbyError(w, http.StatusBadRequest, "invalid subtitle stream index")
		return
	}

	var subStream catalog.MediaStream
	if tok := extractEmbyToken(r); tok != "" {
		p, ok := a.resolveEmbyToken(w, r, tok)
		if !ok {
			return
		}
		detail, err := a.catalog.GetDetailStatic(r.Context(), userAccessFromUser(p.User), itemID)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		var found bool
		subStream, found = findSubtitleStream(detail.Versions, mediaSourceID, streamIndex)
		if !found || (subStream.BlobKey == "" && (subStream.IsExternal || !isTextSubtitleCodec(subStream.Codec))) {
			writeEmbyError(w, http.StatusNotFound, "subtitle stream not found")
			return
		}
	} else if ticketTok := ticket.ExtractQueryParam(r.URL.RawQuery, ticket.QueryParam); ticketTok != "" {
		if a.identity == nil {
			writeEmbyError(w, http.StatusServiceUnavailable, "identity service unavailable")
			return
		}
		var (
			u               identity.User
			suppliedBlobKey string
			ok              bool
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
			if claims.AssetID != mediaSourceID {
				writeEmbyError(w, http.StatusForbidden, "ticket scope mismatch")
				return
			}
			u, ok = a.verifyTicketUser(w, r, claims.UserID, claims.PolicyVersion, false)
			if !ok {
				return
			}
		}
		detail, err := a.catalog.GetDetailStatic(r.Context(), userAccessFromUser(u), itemID)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		var found bool
		subStream, found = findSubtitleStream(detail.Versions, mediaSourceID, streamIndex)
		if !found || subStream.BlobKey == "" {
			writeEmbyError(w, http.StatusNotFound, "subtitle stream not found")
			return
		}
		if suppliedBlobKey != "" && subStream.BlobKey != suppliedBlobKey {
			writeEmbyError(w, http.StatusForbidden, "ticket scope mismatch")
			return
		}
	} else {
		writeEmbyError(w, http.StatusUnauthorized, "missing authentication token")
		return
	}

	reqFmt := normalizeSubtitleCodec(format)
	switch reqFmt {
	case "vtt", "srt", "ass", "ssa":
	default:
		writeEmbyError(w, http.StatusUnsupportedMediaType, "unsupported subtitle format")
		return
	}

	var out []byte
	if subStream.BlobKey == "" {
		// On-the-fly pure-Go MKV text subtitle extraction fallback while background
		// extraction has not yet persisted a BlobStore key.
		extracted, _, extractErr := a.mediaPlane.ExtractEmbeddedSubtitle(r.Context(), mediaSourceID, streamIndex, reqFmt)
		if extractErr != nil {
			if errors.Is(extractErr, mediaplane.ErrTrackNotFound) {
				writeEmbyError(w, http.StatusNotFound, "subtitle stream not found")
			} else {
				writeMediaPlaneError(w, extractErr)
			}
			return
		}
		out = extracted
	} else {
		raw, err := a.readSubtitleBlobBytes(r.Context(), subStream.BlobKey, subStream.IsExternal)
		if err != nil {
			writeMediaPlaneError(w, err)
			return
		}
		srcCodec := firstNonEmpty(normalizeSubtitleCodec(subStream.Codec), reqFmt)
		if reqFmt == srcCodec && reqFmt != "vtt" {
			out = raw
		} else {
			converted, convErr := subtitle.Convert(srcCodec, reqFmt, raw)
			if convErr != nil {
				writeEmbyError(w, http.StatusUnsupportedMediaType, "unsupported subtitle conversion")
				return
			}
			out = converted
		}
	}

	if offsetMS := ticksToMS(startPosTicks); offsetMS > 0 {
		out = []byte(subtitle.ShiftTimestamps(string(out), reqFmt, offsetMS))
	}

	w.Header().Set("Content-Type", subtitle.ContentType(reqFmt))
	w.Header().Set("Cache-Control", subtitleCacheControl)
	w.Header().Set("Content-Length", strconv.Itoa(len(out)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(out)
	}
}

func (a *Adapter) mintSubtitleTicket(principal identity.Principal, itemID, assetID int64, streamIndex int32) string {
	if a.mediaPlane == nil || principal.User.ID <= 0 || itemID <= 0 || assetID <= 0 || streamIndex < 0 {
		return ""
	}
	tok, _, err := a.mediaPlane.MintAssetTicket(ticket.Claims{
		UserID:        principal.User.ID,
		SessionID:     principal.SessionID,
		AssetID:       assetID,
		PolicyVersion: principal.User.PolicyVersion,
		AuthGen:       principal.User.AuthGen,
		AllowedPrefix: fmt.Sprintf("/emby/videos/%s/%s/subtitles/%d/", idcodec.EncodeHex32(itemID), idcodec.EncodeHex32(assetID), streamIndex),
	}, a.ticketTTL)
	if err != nil {
		return ""
	}
	return tok
}

func (a *Adapter) readSubtitleBlobBytes(ctx context.Context, blobKey string, isExternal bool) ([]byte, error) {
	if a.mediaPlane == nil {
		return nil, mediaplane.ErrBlobNotFound
	}
	return a.mediaPlane.ReadSubtitleBlob(ctx, blobKey, isExternal, maxSubtitleBytes)
}

func findSubtitleStream(versions []catalog.MediaVersion, assetID int64, streamIndex int) (catalog.MediaStream, bool) {
	for _, v := range versions {
		for _, asset := range v.Assets {
			if asset.ID != assetID {
				continue
			}
			for _, st := range asset.Streams {
				if strings.EqualFold(st.Kind, "subtitle") && int(st.StreamIndex) == streamIndex {
					return st, true
				}
			}
			return catalog.MediaStream{}, false
		}
	}
	return catalog.MediaStream{}, false
}

// chooseExternalSubtitleFormat picks the delivery extension for an external
// subtitle stream based on the client's advertised SubtitleProfiles: prefer the
// original format (ass/ssa/srt) when the client explicitly advertises External
// support for it (honoring Language and Container constraints), otherwise fall
// back to WebVTT ("vtt").
func chooseExternalSubtitleFormat(storedCodec, subLang, container string, profiles []embySubtitleProfile) string {
	norm := normalizeSubtitleCodec(storedCodec)
	if norm == "ass" || norm == "ssa" || norm == "srt" {
		for _, sp := range profiles {
			if !strings.EqualFold(strings.TrimSpace(sp.Method), "External") ||
				!subtitleProfileMatchesContext(sp, subLang, container) {
				continue
			}
			pf := normalizeSubtitleCodec(sp.Format)
			if pf == norm || ((norm == "ass" || norm == "ssa") && (pf == "ass" || pf == "ssa")) {
				return norm
			}
		}
	}
	return "vtt"
}

func subtitleProfileMatchesContext(sp embySubtitleProfile, subLang, container string) bool {
	if rawLang := strings.TrimSpace(sp.Language); rawLang != "" && strings.TrimSpace(subLang) != "" {
		subLower := strings.ToLower(strings.TrimSpace(subLang))
		subDisp := subtitle.DisplayLanguage(subLower)
		matched := false
		for _, t := range splitListLower(rawLang) {
			if t == "*" || t == "all" || t == subLower || (subDisp != "" && subtitle.DisplayLanguage(t) == subDisp) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if rawCont := strings.TrimSpace(sp.Container); rawCont != "" && strings.TrimSpace(container) != "" {
		wantCont := normalizeEmbyContainer(container)
		matched := false
		for _, tok := range splitListLower(rawCont) {
			if c := normalizeEmbyContainer(tok); c == "*" || c == wantCont {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func normalizeEmbyContainer(c string) string {
	s := strings.ToLower(strings.TrimSpace(c))
	if s == "matroska" {
		return "mkv"
	}
	return s
}

func buildSubtitleDisplayTitle(st catalog.MediaStream) string {
	base := firstNonEmpty(
		st.Title,
		subtitle.DisplayLanguage(st.Language),
		strings.ToUpper(strings.TrimSpace(st.Language)),
		strings.ToUpper(normalizeSubtitleCodec(st.Codec)),
		"Unknown",
	)
	lowerBase := strings.ToLower(base)
	if st.IsForced && !strings.Contains(lowerBase, "forced") {
		base += " - Forced"
	}
	if st.IsDefault && !strings.Contains(lowerBase, "default") {
		base += " - Default"
	}
	return base
}

func isTextSubtitleCodec(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "pgs", "pgssub", "hdmv_pgs_subtitle", "dvdsub", "dvd_subtitle", "vobsub", "dvbsub", "dvb_subtitle", "xsub":
		return false
	default:
		return true
	}
}

func normalizeSubtitleCodec(codec string) string {
	s := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(codec), "."))
	switch s {
	case "subrip":
		return "srt"
	case "webvtt":
		return "vtt"
	default:
		return s
	}
}
