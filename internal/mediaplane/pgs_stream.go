package mediaplane

import (
	"container/list"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/kernel/singleflight"
	"github.com/moooyo/goby/internal/kernel/subtitle"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/segcache"
)

const (
	maxPGSBlobBytes        = 64 << 20 // 64 MiB cap for full Blu-ray .sup tracks
	defaultPGSManifestEnts = 128
	defaultPGSFlightTime   = 30 * time.Second
)

// PGSManifestResponse is the JSON payload served by
// GET /media/v1/assets/{assetId}/sub/{track}/pgs/manifest.json.
type PGSManifestResponse struct {
	subtitle.PGSWindowManifest
	WindowURLTemplate string `json:"window_url_template"`
}

type cachedPGSManifest struct {
	blobKey  string
	manifest subtitle.PGSWindowManifest
}

type pgsStreamService struct {
	mu      sync.Mutex
	maxEnts int
	entries map[string]*list.Element
	order   *list.List
	flights *singleflight.Group[string, subtitle.PGSWindowManifest]
}

func newPGSStreamService() *pgsStreamService {
	return &pgsStreamService{
		maxEnts: defaultPGSManifestEnts,
		entries: make(map[string]*list.Element, 32),
		order:   list.New(),
		flights: singleflight.New[string, subtitle.PGSWindowManifest](defaultPGSFlightTime),
	}
}

func (p *pgsStreamService) get(blobKey string) (subtitle.PGSWindowManifest, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	el, ok := p.entries[blobKey]
	if !ok {
		return subtitle.PGSWindowManifest{}, false
	}
	p.order.MoveToFront(el)
	return el.Value.(cachedPGSManifest).manifest, true
}

func (p *pgsStreamService) put(blobKey string, m subtitle.PGSWindowManifest) {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry := cachedPGSManifest{blobKey: blobKey, manifest: m}
	if el, ok := p.entries[blobKey]; ok {
		el.Value = entry
		p.order.MoveToFront(el)
		return
	}
	el := p.order.PushFront(entry)
	p.entries[blobKey] = el
	for p.order.Len() > p.maxEnts {
		back := p.order.Back()
		if back == nil {
			break
		}
		p.order.Remove(back)
		ev := back.Value.(cachedPGSManifest)
		delete(p.entries, ev.blobKey)
	}
}

func isPGSSubtitleCodec(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "pgs", "pgssub", "hdmv_pgs_subtitle", "sup":
		return true
	default:
		return false
	}
}

// PlanPGSManifestURL returns the signed chunked PGS streaming manifest URL for
// a PGS subtitle track stored in BlobStore, or "" for non-PGS/unextracted tracks.
func (s *Service) PlanPGSManifestURL(assetID int64, sub SubtitleMeta, assetTicket string) string {
	if s == nil || assetID <= 0 || assetTicket == "" || sub.BlobKey == "" || !isPGSSubtitleCodec(sub.Codec) {
		return ""
	}
	return fmt.Sprintf("/media/v1/assets/%d/sub/%d/pgs/manifest.json?%s=%s",
		assetID, sub.Index, ticket.QueryParam, url.QueryEscape(assetTicket))
}

func (s *Service) loadPGSManifest(ctx context.Context, blobKey string) (subtitle.PGSWindowManifest, error) {
	if cached, ok := s.pgs.get(blobKey); ok {
		return cached, nil
	}
	if s.blobs == nil {
		return subtitle.PGSWindowManifest{}, ErrBlobNotFound
	}
	return s.pgs.flights.Do(ctx, blobKey, func(fctx context.Context) (subtitle.PGSWindowManifest, error) {
		if cached, ok := s.pgs.get(blobKey); ok {
			return cached, nil
		}
		rc, size, err := s.blobs.Get(fctx, blobKey)
		if err != nil {
			return subtitle.PGSWindowManifest{}, mapBlobError(err)
		}
		defer func() { _ = rc.Close() }()
		if size > maxPGSBlobBytes {
			return subtitle.PGSWindowManifest{}, fmt.Errorf("%w: PGS subtitle exceeds size cap", ErrInvalidRequest)
		}
		raw, err := io.ReadAll(io.LimitReader(rc, maxPGSBlobBytes+1))
		if err != nil {
			return subtitle.PGSWindowManifest{}, err
		}
		if len(raw) > maxPGSBlobBytes {
			return subtitle.PGSWindowManifest{}, fmt.Errorf("%w: PGS subtitle exceeds size cap", ErrInvalidRequest)
		}
		manifest, err := subtitle.BuildPGSWindowManifest(raw, subtitle.DefaultPGSWindowMS)
		if err != nil {
			return subtitle.PGSWindowManifest{}, fmt.Errorf("%w: %v", ErrInvalidRequest, err)
		}
		s.pgs.put(blobKey, manifest)
		return manifest, nil
	})
}

func findPGSSubtitleTrack(asset AssetMeta, track string) (*SubtitleMeta, error) {
	subIdx, err := parseSubtitleTrackIndex(track)
	if err != nil {
		return nil, err
	}
	for i := range asset.Subtitles {
		if asset.Subtitles[i].Index == subIdx {
			sub := &asset.Subtitles[i]
			if !isPGSSubtitleCodec(sub.Codec) || sub.BlobKey == "" {
				return nil, ErrTrackNotFound
			}
			return sub, nil
		}
	}
	return nil, ErrTrackNotFound
}

// ServePGSManifest serves the Epoch-aligned chunked streaming manifest JSON for
// a Blu-ray PGS subtitle track so clients can fetch 60-second self-contained
// windows on demand instead of downloading the entire .sup file up front.
func (s *Service) ServePGSManifest(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	assetID int64,
	track string,
) error {
	asset, _, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	sub, err := findPGSSubtitleTrack(asset, track)
	if err != nil {
		return err
	}

	etag := `"pgsm-v1-` + sub.BlobKey + `"`
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", cacheControlImmutable)
	if ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return nil
	}

	manifest, err := s.loadPGSManifest(ctx, sub.BlobKey)
	if err != nil {
		return err
	}

	rawTicket := r.URL.Query().Get(ticket.QueryParam)
	tmpl := fmt.Sprintf("/media/v1/assets/%d/sub/%d/pgs/{window}.sup", assetID, sub.Index)
	if rawTicket != "" {
		tmpl += "?" + ticket.QueryParam + "=" + url.QueryEscape(rawTicket)
	}

	body, err := json.Marshal(PGSManifestResponse{
		PGSWindowManifest: manifest,
		WindowURLTemplate: tmpl,
	})
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return nil
	}
	w.WriteHeader(http.StatusOK)
	_, err = w.Write(body)
	return err
}

// ServePGSWindow serves one Epoch-self-contained .sup byte window for a PGS
// subtitle track with isolated L2 caching, strong ETag / 304 support, and
// bounded streaming reads from BlobStore.
func (s *Service) ServePGSWindow(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	assetID int64,
	track string,
	windowSegment string,
) error {
	rawIdx, ok := strings.CutSuffix(strings.TrimSpace(windowSegment), ".sup")
	if !ok || rawIdx == "" {
		return ErrInvalidSegment
	}
	winIdx, err := strconv.Atoi(rawIdx)
	if err != nil || winIdx < 0 {
		return ErrInvalidSegment
	}

	asset, _, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	sub, err := findPGSSubtitleTrack(asset, track)
	if err != nil {
		return err
	}

	manifest, err := s.loadPGSManifest(ctx, sub.BlobKey)
	if err != nil {
		return err
	}
	entry, found := manifest.FindPGSWindow(winIdx)
	if !found || entry.ByteLength <= 0 {
		return ErrBlobNotFound
	}

	etag := fmt.Sprintf(`"pgsw-v1-%s-%d"`, sub.BlobKey, winIdx)
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", cacheControlImmutable)
	w.Header().Set("X-Goby-PGS-Window", strconv.Itoa(winIdx))
	if ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return nil
	}

	blobPrefix := sub.BlobKey
	if len(blobPrefix) > 16 {
		blobPrefix = blobPrefix[:16]
	}
	l2Key := segcache.SegmentKey{
		AssetID:       asset.AssetID,
		MediaRevision: asset.MediaRevision,
		ProfileHash:   "pgsv1-" + blobPrefix,
		Track:         "pgs-" + strconv.Itoa(sub.Index),
		Index:         winIdx,
	}

	var slice []byte
	if s.imageL2 != nil {
		if cached, gErr := s.imageL2.Get(ctx, l2Key); gErr == nil && len(cached) > 0 {
			slice = cached
		}
	}
	if slice == nil {
		if s.blobs == nil {
			return ErrBlobNotFound
		}
		rc, _, gErr := s.blobs.Get(ctx, sub.BlobKey)
		if gErr != nil {
			return mapBlobError(gErr)
		}
		defer func() { _ = rc.Close() }()

		if entry.ByteOffset > 0 {
			if _, skipErr := io.CopyN(io.Discard, rc, entry.ByteOffset); skipErr != nil {
				return skipErr
			}
		}
		slice = make([]byte, entry.ByteLength)
		if _, readErr := io.ReadFull(rc, slice); readErr != nil {
			return readErr
		}
		if s.imageL2 != nil {
			_ = s.imageL2.Put(ctx, l2Key, slice)
		}
	}

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return nil
	}
	w.WriteHeader(http.StatusOK)
	_, err = w.Write(slice)
	return err
}
