package emby

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/kernel/idcodec"
	"github.com/moooyo/goby/internal/kernel/subtitle"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
)

const (
	subtitleCacheControl = "private, max-age=86400"
	maxSubtitleBytes     = 64 << 20 // 64 MiB safety cap for in-memory subtitle conversion
)

// GET/HEAD /emby/Videos/{itemId}/{mediaSourceId}/Subtitles/{index}/Stream.{format}
// GET/HEAD /emby/Videos/{itemId}/{mediaSourceId}/Subtitles/{index}/{startPosTicks}/Stream.{format}
func (a *Adapter) handleVideoSubtitle(w http.ResponseWriter, r *http.Request) {
	if a.catalog == nil || (a.blobs == nil && a.mediaPlane == nil) {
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

	itemID, err := idcodec.ParseFlexibleID(r.PathValue("itemId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid itemId")
		return
	}
	mediaSourceID, err := idcodec.ParseFlexibleID(r.PathValue("mediaSourceId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid mediaSourceId")
		return
	}
	streamIndex, err := strconv.Atoi(strings.TrimSpace(r.PathValue("index")))
	if err != nil || streamIndex < 0 {
		writeEmbyError(w, http.StatusBadRequest, "invalid subtitle stream index")
		return
	}

	var subStream catalog.MediaStream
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
		detail, err := a.catalog.GetDetail(r.Context(), userAccessFromUser(p.User), itemID)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		var found bool
		subStream, found = findSubtitleStream(detail.Versions, mediaSourceID, streamIndex)
		if !found {
			writeEmbyError(w, http.StatusNotFound, "subtitle stream not found")
			return
		}
		if subStream.BlobKey == "" && (a.mediaPlane == nil || subStream.IsExternal || !isTextSubtitleCodec(subStream.Codec)) {
			writeEmbyError(w, http.StatusNotFound, "subtitle stream not found")
			return
		}
	} else if ticket.ExtractQueryParam(r.URL.RawQuery, ticket.QueryParam) != "" {
		if a.mediaPlane == nil {
			writeEmbyError(w, http.StatusServiceUnavailable, "media service unavailable")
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

		// Resolve subtitle blobKey and verify the object-bound HMAC + revocation
		// cache BEFORE touching identity.GetUser.
		detail, err := a.catalog.GetDetail(r.Context(), catalog.UserAccess{AllLibraries: true}, itemID)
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

		claims, err := a.mediaPlane.AuthorizeBlobRequest(r, subStream.BlobKey)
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
				return
			}
			writeMediaPlaneError(w, extractErr)
			return
		}
		out = extracted
	} else {
		raw, err := a.readBlobBytes(r.Context(), subStream.BlobKey)
		if err != nil {
			writeMediaPlaneError(w, err)
			return
		}

		srcCodec := normalizeSubtitleCodec(subStream.Codec)
		if srcCodec == "" {
			srcCodec = reqFmt
		}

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

	contentType := subtitle.ContentType(reqFmt)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", subtitleCacheControl)
	w.Header().Set("Content-Length", strconv.Itoa(len(out)))
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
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
// expiry via MediaPlane strictly before any catalog or identity lookup. Because
// b1 tickets bind their 128-bit HMAC to the full target BlobKey while carrying
// only an 8-char prefix in the token, full MAC and revocation verification runs
// immediately after resolving the target BlobKey.
func (a *Adapter) precheckBlobTicket(r *http.Request) bool {
	if a.mediaPlane == nil || r == nil || r.URL == nil {
		return false
	}
	tok := ticket.ExtractQueryParam(r.URL.RawQuery, ticket.QueryParam)
	if tok == "" {
		return false
	}
	blobPrefix, ok := extractBlobTicketPrefix(tok)
	if !ok {
		return false
	}
	// Pick a valid probe key whose prefix is guaranteed to differ from
	// blobPrefix so VerifyBlob runs full syntax, strict base64, live key-epoch,
	// and clock-expiry checks and returns ErrScopeMismatch (mediaplane.ErrForbidden)
	// only when all pre-MAC checks succeed.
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
		_, rest, ok = strings.Cut(rest, ".")
		if !ok {
			return "", false
		}
	}
	prefix, mac, ok := strings.Cut(rest, ".")
	if !ok || prefix == "" || len(prefix) > 8 || mac == "" || strings.IndexByte(mac, '.') >= 0 {
		return "", false
	}
	return prefix, true
}

func (a *Adapter) readBlobBytes(ctx context.Context, blobKey string) ([]byte, error) {
	if a.blobs != nil {
		rc, _, err := a.blobs.Get(ctx, blobKey)
		if err != nil {
			if errors.Is(err, blob.ErrNotFound) {
				return nil, mediaplane.ErrBlobNotFound
			}
			if errors.Is(err, blob.ErrInvalidKey) {
				return nil, mediaplane.ErrInvalidRequest
			}
			return nil, err
		}
		defer func() { _ = rc.Close() }()
		return io.ReadAll(io.LimitReader(rc, maxSubtitleBytes))
	}
	if a.mediaPlane != nil {
		capWriter := &blobCaptureWriter{header: make(http.Header)}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "/media/v1/blobs/"+blobKey, nil)
		if err != nil {
			return nil, err
		}
		if err := a.mediaPlane.ServeBlob(ctx, capWriter, req, blobKey); err != nil {
			return nil, err
		}
		return capWriter.buf.Bytes(), nil
	}
	return nil, mediaplane.ErrBlobNotFound
}

type blobCaptureWriter struct {
	header http.Header
	status int
	buf    bytes.Buffer
}

func (w *blobCaptureWriter) Header() http.Header { return w.header }

func (w *blobCaptureWriter) WriteHeader(statusCode int) {
	w.status = statusCode
}

func (w *blobCaptureWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.buf.Len()+len(p) > maxSubtitleBytes {
		return 0, errors.New("subtitle blob exceeds size limit")
	}
	return w.buf.Write(p)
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
	if norm == "vtt" {
		return "vtt"
	}
	if norm == "ass" || norm == "ssa" || norm == "srt" {
		for _, sp := range profiles {
			if !strings.EqualFold(strings.TrimSpace(sp.Method), "External") {
				continue
			}
			if !subtitleProfileMatchesContext(sp, subLang, container) {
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
		matched := false
		subLower := strings.ToLower(strings.TrimSpace(subLang))
		subDisp := subtitle.DisplayLanguage(subLower)
		for _, tok := range strings.FieldsFunc(rawLang, func(r rune) bool { return r == ',' || r == '|' }) {
			t := strings.ToLower(strings.TrimSpace(tok))
			if t == "" {
				continue
			}
			if t == "*" || t == "all" || t == subLower {
				matched = true
				break
			}
			if subDisp != "" && subtitle.DisplayLanguage(t) == subDisp {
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
		for _, tok := range strings.FieldsFunc(rawCont, func(r rune) bool { return r == ',' || r == '|' }) {
			c := normalizeEmbyContainer(tok)
			if c == "" {
				continue
			}
			if c == "*" || c == wantCont {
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
	switch strings.ToLower(strings.TrimSpace(c)) {
	case "matroska":
		return "mkv"
	default:
		return strings.ToLower(strings.TrimSpace(c))
	}
}

func buildSubtitleDisplayTitle(st catalog.MediaStream) string {
	base := strings.TrimSpace(st.Title)
	if base == "" {
		if lang := subtitle.DisplayLanguage(st.Language); lang != "" {
			base = lang
		} else if trimmedLang := strings.TrimSpace(st.Language); trimmedLang != "" {
			base = strings.ToUpper(trimmedLang)
		} else if codec := normalizeSubtitleCodec(st.Codec); codec != "" {
			base = strings.ToUpper(codec)
		} else {
			base = "Unknown"
		}
	}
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
	switch strings.ToLower(strings.TrimPrefix(strings.TrimSpace(codec), ".")) {
	case "srt", "subrip":
		return "srt"
	case "ass":
		return "ass"
	case "ssa":
		return "ssa"
	case "vtt", "webvtt":
		return "vtt"
	default:
		return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(codec), "."))
	}
}
