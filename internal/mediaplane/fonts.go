package mediaplane

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/kernel/cache"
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

	defaultASSAnalysisEntries     = 256
	defaultSFNTNameEntries        = 512
	defaultFontPassthroughEntries = 512
)

var errFontPassthrough = errors.New("mediaplane: serve original font blob")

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

// ExternalFontFileSubsetter is the zero-copy file-FD variant of
// ExternalFontSubsetter: passes an open read-only *os.File via SCM_RIGHTS so
// goby-cpu-worker mmaps the font directly without copying large TTCs into Go heap.
type ExternalFontFileSubsetter func(
	ctx context.Context,
	inFile *os.File,
	faceIndex uint32,
	codepoints []uint32,
	outputFormat string,
) (subset []byte, contentType string, err error)

// ExternalFontNameScanner offloads SFNT/TTC/OTC name-table extraction to
// HarfBuzz (`scan_font_names`) in goby-cpu-worker. Callers supply either an
// open read-only *os.File (preferred, zero-copy SCM_RIGHTS + mmap) or raw bytes.
type ExternalFontNameScanner func(
	ctx context.Context,
	inFile *os.File,
	data []byte,
) (faces []subtitle.FontFaceNames, valid bool, err error)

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

type fontService struct {
	mu            sync.RWMutex
	subsetter     ExternalFontSubsetter
	fileSubsetter ExternalFontFileSubsetter
	nameScanner   ExternalFontNameScanner
	subsetGroup   *singleflight.Group[string, cachedFontSubset]
	assGroup      *singleflight.Group[string, subtitle.ASSFontAnalysis]
	sfntGroup     *singleflight.Group[string, sfntNameEntry]

	// Bounded SIEVE cache for parsed ASS font/codepoint analyses (keyed by subtitle blobKey).
	assCache *cache.ShardedSIEVE[string, subtitle.ASSFontAnalysis]
	// Bounded SIEVE cache for immutable SFNT/TTC name-table metadata (keyed by font blobKey).
	sfntCache *cache.ShardedSIEVE[string, sfntNameEntry]
	// Bounded SIEVE negative/passthrough cache for fonts already in WOFF/WOFF2 or
	// where subset >= original, avoiding repeated Rust subsetter IPC on hot requests.
	passthrough *cache.ShardedSIEVE[string, struct{}]
}

func newFontService() *fontService {
	return &fontService{
		subsetGroup: singleflight.New[string, cachedFontSubset](defaultFontFlightTimeout),
		assGroup:    singleflight.New[string, subtitle.ASSFontAnalysis](defaultFontFlightTimeout),
		sfntGroup:   singleflight.New[string, sfntNameEntry](defaultFontFlightTimeout),
		assCache:    cache.NewShardedSIEVE[string, subtitle.ASSFontAnalysis](8, defaultASSAnalysisEntries, nil),
		sfntCache:   cache.NewShardedSIEVE[string, sfntNameEntry](8, defaultSFNTNameEntries, nil),
		passthrough: cache.NewShardedSIEVE[string, struct{}](8, defaultFontPassthroughEntries, nil),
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

func (fs *fontService) setFileSubsetter(fn ExternalFontFileSubsetter) {
	fs.mu.Lock()
	fs.fileSubsetter = fn
	fs.mu.Unlock()
}

func (fs *fontService) getFileSubsetter() ExternalFontFileSubsetter {
	fs.mu.RLock()
	fn := fs.fileSubsetter
	fs.mu.RUnlock()
	return fn
}

func (fs *fontService) setNameScanner(fn ExternalFontNameScanner) {
	fs.mu.Lock()
	fs.nameScanner = fn
	fs.mu.Unlock()
}

func (fs *fontService) getNameScanner() ExternalFontNameScanner {
	fs.mu.RLock()
	fn := fs.nameScanner
	fs.mu.RUnlock()
	return fn
}

func (fs *fontService) getASS(blobKey string) (subtitle.ASSFontAnalysis, bool) {
	return fs.assCache.Get(blobKey, 0)
}

func (fs *fontService) putASS(blobKey string, analysis subtitle.ASSFontAnalysis) {
	fs.assCache.Put(blobKey, analysis, 0)
}

func (fs *fontService) getSFNT(blobKey string) (sfntNameEntry, bool) {
	return fs.sfntCache.Get(blobKey, 0)
}

func (fs *fontService) putSFNT(entry sfntNameEntry) {
	fs.sfntCache.Put(entry.key, entry, 0)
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

// SetExternalFontFileSubsetter attaches a zero-copy file-FD font subsetter
// passing *os.File directly via SCM_RIGHTS so goby-cpu-worker mmaps the font
// without reading large CJK TTCs into Go heap.
func (s *Service) SetExternalFontFileSubsetter(fn ExternalFontFileSubsetter) {
	if s == nil || s.fonts == nil {
		return
	}
	s.fonts.setFileSubsetter(fn)
}

// SetExternalFontNameScanner attaches a HarfBuzz SFNT/TTC name scanner running
// in goby-cpu-worker, replacing pure-Go SFNT name parsing on production paths.
func (s *Service) SetExternalFontNameScanner(fn ExternalFontNameScanner) {
	if s == nil || s.fonts == nil {
		return
	}
	s.fonts.setNameScanner(fn)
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
	return subtitle.IsFontAttachment(filename, mimeType)
}

func fontSubsetCacheKey(fontBlobKey string, faceIndex uint32, codepointsHash string) (key, digest, etag string) {
	h := sha256.Sum256([]byte(fontSubsetCacheVersion + ":" + fontBlobKey + ":" + strconv.FormatUint(uint64(faceIndex), 10) + ":" + codepointsHash))
	digest = hex.EncodeToString(h[:16])
	key = "fontsubset:" + fontSubsetCacheVersion + ":" + fontBlobKey + ":f" + strconv.FormatUint(uint64(faceIndex), 10) + ":" + digest
	etag = `"fsub-` + digest + `"`
	return key, digest, etag
}

func (s *Service) getSubtitleSidecar(ctx context.Context, blobKey string, isExternal bool, suffix string) ([]byte, error) {
	if s.derivedBlobs != nil {
		if data, err := blob.GetSidecar(ctx, s.derivedBlobs, blobKey, suffix); err == nil {
			return data, nil
		}
	}
	if isExternal && s.customBlobs != nil && !media.SameBlobStore(s.derivedBlobs, s.customBlobs) {
		if data, err := blob.GetSidecar(ctx, s.customBlobs, blobKey, suffix); err == nil {
			return data, nil
		}
	}
	return nil, blob.ErrNotFound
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
			// Canonical path: load precomputed <blobKey>.ass-fonts.json sidecar
			// generated by goby-cpu-worker (`extract_subs`).
			if rawManifest, serr := s.getSubtitleSidecar(fctx, sub.BlobKey, sub.IsExternal, blob.SidecarASSFonts); serr == nil && len(rawManifest) > 0 {
				var analysis subtitle.ASSFontAnalysis
				if uerr := json.Unmarshal(rawManifest, &analysis); uerr == nil && len(analysis.Codepoints) > 0 {
					if analysis.CodepointsHash == "" {
						analysis.CodepointsHash = subtitle.HashCodepoints(analysis.Codepoints)
					}
					s.fonts.putASS(sub.BlobKey, analysis)
					return analysis, nil
				}
			}
			// Legacy/sidecar fallback when no precomputed Rust manifest exists:
			// collect raw UTF-8 codepoints for font subsetting without duplicating
			// the full ASS style/override parser in Go. ReferencedFonts stays empty
			// so PlanSubtitleFontURLs retains all embedded attachments safely.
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
			cps := subtitle.CollectScriptCodepoints(raw)
			analysis := subtitle.ASSFontAnalysis{
				Codepoints:     cps,
				CodepointsHash: subtitle.HashCodepoints(cps),
			}
			s.fonts.putASS(sub.BlobKey, analysis)
			return analysis, nil
		})
	}

	// Unextracted embedded ASS fallback: extract on demand via existing MKV path
	// and cache the parsed codepoint analysis in assCache so requesting K embedded
	// fonts scans the ASS script once instead of K times.
	liveKey := fmt.Sprintf("live:%d:%d:%d", asset.AssetID, asset.MediaRevision, sub.Index)
	if cached, ok := s.fonts.getASS(liveKey); ok {
		return cached, nil
	}
	return s.fonts.assGroup.Do(ctx, liveKey, func(fctx context.Context) (subtitle.ASSFontAnalysis, error) {
		if cached, ok := s.fonts.getASS(liveKey); ok {
			return cached, nil
		}
		raw, _, err := s.ExtractEmbeddedSubtitle(fctx, asset.AssetID, sub.Index, "ass")
		if err != nil {
			return subtitle.ASSFontAnalysis{}, err
		}
		cps := subtitle.CollectScriptCodepoints(raw)
		analysis := subtitle.ASSFontAnalysis{
			Codepoints:     cps,
			CodepointsHash: subtitle.HashCodepoints(cps),
		}
		s.fonts.putASS(liveKey, analysis)
		return analysis, nil
	})
}

func (s *Service) inspectFontAttachmentNames(ctx context.Context, blobKey string) (sfntNameEntry, error) {
	if cached, ok := s.fonts.getSFNT(blobKey); ok {
		return cached, nil
	}
	if s.derivedBlobs == nil {
		return sfntNameEntry{key: blobKey}, ErrBlobNotFound
	}
	scanner := s.fonts.getNameScanner()
	if scanner == nil {
		return sfntNameEntry{key: blobKey, valid: false}, nil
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

		// HarfBuzz scan_font_names in goby-cpu-worker; pass *os.File directly via
		// SCM_RIGHTS + mmap when LocalCAS backs derivedBlobs so large CJK TTCs
		// never touch Go heap.
		if f, isFile := rc.(*os.File); isFile {
			faces, valid, serr := scanner(fctx, f, nil)
			if serr != nil {
				return sfntNameEntry{key: blobKey, valid: false}, nil
			}
			entry := sfntNameEntry{key: blobKey, faces: faces, valid: valid}
			s.fonts.putSFNT(entry)
			return entry, nil
		}
		raw, rErr := io.ReadAll(io.LimitReader(rc, maxFontSubsetInputBytes+1))
		if rErr != nil {
			return sfntNameEntry{key: blobKey}, rErr
		}
		faces, valid, serr := scanner(fctx, nil, raw)
		if serr != nil {
			return sfntNameEntry{key: blobKey, valid: false}, nil
		}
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

	type inspectedFont struct {
		entry sfntNameEntry
		err   error
	}
	inspected := make([]inspectedFont, len(fontAtts))
	var missIndices []int
	for i, att := range fontAtts {
		if cached, ok := s.fonts.getSFNT(att.BlobKey); ok {
			inspected[i] = inspectedFont{entry: cached}
			continue
		}
		missIndices = append(missIndices, i)
	}
	if len(missIndices) == 1 || s.derivedBlobs == nil || s.fonts.getNameScanner() == nil {
		for _, idx := range missIndices {
			entry, iErr := s.inspectFontAttachmentNames(ctx, fontAtts[idx].BlobKey)
			inspected[idx] = inspectedFont{entry: entry, err: iErr}
		}
	} else if len(missIndices) > 1 {
		const maxFontScanConcurrency = 4
		workers := min(maxFontScanConcurrency, len(missIndices))
		jobs := make(chan int, len(missIndices))
		for _, idx := range missIndices {
			jobs <- idx
		}
		close(jobs)
		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				for idx := range jobs {
					entry, iErr := s.inspectFontAttachmentNames(ctx, fontAtts[idx].BlobKey)
					inspected[idx] = inspectedFont{entry: entry, err: iErr}
				}
			}()
		}
		wg.Wait()
	}

	for i, att := range fontAtts {
		entry, iErr := inspected[i].entry, inspected[i].err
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
		if !isShared {
			w.Header().Set("X-Goby-Font-Subset", "passthrough")
			if err := s.ServeDerivedBlob(ctx, w, r, fontBlobKey); err != nil {
				w.Header().Del("X-Goby-Font-Subset")
				return err
			}
			return nil
		}
		etag := `"` + fontBlobKey + `"`
		if r != nil && ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
			setBlobSecurityHeaders(w)
			w.Header().Set("X-Goby-Font-Subset", "passthrough")
			w.Header().Set("ETag", etag)
			w.Header().Set("Cache-Control", cacheControlImmutable)
			w.WriteHeader(http.StatusNotModified)
			return nil
		}
		f, entry, oErr := s.sharedFonts.OpenFontFile(fontBlobKey)
		if oErr != nil {
			return oErr
		}
		defer func() { _ = f.Close() }()
		if entry.Size > maxFontSubsetInputBytes {
			return errors.New("mediaplane: shared font exceeds size cap")
		}
		w.Header().Set("X-Goby-Font-Subset", "passthrough")
		if err := serveOpenBlobFile(w, r, f, entry.Size, fontBlobKey); err != nil {
			w.Header().Del("X-Goby-Font-Subset")
			return err
		}
		return nil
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
	fileSubsetter := s.fonts.getFileSubsetter()
	if (subsetter == nil && fileSubsetter == nil) || (!isShared && s.derivedBlobs == nil) {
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
		setBlobSecurityHeaders(w)
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", cacheControlImmutable)
		w.Header().Set("X-Goby-Font-Subset", "hit")
		w.WriteHeader(http.StatusNotModified)
		return nil
	}

	if _, ok := s.fonts.passthrough.Get(cacheKey, 0); ok {
		return passthrough()
	}

	computeSubset := func(fctx context.Context) ([]byte, string, error) {
		if _, ok := s.fonts.passthrough.Get(cacheKey, 0); ok {
			return nil, "", errFontPassthrough
		}
		subCtx, cancel := context.WithTimeout(fctx, defaultFontFlightTimeout)
		defer cancel()

		var (
			subsetBytes []byte
			contentType string
			origSize    int64
			usedFile    bool
		)

		// Zero-copy *os.File path: pass LocalCAS / SharedFontLibrary FD directly
		// over SCM_RIGHTS so goby-cpu-worker mmaps the font without reading up to
		// 128 MiB TTC bytes into Go heap.
		if fileSubsetter != nil {
			var (
				fontFile *os.File
				fileSize int64
			)
			if isShared {
				if f, ent, oErr := s.sharedFonts.OpenFontFile(fontBlobKey); oErr == nil && f != nil {
					fontFile = f
					fileSize = ent.Size
				}
			} else if s.derivedBlobs != nil {
				if rc, sz, gErr := s.derivedBlobs.Get(subCtx, fontBlobKey); gErr == nil {
					if f, ok := rc.(*os.File); ok {
						fontFile = f
						fileSize = sz
					} else {
						_ = rc.Close()
					}
				}
			}
			if fontFile != nil {
				defer func() { _ = fontFile.Close() }()
				if fileSize <= 0 || fileSize > maxFontSubsetInputBytes {
					return nil, "", errors.New("font exceeds subsetting size cap")
				}
				var magic [4]byte
				if n, _ := fontFile.ReadAt(magic[:], 0); n == 4 &&
					(bytes.Equal(magic[:], []byte("wOFF")) || bytes.Equal(magic[:], []byte("wOF2"))) {
					return nil, "", errFontPassthrough
				}
				var sErr error
				subsetBytes, contentType, sErr = fileSubsetter(subCtx, fontFile, faceIndex, analysis.Codepoints, "woff2")
				if sErr != nil || len(subsetBytes) == 0 {
					return nil, "", fmt.Errorf("file subsetter failed: %w", sErr)
				}
				origSize = fileSize
				usedFile = true
			}
		}

		if !usedFile {
			if subsetter == nil {
				return nil, "", errors.New("no in-memory subsetter configured")
			}
			rawFont, rErr := readOriginalFont(subCtx)
			if rErr != nil {
				return nil, "", rErr
			}

			// Skip already-compressed WOFF/WOFF2 inputs; serve original directly.
			if len(rawFont) >= 4 && (bytes.Equal(rawFont[:4], []byte("wOFF")) || bytes.Equal(rawFont[:4], []byte("wOF2"))) {
				return nil, "", errFontPassthrough
			}

			var sErr error
			subsetBytes, contentType, sErr = subsetter(subCtx, rawFont, faceIndex, analysis.Codepoints, "woff2")
			if sErr != nil || len(subsetBytes) == 0 {
				return nil, "", fmt.Errorf("subsetter failed: %w", sErr)
			}
			origSize = int64(len(rawFont))
		}
		if int64(len(subsetBytes)) >= origSize {
			return nil, "", errFontPassthrough
		}
		if strings.TrimSpace(contentType) == "" {
			contentType = detectBlobContentType(subsetBytes)
		}
		return subsetBytes, contentType, nil
	}

	var (
		handle      *segcache.SegmentHandle
		contentType string
		cacheHit    bool
	)
	if s.imageL2 != nil {
		var computeCT string
		handle, cacheHit, err = segcache.OpenOrCompute(ctx, s.imageL2, l2Key, func(fctx context.Context) ([]byte, error) {
			data, ct, cErr := computeSubset(fctx)
			if cErr != nil {
				return nil, cErr
			}
			computeCT = ct
			return data, nil
		})
		if err == nil {
			contentType = computeCT
			if contentType == "" {
				var magic [16]byte
				mn, _ := handle.ReadAt(magic[:], 0)
				contentType = detectBlobContentType(magic[:mn])
			}
		}
	} else {
		var entry cachedFontSubset
		entry, err = s.fonts.subsetGroup.Do(ctx, cacheKey, func(fctx context.Context) (cachedFontSubset, error) {
			data, ct, cErr := computeSubset(fctx)
			if cErr != nil {
				return cachedFontSubset{}, cErr
			}
			return cachedFontSubset{
				key:         cacheKey,
				data:        data,
				contentType: ct,
				etag:        etag,
			}, nil
		})
		if err == nil {
			handle = segcache.NewBytesHandle(entry.data)
			contentType = entry.contentType
		}
	}
	if err != nil {
		if errors.Is(err, errFontPassthrough) {
			s.fonts.passthrough.Put(cacheKey, struct{}{}, 0)
		}
		return passthrough()
	}
	defer func() { _ = handle.Close() }()

	cacheStatus := "miss"
	if cacheHit {
		cacheStatus = "hit"
	}
	return writeSubsetFontHandleResponse(w, r, handle, contentType, etag, cacheStatus)
}

func writeSubsetFontHandleResponse(w http.ResponseWriter, r *http.Request, handle *segcache.SegmentHandle, contentType, etag, cacheStatus string) error {
	setBlobSecurityHeaders(w)
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", cacheControlImmutable)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.FormatInt(handle.Len(), 10))
	w.Header().Set("X-Goby-Font-Subset", cacheStatus)
	if ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return nil
	}
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return nil
	}
	w.WriteHeader(http.StatusOK)
	_, _ = handle.WriteTo(segmentTargetWriter(w, r))
	return nil
}
