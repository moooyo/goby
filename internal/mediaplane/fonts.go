package mediaplane

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/kernel/singleflight"
	"github.com/moooyo/goby/internal/kernel/subtitle"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/segcache"
)

const (
	fontSubsetCacheVersion = "v1"

	maxFontSubsetInputBytes  = 128 << 20 // 128 MiB cap (covers large CJK TTC collections)
	maxFontSubsetSubBytes    = 16 << 20  // 16 MiB cap for ASS script parsing
	maxFontSubsetFaceIndex   = 64
	defaultFontFlightTimeout = 30 * time.Second

	defaultFontSubsetL1Entries = 512
	defaultFontSubsetL1Bytes   = 32 << 20 // 32 MiB L1 in-memory LRU for subsetted fonts
	defaultASSAnalysisEntries  = 256
	defaultSFNTNameEntries     = 512
)

// ExternalFontSubsetter offloads cold-path OpenType/TrueType/TTC subsetting and
// WOFF2 compression to the isolated Rust CPU helper pool on L1+L2 cache misses.
// Returning an error causes Service.ServeSubtitleFont to transparently fall back
// to serving the original embedded font blob.
type ExternalFontSubsetter func(
	ctx context.Context,
	src []byte,
	faceIndex uint32,
	codepoints []uint32,
	outputFormat string,
) (subset []byte, contentType string, err error)

type cachedFontSubset struct {
	key         string
	data        []byte
	contentType string
	etag        string
}

type sfntNameEntry struct {
	key   string
	faces []subtitle.FontFaceNames
	valid bool
}

type assAnalysisEntry struct {
	key      string
	analysis subtitle.ASSFontAnalysis
}

type fontService struct {
	mu          sync.RWMutex
	subsetter   ExternalFontSubsetter
	subsetGroup *singleflight.Group[string, cachedFontSubset]
	assGroup    *singleflight.Group[string, subtitle.ASSFontAnalysis]
	sfntGroup   *singleflight.Group[string, sfntNameEntry]

	// Bounded L1 LRU for subsetted font payloads.
	l1Mu      sync.Mutex
	l1MaxEnt  int
	l1MaxByte int64
	l1Bytes   int64
	l1Map     map[string]*list.Element
	l1Order   *list.List

	// Bounded LRU for parsed ASS font/codepoint analyses (keyed by subtitle blobKey).
	assMu    sync.Mutex
	assMax   int
	assMap   map[string]*list.Element
	assOrder *list.List

	// Bounded LRU for immutable SFNT/TTC name-table metadata (keyed by font blobKey).
	sfntMu    sync.Mutex
	sfntMax   int
	sfntMap   map[string]*list.Element
	sfntOrder *list.List
}

func newFontService() *fontService {
	return &fontService{
		subsetGroup: singleflight.New[string, cachedFontSubset](defaultFontFlightTimeout),
		assGroup:    singleflight.New[string, subtitle.ASSFontAnalysis](defaultFontFlightTimeout),
		sfntGroup:   singleflight.New[string, sfntNameEntry](defaultFontFlightTimeout),
		l1MaxEnt:    defaultFontSubsetL1Entries,
		l1MaxByte:   defaultFontSubsetL1Bytes,
		l1Map:       make(map[string]*list.Element, 64),
		l1Order:     list.New(),
		assMax:      defaultASSAnalysisEntries,
		assMap:      make(map[string]*list.Element, 64),
		assOrder:    list.New(),
		sfntMax:     defaultSFNTNameEntries,
		sfntMap:     make(map[string]*list.Element, 64),
		sfntOrder:   list.New(),
	}
}

func (fs *fontService) setSubsetter(fn ExternalFontSubsetter) {
	fs.mu.Lock()
	fs.subsetter = fn
	fs.mu.Unlock()
}

func (fs *fontService) getSubsetter() ExternalFontSubsetter {
	fs.mu.RLock()
	fn := fs.subsetter
	fs.mu.RUnlock()
	return fn
}

func (fs *fontService) getL1(key string) (cachedFontSubset, bool) {
	fs.l1Mu.Lock()
	defer fs.l1Mu.Unlock()
	el, ok := fs.l1Map[key]
	if !ok {
		return cachedFontSubset{}, false
	}
	fs.l1Order.MoveToFront(el)
	return el.Value.(cachedFontSubset), true
}

func (fs *fontService) putL1(entry cachedFontSubset) {
	size := int64(len(entry.data))
	if size <= 0 || size > fs.l1MaxByte {
		return
	}
	fs.l1Mu.Lock()
	defer fs.l1Mu.Unlock()
	if el, ok := fs.l1Map[entry.key]; ok {
		old := el.Value.(cachedFontSubset)
		fs.l1Bytes -= int64(len(old.data))
		el.Value = entry
		fs.l1Bytes += size
		fs.l1Order.MoveToFront(el)
	} else {
		el := fs.l1Order.PushFront(entry)
		fs.l1Map[entry.key] = el
		fs.l1Bytes += size
	}
	for fs.l1Order.Len() > fs.l1MaxEnt || fs.l1Bytes > fs.l1MaxByte {
		back := fs.l1Order.Back()
		if back == nil {
			break
		}
		fs.l1Order.Remove(back)
		ev := back.Value.(cachedFontSubset)
		delete(fs.l1Map, ev.key)
		fs.l1Bytes -= int64(len(ev.data))
	}
}

func (fs *fontService) getASS(blobKey string) (subtitle.ASSFontAnalysis, bool) {
	fs.assMu.Lock()
	defer fs.assMu.Unlock()
	el, ok := fs.assMap[blobKey]
	if !ok {
		return subtitle.ASSFontAnalysis{}, false
	}
	fs.assOrder.MoveToFront(el)
	return el.Value.(assAnalysisEntry).analysis, true
}

func (fs *fontService) putASS(blobKey string, analysis subtitle.ASSFontAnalysis) {
	fs.assMu.Lock()
	defer fs.assMu.Unlock()
	entry := assAnalysisEntry{key: blobKey, analysis: analysis}
	if el, ok := fs.assMap[blobKey]; ok {
		el.Value = entry
		fs.assOrder.MoveToFront(el)
		return
	}
	el := fs.assOrder.PushFront(entry)
	fs.assMap[blobKey] = el
	for fs.assOrder.Len() > fs.assMax {
		back := fs.assOrder.Back()
		if back == nil {
			break
		}
		fs.assOrder.Remove(back)
		ev := back.Value.(assAnalysisEntry)
		delete(fs.assMap, ev.key)
	}
}

func (fs *fontService) getSFNT(blobKey string) (sfntNameEntry, bool) {
	fs.sfntMu.Lock()
	defer fs.sfntMu.Unlock()
	el, ok := fs.sfntMap[blobKey]
	if !ok {
		return sfntNameEntry{}, false
	}
	fs.sfntOrder.MoveToFront(el)
	return el.Value.(sfntNameEntry), true
}

func (fs *fontService) putSFNT(entry sfntNameEntry) {
	fs.sfntMu.Lock()
	defer fs.sfntMu.Unlock()
	if el, ok := fs.sfntMap[entry.key]; ok {
		el.Value = entry
		fs.sfntOrder.MoveToFront(el)
		return
	}
	el := fs.sfntOrder.PushFront(entry)
	fs.sfntMap[entry.key] = el
	for fs.sfntOrder.Len() > fs.sfntMax {
		back := fs.sfntOrder.Back()
		if back == nil {
			break
		}
		fs.sfntOrder.Remove(back)
		ev := back.Value.(sfntNameEntry)
		delete(fs.sfntMap, ev.key)
	}
}

// SetExternalFontSubsetter attaches an out-of-process Rust CPU-pool font
// subsetter (HarfBuzz hb_subset + WOFF2) invoked on L1+L2 cache misses for
// per-track ASS font delivery.
func (s *Service) SetExternalFontSubsetter(fn ExternalFontSubsetter) {
	if s == nil || s.fonts == nil {
		return
	}
	s.fonts.setSubsetter(fn)
}

func isASSSubtitleCodec(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "ass", "ssa":
		return true
	default:
		return false
	}
}

// IsFontAttachment reports whether an embedded attachment carries a font file
// based on its MIME type or filename extension.
func IsFontAttachment(filename, mimeType string) bool {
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
	switch strings.ToLower(filepath.Ext(strings.TrimSpace(filename))) {
	case ".ttf", ".otf", ".ttc", ".woff", ".woff2":
		return true
	default:
		return false
	}
}

func fontSubsetCacheKey(fontBlobKey string, faceIndex uint32, codepointsHash string) (key, digest, etag string) {
	h := sha256.Sum256([]byte(fontSubsetCacheVersion + ":" + fontBlobKey + ":" + strconv.FormatUint(uint64(faceIndex), 10) + ":" + codepointsHash))
	digest = hex.EncodeToString(h[:16])
	key = "fontsubset:" + fontSubsetCacheVersion + ":" + fontBlobKey + ":f" + strconv.FormatUint(uint64(faceIndex), 10) + ":" + digest
	etag = `"fsub-` + digest + `"`
	return key, digest, etag
}

func encodeFontL2(contentType string, data []byte) []byte {
	ct := []byte(contentType)
	if len(ct) > 255 {
		ct = ct[:255]
	}
	buf := make([]byte, 2+len(ct)+len(data))
	binary.BigEndian.PutUint16(buf[0:2], uint16(len(ct)))
	copy(buf[2:2+len(ct)], ct)
	copy(buf[2+len(ct):], data)
	return buf
}

func decodeFontL2(raw []byte) (contentType string, data []byte, ok bool) {
	if len(raw) < 3 {
		return "", nil, false
	}
	ctLen := int(binary.BigEndian.Uint16(raw[0:2]))
	if ctLen <= 0 || 2+ctLen >= len(raw) {
		return "", nil, false
	}
	return string(raw[2 : 2+ctLen]), raw[2+ctLen:], true
}

func (s *Service) analyzeSubtitleASS(ctx context.Context, asset AssetMeta, sub SubtitleMeta) (subtitle.ASSFontAnalysis, error) {
	if sub.BlobKey != "" {
		if cached, ok := s.fonts.getASS(sub.BlobKey); ok {
			return cached, nil
		}
		if !s.hasSubtitleBlobStore(sub.IsExternal) {
			return subtitle.ASSFontAnalysis{}, ErrBlobNotFound
		}
		return s.fonts.assGroup.Do(ctx, sub.BlobKey, func(fctx context.Context) (subtitle.ASSFontAnalysis, error) {
			if cached, ok := s.fonts.getASS(sub.BlobKey); ok {
				return cached, nil
			}
			rc, _, err := s.openSubtitleBlob(fctx, sub.BlobKey, sub.IsExternal)
			if err != nil {
				return subtitle.ASSFontAnalysis{}, err
			}
			defer func() { _ = rc.Close() }()
			raw, err := io.ReadAll(io.LimitReader(rc, maxFontSubsetSubBytes+1))
			if err != nil {
				return subtitle.ASSFontAnalysis{}, err
			}
			if len(raw) > maxFontSubsetSubBytes {
				return subtitle.ASSFontAnalysis{}, fmt.Errorf("%w: subtitle script too large", ErrInvalidRequest)
			}
			analysis := subtitle.AnalyzeASS(raw)
			s.fonts.putASS(sub.BlobKey, analysis)
			return analysis, nil
		})
	}

	// Unextracted embedded ASS fallback: extract on demand via existing MKV path.
	raw, _, err := s.ExtractEmbeddedSubtitle(ctx, asset.AssetID, sub.Index, "ass")
	if err != nil {
		return subtitle.ASSFontAnalysis{}, err
	}
	return subtitle.AnalyzeASS(raw), nil
}

func (s *Service) inspectFontAttachmentNames(ctx context.Context, blobKey string) (sfntNameEntry, error) {
	if cached, ok := s.fonts.getSFNT(blobKey); ok {
		return cached, nil
	}
	if s.derivedBlobs == nil {
		return sfntNameEntry{key: blobKey}, ErrBlobNotFound
	}
	return s.fonts.sfntGroup.Do(ctx, blobKey, func(fctx context.Context) (sfntNameEntry, error) {
		if cached, ok := s.fonts.getSFNT(blobKey); ok {
			return cached, nil
		}
		rc, size, err := s.derivedBlobs.Get(fctx, blobKey)
		if err != nil {
			return sfntNameEntry{key: blobKey}, mapBlobError(err)
		}
		defer func() { _ = rc.Close() }()
		if size > maxFontSubsetInputBytes {
			entry := sfntNameEntry{key: blobKey, valid: false}
			s.fonts.putSFNT(entry)
			return entry, nil
		}
		raw, err := io.ReadAll(io.LimitReader(rc, maxFontSubsetInputBytes+1))
		if err != nil {
			return sfntNameEntry{key: blobKey}, err
		}
		faces, valid := subtitle.ParseSFNTNames(raw)
		entry := sfntNameEntry{key: blobKey, faces: faces, valid: valid}
		s.fonts.putSFNT(entry)
		return entry, nil
	})
}

func buildSubtitleFontURL(assetID int64, subIdx int, blobKey string, faceIndex uint32, assetTicket string) string {
	u := fmt.Sprintf("/media/v1/assets/%d/sub/%d/fonts/%s?", assetID, subIdx, blobKey)
	if faceIndex > 0 {
		u += "face=" + strconv.FormatUint(uint64(faceIndex), 10) + "&"
	}
	return u + ticket.QueryParam + "=" + url.QueryEscape(assetTicket)
}

// PlanSubtitleFontURLs returns the signed per-track /media/v1 font URLs for an
// ASS/SSA subtitle track. Embedded asset font attachments take precedence; any
// referenced font families not satisfied by embedded attachments automatically
// fall back to the optional SharedFontLibrary (GOBY_FONT_DIR) and are served
// through the same subsetting + WOFF2 pipeline.
func (s *Service) PlanSubtitleFontURLs(
	ctx context.Context,
	asset AssetMeta,
	sub SubtitleMeta,
	assetTicket string,
) []string {
	if s == nil || !isASSSubtitleCodec(sub.Codec) || assetTicket == "" ||
		(len(asset.Attachments) == 0 && (s.sharedFonts == nil || s.sharedFonts.Count() == 0)) {
		return nil
	}

	// Collect deduplicated font attachments preserving attachment order.
	fontAtts := make([]AttachmentMeta, 0, len(asset.Attachments))
	seen := make(map[string]struct{}, len(asset.Attachments))
	for _, att := range asset.Attachments {
		if att.BlobKey == "" || !IsFontAttachment(att.Filename, att.MimeType) {
			continue
		}
		if _, dup := seen[att.BlobKey]; dup {
			continue
		}
		seen[att.BlobKey] = struct{}{}
		fontAtts = append(fontAtts, att)
	}

	allFallback := func() []string {
		if len(fontAtts) == 0 {
			return nil
		}
		urls := make([]string, 0, len(fontAtts))
		for _, att := range fontAtts {
			urls = append(urls, buildSubtitleFontURL(asset.AssetID, sub.Index, att.BlobKey, 0, assetTicket))
		}
		return urls
	}

	// Only attempt SFNT filtering & shared-font lookup when the subtitle is
	// stored in BlobStore so session creation stays sub-millisecond.
	if sub.BlobKey == "" || !s.hasSubtitleBlobStore(sub.IsExternal) {
		return allFallback()
	}

	analysis, err := s.analyzeSubtitleASS(ctx, asset, sub)
	if err != nil || len(analysis.ReferencedFonts) == 0 {
		return allFallback()
	}

	type fontSelection struct {
		blobKey   string
		faceIndex uint32
	}
	var matchedSFNT []fontSelection
	var nonSFNT []fontSelection
	satisfiedNames := make(map[string]struct{}, len(analysis.ReferencedFonts))

	for _, att := range fontAtts {
		entry, iErr := s.inspectFontAttachmentNames(ctx, att.BlobKey)
		if iErr != nil || !entry.valid {
			// Non-SFNT (e.g. already WOFF/WOFF2) or unreadable: retain safely.
			nonSFNT = append(nonSFNT, fontSelection{blobKey: att.BlobKey, faceIndex: 0})
			continue
		}
		faces := subtitle.MatchReferencedFontFaces(entry.faces, att.Filename, analysis.ReferencedFonts)
		for _, fi := range faces {
			matchedSFNT = append(matchedSFNT, fontSelection{blobKey: att.BlobKey, faceIndex: fi})
			for _, f := range entry.faces {
				if f.FaceIndex == fi {
					for _, n := range f.Names {
						if norm := subtitle.NormalizeASSFontName(n); norm != "" {
							satisfiedNames[norm] = struct{}{}
						}
					}
				}
			}
		}
		if len(faces) > 0 && len(entry.faces) <= 1 {
			stem := strings.TrimSuffix(filepath.Base(att.Filename), filepath.Ext(att.Filename))
			if norm := subtitle.NormalizeASSFontName(stem); norm != "" {
				satisfiedNames[norm] = struct{}{}
			}
		}
	}

	// Look up any remaining unmatched referenced font families in the shared font library.
	var matchedShared []fontSelection
	if s.sharedFonts != nil && s.sharedFonts.Count() > 0 {
		unmatched := make([]string, 0, len(analysis.ReferencedFonts))
		for _, rf := range analysis.ReferencedFonts {
			norm := subtitle.NormalizeASSFontName(rf)
			if norm == "" {
				continue
			}
			if _, ok := satisfiedNames[norm]; !ok {
				unmatched = append(unmatched, rf)
			}
		}
		for _, m := range s.sharedFonts.MatchReferencedFonts(unmatched) {
			matchedShared = append(matchedShared, fontSelection{blobKey: m.Key, faceIndex: m.FaceIndex})
		}
	}

	// Fail-safe: if asset has embedded font attachments but none matched by SFNT
	// name (e.g. unusual alias), retain all embedded attachments alongside any
	// matched shared fonts so JASSUB never loses an embedded font.
	if len(fontAtts) > 0 && len(matchedSFNT) == 0 {
		out := allFallback()
		for _, sel := range matchedShared {
			out = append(out, buildSubtitleFontURL(asset.AssetID, sub.Index, sel.blobKey, sel.faceIndex, assetTicket))
		}
		return out
	}

	total := len(matchedSFNT) + len(nonSFNT) + len(matchedShared)
	if total == 0 {
		return nil
	}
	out := make([]string, 0, total)
	for _, sel := range matchedSFNT {
		out = append(out, buildSubtitleFontURL(asset.AssetID, sub.Index, sel.blobKey, sel.faceIndex, assetTicket))
	}
	for _, sel := range nonSFNT {
		out = append(out, buildSubtitleFontURL(asset.AssetID, sub.Index, sel.blobKey, sel.faceIndex, assetTicket))
	}
	for _, sel := range matchedShared {
		out = append(out, buildSubtitleFontURL(asset.AssetID, sub.Index, sel.blobKey, sel.faceIndex, assetTicket))
	}
	return out
}

// ServeSubtitleFont serves a per-track subsetted (and WOFF2-compressed) font
// for an ASS/SSA subtitle track (from either an asset's embedded attachment or
// the shared font library) with L1+L2 caching, singleflight coalescing, strong
// ETag / 304 support, and transparent passthrough on any error or when no
// subsetter is available.
func (s *Service) ServeSubtitleFont(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	assetID int64,
	track string,
	fontBlobKey string,
	faceIndex uint32,
) error {
	isShared := IsSharedFontKey(fontBlobKey)
	if (!isShared && !blob.IsValidKey(fontBlobKey)) || faceIndex >= maxFontSubsetFaceIndex {
		return fmt.Errorf("%w: invalid font request", ErrInvalidRequest)
	}
	subIdx, err := parseSubtitleTrackIndex(track)
	if err != nil {
		return err
	}
	asset, err := s.resolveAssetMeta(ctx, assetID)
	if err != nil {
		return err
	}

	if isShared {
		if s.sharedFonts == nil {
			return ErrBlobNotFound
		}
		if _, ok := s.sharedFonts.LookupKey(fontBlobKey); !ok {
			return ErrBlobNotFound
		}
	} else {
		// Enforce attachment membership on this asset to prevent arbitrary blob reads.
		var foundAtt *AttachmentMeta
		for i := range asset.Attachments {
			if asset.Attachments[i].BlobKey == fontBlobKey &&
				IsFontAttachment(asset.Attachments[i].Filename, asset.Attachments[i].MimeType) {
				foundAtt = &asset.Attachments[i]
				break
			}
		}
		if foundAtt == nil {
			return ErrBlobNotFound
		}
	}

	readOriginalFont := func(rctx context.Context) ([]byte, error) {
		if isShared {
			data, _, rErr := s.sharedFonts.ReadFont(fontBlobKey)
			return data, rErr
		}
		if s.derivedBlobs == nil {
			return nil, ErrBlobNotFound
		}
		rc, size, gErr := s.derivedBlobs.Get(rctx, fontBlobKey)
		if gErr != nil {
			return nil, mapBlobError(gErr)
		}
		if size > maxFontSubsetInputBytes {
			_ = rc.Close()
			return nil, errors.New("font exceeds subsetting size cap")
		}
		rawFont, rErr := io.ReadAll(io.LimitReader(rc, maxFontSubsetInputBytes+1))
		_ = rc.Close()
		if rErr != nil {
			return nil, rErr
		}
		if len(rawFont) == 0 || len(rawFont) > maxFontSubsetInputBytes {
			return nil, errors.New("invalid font byte length")
		}
		return rawFont, nil
	}

	passthrough := func() error {
		w.Header().Set("X-Goby-Font-Subset", "passthrough")
		if !isShared {
			return s.ServeDerivedBlob(ctx, w, r, fontBlobKey)
		}
		raw, rErr := readOriginalFont(ctx)
		if rErr != nil {
			return rErr
		}
		etag := `"` + fontBlobKey + `"`
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", cacheControlImmutable)
		w.Header().Set("Content-Type", detectBlobContentType(raw))
		w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
		if ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
			w.WriteHeader(http.StatusNotModified)
			return nil
		}
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return nil
		}
		w.WriteHeader(http.StatusOK)
		_, wErr := w.Write(raw)
		return wErr
	}

	var foundSub *SubtitleMeta
	for i := range asset.Subtitles {
		if asset.Subtitles[i].Index == subIdx {
			foundSub = &asset.Subtitles[i]
			break
		}
	}
	if foundSub == nil || !isASSSubtitleCodec(foundSub.Codec) {
		return passthrough()
	}

	subsetter := s.fonts.getSubsetter()
	if subsetter == nil || (!isShared && s.derivedBlobs == nil) {
		return passthrough()
	}

	analysis, err := s.analyzeSubtitleASS(ctx, asset, *foundSub)
	if err != nil || len(analysis.Codepoints) == 0 {
		return passthrough()
	}

	cacheKey, digest, etag := fontSubsetCacheKey(fontBlobKey, faceIndex, analysis.CodepointsHash)
	l2AssetID := asset.AssetID
	l2MediaRev := asset.MediaRevision
	if isShared {
		// Cross-asset L2 reuse for identical (sharedFont, face, codepointsHash) subsets.
		l2AssetID = 0
		l2MediaRev = 0
	}
	l2Key := segcache.SegmentKey{
		AssetID:       l2AssetID,
		MediaRevision: l2MediaRev,
		ProfileHash:   "fsub" + fontSubsetCacheVersion + "-" + digest,
		Track:         "font",
		Index:         int(faceIndex),
	}

	// Fast-path 304 when client already holds this exact subset ETag.
	if ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", cacheControlImmutable)
		w.Header().Set("X-Goby-Font-Subset", "hit")
		w.WriteHeader(http.StatusNotModified)
		return nil
	}

	// L1 in-memory LRU check.
	if entry, ok := s.fonts.getL1(cacheKey); ok {
		return writeSubsetFontResponse(w, r, entry, "hit")
	}

	// L2 isolated cache check.
	if s.imageL2 != nil {
		if raw, gErr := s.imageL2.Get(ctx, l2Key); gErr == nil {
			if ct, data, decOK := decodeFontL2(raw); decOK {
				entry := cachedFontSubset{
					key:         cacheKey,
					data:        data,
					contentType: ct,
					etag:        etag,
				}
				s.fonts.putL1(entry)
				return writeSubsetFontResponse(w, r, entry, "hit")
			}
		}
	}

	// Cold miss: coalesce concurrent subsetting requests per (font, face, codepoints).
	entry, err := s.fonts.subsetGroup.Do(ctx, cacheKey, func(fctx context.Context) (cachedFontSubset, error) {
		if e, ok := s.fonts.getL1(cacheKey); ok {
			return e, nil
		}
		if s.imageL2 != nil {
			if raw, gErr := s.imageL2.Get(fctx, l2Key); gErr == nil {
				if ct, data, decOK := decodeFontL2(raw); decOK {
					e := cachedFontSubset{key: cacheKey, data: data, contentType: ct, etag: etag}
					s.fonts.putL1(e)
					return e, nil
				}
			}
		}

		subCtx, cancel := context.WithTimeout(fctx, defaultFontFlightTimeout)
		defer cancel()

		rawFont, rErr := readOriginalFont(subCtx)
		if rErr != nil {
			return cachedFontSubset{}, rErr
		}

		// Skip already-compressed WOFF/WOFF2 inputs; serve original directly.
		if len(rawFont) >= 4 && (bytes.Equal(rawFont[:4], []byte("wOFF")) || bytes.Equal(rawFont[:4], []byte("wOF2"))) {
			return cachedFontSubset{}, errors.New("already compressed webfont")
		}

		subsetBytes, contentType, sErr := subsetter(subCtx, rawFont, faceIndex, analysis.Codepoints, "woff2")
		if sErr != nil || len(subsetBytes) == 0 {
			return cachedFontSubset{}, fmt.Errorf("subsetter failed: %w", sErr)
		}
		if len(subsetBytes) >= len(rawFont) {
			return cachedFontSubset{}, errors.New("subset not smaller than original")
		}
		if strings.TrimSpace(contentType) == "" {
			contentType = detectBlobContentType(subsetBytes)
		}

		e := cachedFontSubset{
			key:         cacheKey,
			data:        subsetBytes,
			contentType: contentType,
			etag:        etag,
		}
		s.fonts.putL1(e)
		if s.imageL2 != nil {
			_ = s.imageL2.Put(subCtx, l2Key, encodeFontL2(contentType, subsetBytes))
		}
		return e, nil
	})
	if err != nil {
		return passthrough()
	}

	return writeSubsetFontResponse(w, r, entry, "miss")
}

func writeSubsetFontResponse(w http.ResponseWriter, r *http.Request, entry cachedFontSubset, cacheStatus string) error {
	w.Header().Set("ETag", entry.etag)
	w.Header().Set("Cache-Control", cacheControlImmutable)
	w.Header().Set("Content-Type", entry.contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(entry.data)))
	w.Header().Set("X-Goby-Font-Subset", cacheStatus)
	if ifNoneMatchMatches(r.Header.Get("If-None-Match"), entry.etag) {
		w.WriteHeader(http.StatusNotModified)
		return nil
	}
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return nil
	}
	w.WriteHeader(http.StatusOK)
	_, err := w.Write(entry.data)
	return err
}
