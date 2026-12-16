package mediaplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/kernel/cache"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/singleflight"
	"github.com/moooyo/goby/internal/kernel/subtitle"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/blob"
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

type pgsStreamService struct {
	manifests  *cache.ShardedSIEVE[string, subtitle.PGSWindowManifest]
	flights    *singleflight.Group[string, subtitle.PGSWindowManifest]
	winFlights *singleflight.Group[string, []byte]
}

func newPGSStreamService() *pgsStreamService {
	return &pgsStreamService{
		manifests:  cache.NewShardedSIEVE[string, subtitle.PGSWindowManifest](4, defaultPGSManifestEnts, nil),
		flights:    singleflight.New[string, subtitle.PGSWindowManifest](defaultPGSFlightTime),
		winFlights: singleflight.New[string, []byte](defaultPGSFlightTime),
	}
}

func (p *pgsStreamService) get(blobKey string) (subtitle.PGSWindowManifest, bool) {
	return p.manifests.Get(blobKey, 0)
}

func (p *pgsStreamService) put(blobKey string, m subtitle.PGSWindowManifest) {
	p.manifests.Put(blobKey, m, 0)
}

func isPGSSubtitleCodec(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "pgs", "pgssub", "hdmv_pgs_subtitle", "sup":
		return true
	default:
		return false
	}
}

func canLiveExtractMKVPGS(asset AssetMeta, sub SubtitleMeta) bool {
	return !sub.IsExternal && isPGSSubtitleCodec(sub.Codec) && isMKVContainer(asset.Container, asset.RelPath)
}

// PlanPGSManifestURL returns the signed chunked PGS streaming manifest URL for
// either a pre-extracted BlobStore PGS track or an embedded Matroska PGS track
// eligible for zero-wait on-demand window extraction.
func (s *Service) PlanPGSManifestURL(asset AssetMeta, sub SubtitleMeta, assetTicket string) string {
	if s == nil || asset.AssetID <= 0 || assetTicket == "" || !isPGSSubtitleCodec(sub.Codec) {
		return ""
	}
	if sub.BlobKey == "" && !canLiveExtractMKVPGS(asset, sub) {
		return ""
	}
	return fmt.Sprintf("/media/v1/assets/%d/sub/%d/pgs/manifest.json?%s=%s",
		asset.AssetID, sub.Index, ticket.QueryParam, url.QueryEscape(assetTicket))
}

func (s *Service) loadPGSManifest(ctx context.Context, blobKey string) (subtitle.PGSWindowManifest, error) {
	if cached, ok := s.pgs.get(blobKey); ok {
		return cached, nil
	}
	if s.derivedBlobs == nil {
		return subtitle.PGSWindowManifest{}, ErrBlobNotFound
	}
	return s.pgs.flights.Do(ctx, blobKey, func(fctx context.Context) (subtitle.PGSWindowManifest, error) {
		if cached, ok := s.pgs.get(blobKey); ok {
			return cached, nil
		}
		// Fast path: load precomputed <blobKey>.pgs-manifest.json (~1-4 KiB)
		// emitted during extract_subs instead of reading up to 64 MiB of .sup bytes.
		if rawManifest, serr := blob.GetSidecar(fctx, s.derivedBlobs, blobKey, blob.SidecarPGSManifest); serr == nil && len(rawManifest) > 0 {
			var manifest subtitle.PGSWindowManifest
			if uerr := json.Unmarshal(rawManifest, &manifest); uerr == nil && manifest.Version > 0 && manifest.WindowMS > 0 {
				s.pgs.put(blobKey, manifest)
				return manifest, nil
			}
		}
		rc, size, err := s.derivedBlobs.Get(fctx, blobKey)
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

func readBlobByteRange(ctx context.Context, store blob.Store, blobKey string, offset, length int64) ([]byte, error) {
	if store == nil {
		return nil, ErrBlobNotFound
	}
	slice := make([]byte, length)
	if ro, ok := store.(blob.RangeOpener); ok {
		rc, err := ro.OpenRange(ctx, blobKey, offset, length)
		if err != nil {
			return nil, mapBlobError(err)
		}
		defer func() { _ = rc.Close() }()
		if _, err := io.ReadFull(rc, slice); err != nil {
			return nil, err
		}
		return slice, nil
	}

	rc, _, err := store.Get(ctx, blobKey)
	if err != nil {
		return nil, mapBlobError(err)
	}
	defer func() { _ = rc.Close() }()

	if ra, ok := rc.(io.ReaderAt); ok {
		if _, err := io.ReadFull(io.NewSectionReader(ra, offset, length), slice); err != nil {
			return nil, err
		}
		return slice, nil
	}
	if rs, ok := rc.(io.ReadSeeker); ok && offset > 0 {
		if _, err := rs.Seek(offset, io.SeekStart); err != nil {
			return nil, err
		}
	} else if offset > 0 {
		if _, err := io.CopyN(io.Discard, rc, offset); err != nil {
			return nil, err
		}
	}
	if _, err := io.ReadFull(rc, slice); err != nil {
		return nil, err
	}
	return slice, nil
}

func findPGSSubtitleTrack(asset AssetMeta, track string) (*SubtitleMeta, error) {
	subIdx, err := parseSubtitleTrackIndex(track)
	if err != nil {
		return nil, err
	}
	for i := range asset.Subtitles {
		if asset.Subtitles[i].Index == subIdx {
			sub := &asset.Subtitles[i]
			if !isPGSSubtitleCodec(sub.Codec) {
				return nil, ErrTrackNotFound
			}
			if sub.BlobKey == "" && !canLiveExtractMKVPGS(asset, *sub) {
				return nil, ErrTrackNotFound
			}
			return sub, nil
		}
	}
	return nil, ErrTrackNotFound
}

func buildSyntheticLivePGSManifest(durationMS int64, windowMS int64) subtitle.PGSWindowManifest {
	if windowMS <= 0 {
		windowMS = subtitle.DefaultPGSWindowMS
	}
	if durationMS <= 0 {
		durationMS = windowMS
	}
	numWindows := int((durationMS + windowMS - 1) / windowMS)
	if numWindows < 1 {
		numWindows = 1
	}
	windows := make([]subtitle.PGSWindowEntry, numWindows)
	for i := 0; i < numWindows; i++ {
		startMS := int64(i) * windowMS
		endMS := min(startMS+windowMS, durationMS)
		windows[i] = subtitle.PGSWindowEntry{
			Index:   i,
			StartMS: startMS,
			EndMS:   endMS,
		}
	}
	return subtitle.PGSWindowManifest{
		Version:    1,
		WindowMS:   windowMS,
		DurationMS: durationMS,
		Windows:    windows,
	}
}

func (s *Service) resolveMKVPGSTrack(
	ctx context.Context,
	asset AssetMeta,
	sub SubtitleMeta,
) (*cachedMediaIndex, cmaf.SubtitleTrack, error) {
	cached, err := s.getOrLoadIndex(ctx, asset)
	if err != nil {
		if errors.Is(err, cmaf.ErrUnsupported) {
			return nil, cmaf.SubtitleTrack{}, ErrTrackNotFound
		}
		return nil, cmaf.SubtitleTrack{}, err
	}
	for _, st := range cached.index.SubtitleTracks {
		if st.ContainerTrackIndex == sub.Index && st.NormalizedCodec() == "pgs" {
			return cached, st, nil
		}
	}
	return nil, cmaf.SubtitleTrack{}, ErrTrackNotFound
}

// ServePGSManifest serves the Epoch-aligned chunked streaming manifest JSON for
// a Blu-ray PGS subtitle track so clients can fetch 60-second self-contained
// windows on demand — either from a pre-extracted BlobStore .sup track or live
// from Matroska clusters via goby.idx.v2 without waiting for full-file extraction.
func (s *Service) ServePGSManifest(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	assetID int64,
	track string,
) error {
	asset, err := s.resolveAssetMeta(ctx, assetID)
	if err != nil {
		return err
	}
	sub, err := findPGSSubtitleTrack(asset, track)
	if err != nil {
		return err
	}

	var (
		etag     string
		manifest subtitle.PGSWindowManifest
	)
	if sub.BlobKey != "" {
		etag = `"pgsm-v1-` + sub.BlobKey + `"`
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", cacheControlImmutable)
		if ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
			w.WriteHeader(http.StatusNotModified)
			return nil
		}
		manifest, err = s.loadPGSManifest(ctx, sub.BlobKey)
		if err != nil {
			return err
		}
	} else {
		etag = fmt.Sprintf(`"pgsm-live-v1-%d-%d-%d"`, asset.AssetID, asset.MediaRevision, sub.Index)
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", cacheControlImmutable)
		if ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
			w.WriteHeader(http.StatusNotModified)
			return nil
		}
		cached, _, rErr := s.resolveMKVPGSTrack(ctx, asset, *sub)
		if rErr != nil {
			return rErr
		}
		durMS := max(asset.DurationMS, cached.index.DurationMS)
		manifest = buildSyntheticLivePGSManifest(durMS, subtitle.DefaultPGSWindowMS)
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
// subtitle track with isolated L2 caching, singleflight coalescing, strong
// ETag / 304 support, and either BlobStore slicing or on-demand MKV cluster
// extraction backed by BlockReadAheadCache.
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

	asset, err := s.resolveAssetMeta(ctx, assetID)
	if err != nil {
		return err
	}
	sub, err := findPGSSubtitleTrack(asset, track)
	if err != nil {
		return err
	}

	var slice []byte
	if sub.BlobKey != "" {
		manifest, mErr := s.loadPGSManifest(ctx, sub.BlobKey)
		if mErr != nil {
			return mErr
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

		if s.imageL2 != nil {
			if cached, gErr := s.imageL2.Get(ctx, l2Key); gErr == nil && len(cached) > 0 {
				slice = cached
			}
		}
		if slice == nil {
			var readErr error
			slice, readErr = readBlobByteRange(ctx, s.derivedBlobs, sub.BlobKey, entry.ByteOffset, entry.ByteLength)
			if readErr != nil {
				return readErr
			}
			if s.imageL2 != nil {
				_ = s.imageL2.Put(ctx, l2Key, slice)
			}
		}
	} else {
		cached, subTrack, rErr := s.resolveMKVPGSTrack(ctx, asset, *sub)
		if rErr != nil {
			return rErr
		}
		durMS := max(asset.DurationMS, cached.index.DurationMS)
		manifest := buildSyntheticLivePGSManifest(durMS, subtitle.DefaultPGSWindowMS)
		entry, found := manifest.FindPGSWindow(winIdx)
		if !found {
			return ErrBlobNotFound
		}

		etag := fmt.Sprintf(`"pgsw-live-v1-%d-%d-%d-%d"`, asset.AssetID, asset.MediaRevision, sub.Index, winIdx)
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", cacheControlImmutable)
		w.Header().Set("X-Goby-PGS-Window", strconv.Itoa(winIdx))
		w.Header().Set("X-Goby-PGS-Source", "live-mkv")
		if ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
			w.WriteHeader(http.StatusNotModified)
			return nil
		}

		l2Key := segcache.SegmentKey{
			AssetID:       asset.AssetID,
			MediaRevision: asset.MediaRevision,
			ProfileHash:   "pgslive1",
			Track:         "pgs-" + strconv.Itoa(sub.Index),
			Index:         winIdx,
		}
		// Live windows are stored with a 1-byte version prefix (0x01) so empty
		// 0-byte subtitle windows also cache cleanly in segcache without re-scanning.
		if s.imageL2 != nil {
			if raw, gErr := s.imageL2.Get(ctx, l2Key); gErr == nil && len(raw) >= 1 && raw[0] == 1 {
				slice = raw[1:]
			}
		}
		if slice == nil {
			flightKey := fmt.Sprintf("pgslive:%d:%d:%d:%d", asset.AssetID, asset.MediaRevision, sub.Index, winIdx)
			var fErr error
			slice, fErr = s.pgs.winFlights.Do(ctx, flightKey, func(fctx context.Context) ([]byte, error) {
				if s.imageL2 != nil {
					if raw, gErr := s.imageL2.Get(fctx, l2Key); gErr == nil && len(raw) >= 1 && raw[0] == 1 {
						return raw[1:], nil
					}
				}
				backend, beErr := s.resolveBackend(fctx, asset)
				if beErr != nil {
					return nil, beErr
				}
				var ra io.ReaderAt
				if !isLocalPOSIXBackend(backend) {
					if bcra := s.newMKVReaderAt(fctx, backend, asset); bcra != nil {
						defer func() { _ = bcra.Close() }()
						ra = bcra
					}
				}
				if ra == nil {
					rac, _, openErr := backend.OpenReaderAt(fctx, asset.RelPath)
					if openErr != nil {
						return nil, mapStorageError(openErr)
					}
					defer func() { _ = rac.Close() }()
					ra = rac
				}
				extracted, exErr := cmaf.ExtractMKVPGSSubtitleWindow(ra, cached.index, subTrack.TrackNumber, entry.StartMS, entry.EndMS)
				if exErr != nil {
					if errors.Is(exErr, cmaf.ErrUnsupported) {
						return nil, ErrTrackNotFound
					}
					return nil, exErr
				}
				if s.imageL2 != nil {
					wrapped := make([]byte, 1+len(extracted))
					wrapped[0] = 1
					copy(wrapped[1:], extracted)
					_ = s.imageL2.Put(fctx, l2Key, wrapped)
				}
				return extracted, nil
			})
			if fErr != nil {
				return fErr
			}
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
