package emby

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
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
	} else if ticket.ExtractQueryParam(r.URL.RawQuery, ticket.QueryParam) != "" {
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
		// Resolve subtitle blobKey and verify the object-bound HMAC + revocation
		// cache BEFORE touching identity.GetUser.
		detail, err := a.catalog.GetDetailStatic(r.Context(), catalog.UserAccess{AllLibraries: true}, itemID)
		if err != nil {
			writeEmbyError(w, http.StatusUnauthorized, "invalid or expired ticket")
			return
		}
		var found bool
		subStream, found = findSubtitleStream(detail.Versions, mediaSourceID, streamIndex)
		if !found || subStream.BlobKey == "" {
			writeEmbyError(w, http.StatusUnauthorized, "invalid or expired ticket")
			return
		}
		u, ok := a.authorizeBlobTicketForUser(w, r, subStream.BlobKey)
		if !ok {
			return
		}
		if !userAccessFromUser(u).AllowsItem(&detail.ItemSummary) {
			writeEmbyError(w, http.StatusForbidden, "forbidden")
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

func (a *Adapter) mintSubtitleBlobTicket(principal identity.Principal, blobKey string) string {
	if a.mediaPlane == nil || principal.User.ID <= 0 || blobKey == "" {
		return ""
	}
	tok, _, err := a.mediaPlane.MintScopedBlobTicket(ticket.BlobClaims{
		UserID:        principal.User.ID,
		SessionID:     principal.SessionID,
		PolicyVersion: principal.User.PolicyVersion,
		AuthGen:       principal.User.AuthGen,
		BlobKey:       blobKey,
	}, a.ticketTTL)
	if err != nil {
		return ""
	}
	return tok
}

// precheckBlobTicket validates b1 blob-ticket syntax, key-epoch membership, and
// expiry via MediaPlane strictly before any catalog or identity lookup.
func (a *Adapter) precheckBlobTicket(r *http.Request) bool {
	if a.mediaPlane == nil || r == nil || r.URL == nil {
		return false
	}
	blobPrefix, ok := extractBlobTicketPrefix(ticket.ExtractQueryParam(r.URL.RawQuery, ticket.QueryParam))
	if !ok {
		return false
	}
	probeKey := "a"
	if blobPrefix == "a" {
		probeKey = "b"
	}
	_, err := a.mediaPlane.AuthorizeBlobRequest(r, probeKey)
	return errors.Is(err, mediaplane.ErrForbidden)
}

func extractBlobTicketPrefix(tok string) (string, bool) {
	rest, ok := strings.CutPrefix(tok, "b1.")
	if !ok {
		return "", false
	}
	// b1.<epoch>.<userID>.<sessionID>.<policyVer>.<authGen>.<expUnix>.<blobPrefix8>.<mac22>
	for range 6 {
		if _, rest, ok = strings.Cut(rest, "."); !ok {
			return "", false
		}
	}
	prefix, mac, ok := strings.Cut(rest, ".")
	if !ok || prefix == "" || len(prefix) > 8 || mac == "" || strings.IndexByte(mac, '.') >= 0 {
		return "", false
	}
	return prefix, true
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
