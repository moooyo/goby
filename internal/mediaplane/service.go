package mediaplane

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	defaultIndexCacheMaxItems      = 256
	defaultIndexCacheMaxBytes      = 128 << 20 // 128 MiB
	defaultTranscodeSpecCacheItems = 4096
	defaultRetryAfterSeconds       = 2

	contentTypeHLS        = "application/vnd.apple.mpegurl"
	contentTypeMP4Video   = "video/mp4"
	contentTypeMP4Audio   = "audio/mp4"
	contentTypeISOSegment = "video/iso.segment"

	cacheControlImmutable = "public, max-age=31536000, immutable"
	cacheControlPlaylist  = "private, max-age=60"
)

// Config configures a protocol-neutral mediaplane Service.
type Config struct {
	Signer             *ticket.Signer
	Revocations        RevocationChecker
	Assets             AssetResolver
	Segments           segcache.Store
	Blobs              blob.Store
	Transcoder         TranscodeProvider
	IndexCacheMaxItems int
	IndexCacheMaxBytes int64
	GridDurationMS     int64
	Now                func() time.Time
}

// Service implements Goby's unified 4-tier CMAF media delivery plane. It can be
// invoked directly in-process by protocol adapters (compat/emby, compat/plex)
// with zero HTTP 302 redirects, or mounted at /media/v1/ via Handler().
type Service struct {
	signer      *ticket.Signer
	revocations RevocationChecker
	assets      AssetResolver
	segments    segcache.Store
	blobs       blob.Store
	transcoder  TranscodeProvider
	gridMS      int64
	now         func() time.Time
	indexCache  *mediaIndexCache
	specCache   *transcodeSpecCache
}

// NewService constructs a Service with bounded index caching and segment storage.
func NewService(cfg Config) (*Service, error) {
	if cfg.Signer == nil {
		return nil, errors.New("mediaplane: ticket signer is required")
	}
	segStore := cfg.Segments
	if segStore == nil {
		var err error
		segStore, err = segcache.NewRingStore(256<<20, "")
		if err != nil {
			return nil, err
		}
	}
	gridMS := cfg.GridDurationMS
	if gridMS <= 0 {
		gridMS = cmaf.DefaultGridDurationMS
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Service{
		signer:      cfg.Signer,
		revocations: cfg.Revocations,
		assets:      cfg.Assets,
		segments:    segStore,
		blobs:       cfg.Blobs,
		transcoder:  cfg.Transcoder,
		gridMS:      gridMS,
		now:         nowFn,
		indexCache:  newMediaIndexCache(cfg.IndexCacheMaxItems, cfg.IndexCacheMaxBytes),
		specCache:   newTranscodeSpecCache(defaultTranscodeSpecCacheItems),
	}, nil
}

// RegisterTranscodeSpec caches a structured TranscodeSpec for profileHash in a
// bounded thread-safe LRU so subsequent Tier 2/3 segment requests propagate
// exact playback planner dimensions, track indices, bit depth, and tone-mapping.
func (s *Service) RegisterTranscodeSpec(profileHash string, spec TranscodeSpec) {
	if s == nil || s.specCache == nil || strings.TrimSpace(profileHash) == "" {
		return
	}
	s.specCache.put(profileHash, spec)
}

// LookupTranscodeSpec returns the structured TranscodeSpec registered for
// profileHash, if still present in the bounded cache.
func (s *Service) LookupTranscodeSpec(profileHash string) (TranscodeSpec, bool) {
	if s == nil || s.specCache == nil || strings.TrimSpace(profileHash) == "" {
		return TranscodeSpec{}, false
	}
	return s.specCache.get(profileHash)
}

// AuthorizeRequest validates the stateless HMAC capability ticket in r's query
// string against the request path, expiry, and in-memory revocation cache.
// Performs zero database round trips and zero filesystem stat checks.
func (s *Service) AuthorizeRequest(r *http.Request) (ticket.Claims, error) {
	if r == nil || r.URL == nil {
		return ticket.Claims{}, ErrUnauthorized
	}
	tok := ticket.ExtractQueryParam(r.URL.RawQuery, ticket.QueryParam)
	if tok == "" {
		return ticket.Claims{}, ErrUnauthorized
	}
	now := s.now()
	claims, err := s.signer.VerifyPath(tok, r.URL.Path, now)
	if err != nil {
		if errors.Is(err, ticket.ErrScopeMismatch) {
			return ticket.Claims{}, fmt.Errorf("%w: %v", ErrForbidden, err)
		}
		return ticket.Claims{}, fmt.Errorf("%w: %v", ErrUnauthorized, err)
	}
	if s.revocations != nil && s.revocations.IsTicketRevoked(claims, now) {
		return ticket.Claims{}, ErrTicketRevoked
	}
	return claims, nil
}

// MintAssetTicket signs a short-TTL capability ticket for playback bootstrap.
// When claims.AllowedPrefix is empty, it defaults to "/media/v1/assets/{AssetID}/".
func (s *Service) MintAssetTicket(claims ticket.Claims, ttl time.Duration) (token string, signedPrefix string, err error) {
	if claims.AllowedPrefix == "" && claims.AssetID > 0 {
		claims.AllowedPrefix = fmt.Sprintf("/media/v1/assets/%d/", claims.AssetID)
	}
	tok, signed, err := s.signer.Sign(claims, s.now(), ttl)
	if err != nil {
		return "", "", err
	}
	return tok, signed.AllowedPrefix, nil
}

// MintBlobTicket signs a short-TTL capability ticket scoped to "/media/v1/blobs/".
func (s *Service) MintBlobTicket(claims ticket.Claims, ttl time.Duration) (token string, signedPrefix string, err error) {
	if claims.AllowedPrefix == "" {
		claims.AllowedPrefix = "/media/v1/blobs/"
	}
	if claims.AssetID <= 0 {
		claims.AssetID = 1
	}
	tok, signed, err := s.signer.Sign(claims, s.now(), ttl)
	if err != nil {
		return "", "", err
	}
	return tok, signed.AllowedPrefix, nil
}

// ResolveAssetMeta resolves immutable metadata (including owning ItemID and
// LibraryID) for assetID so protocol adapters can enforce item-level RBAC before
// delegating to ServeDirect.
func (s *Service) ResolveAssetMeta(ctx context.Context, assetID int64) (AssetMeta, error) {
	meta, _, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return AssetMeta{}, err
	}
	return meta, nil
}

// ServeDirect implements Tier 0 Direct Play, streaming the original asset from
// storage.Backend with HTTP Range (206 Partial Content) support via http.ServeContent.
// When the underlying handle implements io.ReadSeeker (e.g. *os.File from POSIXBackend),
// it is passed directly so net/http preserves zero-copy sendfile(2).
func (s *Service) ServeDirect(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64) error {
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	ra, size, err := backend.OpenReaderAt(ctx, asset.RelPath)
	if err != nil {
		return mapStorageError(err)
	}
	defer func() { _ = ra.Close() }()

	if ct := resolveAssetContentType(asset); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("ETag", fmt.Sprintf("\"a%d-r%d-%x\"", asset.AssetID, asset.MediaRevision, size))

	var modTime time.Time
	if asset.MtimeNS > 0 {
		modTime = time.Unix(0, asset.MtimeNS).UTC()
	}
	name := path.Base(asset.RelPath)
	if rs, ok := ra.(io.ReadSeeker); ok {
		http.ServeContent(w, r, name, modTime, rs)
		return nil
	}
	http.ServeContent(w, r, name, modTime, io.NewSectionReader(ra, 0, size))
	return nil
}

// ServeRemuxMaster implements Tier 1 Pure-Go CMAF Remux master.m3u8 generation.
func (s *Service) ServeRemuxMaster(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, rawQuery string) error {
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	cached, err := s.getOrLoadIndex(ctx, asset, backend)
	if err != nil {
		return err
	}
	if cached.index.VideoTrack == nil {
		return ErrTrackNotFound
	}

	audioMetaByIdx := indexAudioMeta(asset.AudioTracks)
	audioRenditions := make([]cmaf.AudioRendition, 0, len(cached.index.AudioTracks))
	for i, tr := range cached.index.AudioTracks {
		meta, hasMeta := audioMetaByIdx[tr.ContainerTrackIndex]
		name := fmt.Sprintf("Audio %d", i+1)
		lang := tr.Config.Language
		channels := int(tr.Config.Channels)
		isDef := i == 0
		if hasMeta {
			if meta.Title != "" {
				name = meta.Title
			}
			if meta.Language != "" {
				lang = meta.Language
			}
			if meta.Channels > 0 {
				channels = meta.Channels
			}
			isDef = meta.IsDefault
		}
		if lang == "" {
			lang = "und"
		}
		if channels <= 0 {
			channels = 2
		}
		codecStr := ""
		if i < len(cached.audioCodecs) {
			codecStr = cached.audioCodecs[i]
		}
		audioRenditions = append(audioRenditions, cmaf.AudioRendition{
			Name:       name,
			Language:   lang,
			Channels:   channels,
			Codec:      codecStr,
			Default:    isDef,
			AutoSelect: true,
			URI:        fmt.Sprintf("audio-%d/main.m3u8", tr.ContainerTrackIndex),
		})
	}

	spec := cmaf.MasterPlaylistSpec{
		Video: cmaf.VideoRendition{
			BandwidthBPS: estimateBandwidthBPS(asset, cached.index.DurationMS),
			Width:        int(cached.index.VideoTrack.Width),
			Height:       int(cached.index.VideoTrack.Height),
			Codec:        cached.videoCodec,
			URI:          "video/main.m3u8",
		},
		Audio: audioRenditions,
		Query: ticketQueryOnly(rawQuery),
	}
	body, err := cmaf.BuildMasterPlaylist(spec)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	writeBytesResponse(w, r, contentTypeHLS, cacheControlPlaylist, body)
	return nil
}

// ServeRemuxPlaylist implements Tier 1 Pure-Go CMAF Remux natural-GOP media playlist generation.
func (s *Service) ServeRemuxPlaylist(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, track, rawQuery string) error {
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	cached, err := s.getOrLoadIndex(ctx, asset, backend)
	if err != nil {
		return err
	}
	if _, _, _, err := resolveRemuxTrack(cached.index, track); err != nil {
		return err
	}
	if len(cached.segments) == 0 {
		return ErrInvalidSegment
	}

	startMS, err := parseStartMSQuery(rawQuery)
	if err != nil {
		return err
	}
	tq := ticketQueryOnly(rawQuery)
	body, err := cmaf.BuildNaturalGOPPlaylist(cmaf.NaturalGOPPlaylistSpec{
		InitURI:  appendQuery("init.mp4", tq),
		StartMS:  startMS,
		Segments: cached.segments,
		SegmentURI: func(index int, _ cmaf.SegmentSpec) string {
			return appendQuery(fmt.Sprintf("seg/%d.m4s", index), tq)
		},
	})
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	writeBytesResponse(w, r, contentTypeHLS, cacheControlPlaylist, body)
	return nil
}

// ServeRemuxInit implements Tier 1 Pure-Go CMAF Remux init.mp4 generation via segcache.Store.
func (s *Service) ServeRemuxInit(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, track string) error {
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	cached, err := s.getOrLoadIndex(ctx, asset, backend)
	if err != nil {
		return err
	}
	isVideo, audioPos, canonicalTrack, err := resolveRemuxTrack(cached.index, track)
	if err != nil {
		return err
	}

	key := segcache.SegmentKey{
		AssetID:       asset.AssetID,
		MediaRevision: asset.MediaRevision,
		ProfileHash:   "cmaf-remux",
		Track:         canonicalTrack,
		Index:         -1,
	}
	data, err := s.segments.GetOrCompute(ctx, key, func(_ context.Context) ([]byte, error) {
		if isVideo {
			return cached.index.BuildVideoInitSegment()
		}
		return cached.index.BuildAudioInitSegment(audioPos)
	})
	if err != nil {
		return err
	}

	ct := contentTypeMP4Video
	if !isVideo {
		ct = contentTypeMP4Audio
	}
	writeBytesResponse(w, r, ct, cacheControlImmutable, data)
	return nil
}

// ServeRemuxSegment implements Tier 1 Pure-Go CMAF Remux segN.m4s generation via
// segcache.Store with zero FFmpeg execution and zero temporary disk writes.
func (s *Service) ServeRemuxSegment(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, track string, segIndex int) error {
	if segIndex < 0 {
		return ErrInvalidSegment
	}
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	cached, err := s.getOrLoadIndex(ctx, asset, backend)
	if err != nil {
		return err
	}
	isVideo, audioPos, canonicalTrack, err := resolveRemuxTrack(cached.index, track)
	if err != nil {
		return err
	}
	if segIndex >= len(cached.segments) {
		return ErrInvalidSegment
	}
	segSpec := cached.segments[segIndex]

	key := segcache.SegmentKey{
		AssetID:       asset.AssetID,
		MediaRevision: asset.MediaRevision,
		ProfileHash:   "cmaf-remux",
		Track:         canonicalTrack,
		Index:         segIndex,
	}
	data, err := s.segments.GetOrCompute(ctx, key, func(computeCtx context.Context) ([]byte, error) {
		ra, _, openErr := backend.OpenReaderAt(computeCtx, asset.RelPath)
		if openErr != nil {
			return nil, mapStorageError(openErr)
		}
		defer func() { _ = ra.Close() }()
		seq := uint32(segIndex + 1)
		if isVideo {
			return cached.index.BuildVideoMediaSegment(ra, seq, segSpec)
		}
		return cached.index.BuildAudioMediaSegment(ra, audioPos, seq, segSpec)
	})
	if err != nil {
		return err
	}

	ct := contentTypeISOSegment
	if !isVideo {
		ct = contentTypeMP4Audio
	}
	writeBytesResponse(w, r, ct, cacheControlImmutable, data)
	return nil
}

// ServeHybridMaster implements Tier 2 Demuxed Hybrid master.m3u8 generation.
// The video variant points directly to Tier 1 Pure-Go CMAF video remux (zero FFmpeg),
// while audio renditions point to audio-only transcoded CMAF tracks.
func (s *Service) ServeHybridMaster(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, profile, rawQuery string) error {
	if !isValidProfileHash(profile) {
		return ErrInvalidRequest
	}
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	cached, err := s.getOrLoadIndex(ctx, asset, backend)
	if err != nil {
		return err
	}
	if cached.index.VideoTrack == nil {
		return ErrTrackNotFound
	}

	targetAudioCodec := inferHybridAudioCodecString(profile)
	if spec, ok := s.LookupTranscodeSpec(profile); ok && spec.AudioCodec != "" {
		targetAudioCodec = inferHybridAudioCodecString(spec.AudioCodec)
	}
	audioRenditions := make([]cmaf.AudioRendition, 0, max(1, len(asset.AudioTracks)))
	if len(asset.AudioTracks) > 0 {
		for i, tr := range asset.AudioTracks {
			name := tr.Title
			if name == "" {
				name = fmt.Sprintf("Audio %d", i+1)
			}
			lang := tr.Language
			if lang == "" {
				lang = "und"
			}
			ch := tr.Channels
			if ch <= 0 {
				ch = 2
			}
			audioRenditions = append(audioRenditions, cmaf.AudioRendition{
				Name:       name,
				Language:   lang,
				Channels:   ch,
				Codec:      targetAudioCodec,
				Default:    tr.IsDefault || i == 0,
				AutoSelect: true,
				URI:        fmt.Sprintf("audio/audio-%d/main.m3u8", tr.Index),
			})
		}
	} else {
		audioRenditions = append(audioRenditions, cmaf.AudioRendition{
			Name:       "Audio 1",
			Language:   "und",
			Channels:   2,
			Codec:      targetAudioCodec,
			Default:    true,
			AutoSelect: true,
			URI:        "audio/audio-1/main.m3u8",
		})
	}

	spec := cmaf.MasterPlaylistSpec{
		Video: cmaf.VideoRendition{
			BandwidthBPS: estimateBandwidthBPS(asset, cached.index.DurationMS),
			Width:        int(cached.index.VideoTrack.Width),
			Height:       int(cached.index.VideoTrack.Height),
			Codec:        cached.videoCodec,
			URI:          resolveHybridVideoURI(r, assetID, profile),
		},
		Audio: audioRenditions,
		Query: ticketQueryOnly(rawQuery),
	}
	body, err := cmaf.BuildMasterPlaylist(spec)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	writeBytesResponse(w, r, contentTypeHLS, cacheControlPlaylist, body)
	return nil
}

// ServeHybridAudioPlaylist implements Tier 2 Demuxed Hybrid audio-only CMAF
// playlist generation. For CMAF-indexable containers it emits the exact same
// natural-GOP schedule as Tier 1 video (ServeRemuxPlaylist); otherwise it falls
// back to a deterministic 4s fixed-grid playlist.
func (s *Service) ServeHybridAudioPlaylist(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, profile, track, rawQuery string) error {
	if !isValidProfileHash(profile) {
		return ErrInvalidRequest
	}
	if _, _, err := parseHybridAudioTrack(track); err != nil {
		return err
	}
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	startMS, err := parseStartMSQuery(rawQuery)
	if err != nil {
		return err
	}
	tq := ticketQueryOnly(rawQuery)

	if cached, idxErr := s.getOrLoadIndex(ctx, asset, backend); idxErr == nil && len(cached.segments) > 0 {
		body, err := cmaf.BuildNaturalGOPPlaylist(cmaf.NaturalGOPPlaylistSpec{
			InitURI:  appendQuery("init.mp4", tq),
			StartMS:  startMS,
			Segments: cached.segments,
			SegmentURI: func(index int, _ cmaf.SegmentSpec) string {
				return appendQuery(fmt.Sprintf("seg/%d.m4s", index), tq)
			},
		})
		if err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
		}
		writeBytesResponse(w, r, contentTypeHLS, cacheControlPlaylist, body)
		return nil
	}

	durMS := asset.DurationMS
	if durMS <= 0 {
		return ErrInvalidRequest
	}
	body, err := cmaf.BuildFixedGridPlaylist(cmaf.FixedGridPlaylistSpec{
		DurationMS: durMS,
		GridMS:     s.gridMS,
		StartMS:    startMS,
		InitURI:    appendQuery("init.mp4", tq),
		SegmentURI: func(index int, _, _ int64) string {
			return appendQuery(fmt.Sprintf("seg/%d.m4s", index), tq)
		},
	})
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	writeBytesResponse(w, r, contentTypeHLS, cacheControlPlaylist, body)
	return nil
}

// ServeHybridAudioSegment implements Tier 2 Demuxed Hybrid audio-only CMAF init
// (segIndex == -1) and media segment (segIndex >= 0) delivery through segcache.Store
// and TranscodeProvider (mode = "audio_cmaf").
func (s *Service) ServeHybridAudioSegment(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	claims ticket.Claims,
	assetID int64,
	profile, track string,
	segIndex int,
) error {
	if !isValidProfileHash(profile) {
		return ErrInvalidRequest
	}
	if segIndex < -1 {
		return ErrInvalidSegment
	}
	audioIdx, canonicalTrack, err := parseHybridAudioTrack(track)
	if err != nil {
		return err
	}
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}

	var (
		cached   *cachedMediaIndex
		schedule []cmaf.SegmentSpec
		startMS  int64
		durMS    int64
	)
	if idxCached, idxErr := s.getOrLoadIndex(ctx, asset, backend); idxErr == nil && len(idxCached.segments) > 0 {
		cached = idxCached
		schedule = idxCached.segments
		if segIndex >= 0 {
			if segIndex >= len(schedule) {
				return ErrInvalidSegment
			}
			startMS = schedule[segIndex].StartMS
			durMS = schedule[segIndex].DurationMS()
		}
	} else {
		startMS, durMS, err = s.gridSlotBounds(asset.DurationMS, segIndex)
		if err != nil {
			return err
		}
	}

	key := segcache.SegmentKey{
		AssetID:       asset.AssetID,
		MediaRevision: asset.MediaRevision,
		ProfileHash:   profile,
		Track:         canonicalTrack,
		Index:         segIndex,
	}
	data, err := s.segments.GetOrCompute(ctx, key, func(computeCtx context.Context) ([]byte, error) {
		if s.transcoder == nil {
			return nil, ErrNoTranscoder
		}
		var specPtr *TranscodeSpec
		if spec, ok := s.LookupTranscodeSpec(profile); ok {
			specCopy := spec
			specPtr = &specCopy
		}
		req := TranscodeRequest{
			Mode:            TranscodeModeAudioCMAF,
			Asset:           asset,
			Backend:         backend,
			Claims:          claims,
			ProfileHash:     profile,
			Track:           canonicalTrack,
			AudioTrackIdx:   audioIdx,
			SegmentIndex:    segIndex,
			GridMS:          s.gridMS,
			StartMS:         startMS,
			DurationMS:      durMS,
			Spec:            specPtr,
			SegmentSchedule: schedule,
		}
		if cached != nil && isCMAFIndexableContainer(asset.Container, asset.RelPath) {
			if audioPos := findAudioTrackPos(cached.index, audioIdx); audioPos >= 0 {
				req.DemuxInputFormat = "mp4"
				req.DemuxWindowReader = func(readCtx context.Context, winStartMS, winMS int64) (io.ReadCloser, error) {
					return s.streamDemuxWindow(readCtx, asset, backend, cached, false, audioPos, winStartMS, winMS)
				}
			}
		}
		return s.transcoder.EnsureSegment(computeCtx, req)
	})
	if err != nil {
		return err
	}
	writeBytesResponse(w, r, contentTypeMP4Audio, cacheControlImmutable, data)
	return nil
}

// abrLadderRung defines one canonical Tier 3 adaptive bitrate rendition tier.
type abrLadderRung struct {
	name       string
	width      int
	height     int
	bitrateBPS int64
}

var canonicalABRLadder = []abrLadderRung{
	{name: "2160p-20m", width: 3840, height: 2160, bitrateBPS: 20_000_000},
	{name: "1080p-8m", width: 1920, height: 1080, bitrateBPS: 8_000_000},
	{name: "1080p-4m", width: 1920, height: 1080, bitrateBPS: 4_000_000},
	{name: "720p-3m", width: 1280, height: 720, bitrateBPS: 3_000_000},
	{name: "480p-1500k", width: 854, height: 480, bitrateBPS: 1_500_000},
}

type transcodeMasterMeta struct {
	vcodec           string
	acodec           string
	width            int
	height           int
	bps              int64
	bitDepth         int
	audioChannels    int
	selectedAudioIdx int
	toneMapSDR       bool
	burnSubtitleIdx  int
}

// ServeTranscodeMaster implements Tier 3 Windowed Deterministic Transcode
// HLS v7 master.m3u8 generation with explicit RFC 6381 CODECS and multi-rung
// ABR ladder variants so MSE clients (hls.js / AVPlayer) initialize
// SourceBuffers accurately and can step down smoothly under congestion.
func (s *Service) ServeTranscodeMaster(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, profile, rawQuery string) error {
	if !isValidProfileHash(profile) {
		return ErrInvalidRequest
	}
	asset, _, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	if asset.DurationMS <= 0 {
		return ErrInvalidRequest
	}
	if _, err := parseStartMSQuery(rawQuery); err != nil {
		return err
	}

	meta := resolveTranscodeMasterMeta(s, profile, asset)
	codecs := buildTranscodeRFC6381Codecs(meta.vcodec, meta.acodec, meta.bitDepth, len(asset.AudioTracks) > 0)

	query := ticketQueryOnly(rawQuery)
	if rawStart := ticket.ExtractQueryParam(rawQuery, "start_ms"); rawStart != "" {
		if query != "" {
			query += "&start_ms=" + rawStart
		} else {
			query = "start_ms=" + rawStart
		}
	}

	variants := make([]cmaf.VideoRendition, 0, len(canonicalABRLadder)+1)
	variants = append(variants, cmaf.VideoRendition{
		BandwidthBPS: meta.bps,
		Width:        meta.width,
		Height:       meta.height,
		Codec:        codecs,
		URI:          "main.m3u8",
	})

	if meta.burnSubtitleIdx < 0 && !isAtOrBelowLowestABRRung(meta.width, meta.height, meta.bps) {
		for _, rung := range canonicalABRLadder {
			if rung.bitrateBPS >= meta.bps {
				continue
			}
			if meta.width > 0 && meta.height > 0 && rung.width > meta.width && rung.height > meta.height {
				continue
			}
			rungW, rungH := fitEvenDimensions(meta.width, meta.height, rung.width, rung.height)
			if rungW <= 0 || rungH <= 0 {
				continue
			}
			rungSpec := TranscodeSpec{
				VideoCodec:       meta.vcodec,
				AudioCodec:       meta.acodec,
				TargetWidth:      rungW,
				TargetHeight:     rungH,
				VideoBitrateBPS:  rung.bitrateBPS,
				AudioChannels:    meta.audioChannels,
				TargetBitDepth:   meta.bitDepth,
				ToneMapSDR:       meta.toneMapSDR,
				SelectedAudioIdx: meta.selectedAudioIdx,
				BurnSubtitleIdx:  -1,
			}
			rungProfile := buildABRRungProfileHash(rung.name, rungSpec)
			if !isValidProfileHash(rungProfile) || rungProfile == profile {
				continue
			}
			s.RegisterTranscodeSpec(rungProfile, rungSpec)
			variants = append(variants, cmaf.VideoRendition{
				BandwidthBPS: rung.bitrateBPS,
				Width:        rungW,
				Height:       rungH,
				Codec:        codecs,
				URI:          resolveTranscodeSiblingURI(r, assetID, profile, rungProfile),
			})
		}
	}

	body, err := cmaf.BuildMasterPlaylist(cmaf.MasterPlaylistSpec{
		Variants: variants,
		Query:    query,
	})
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	writeBytesResponse(w, r, contentTypeHLS, cacheControlPlaylist, body)
	return nil
}

func resolveTranscodeMasterMeta(s *Service, profile string, asset AssetMeta) transcodeMasterMeta {
	meta := transcodeMasterMeta{
		selectedAudioIdx: defaultAudioTrackIndex(asset),
		burnSubtitleIdx:  -1,
	}
	if len(asset.AudioTracks) > 0 {
		meta.audioChannels = 2
	}
	if spec, ok := s.LookupTranscodeSpec(profile); ok {
		meta.vcodec = strings.ToLower(strings.TrimSpace(spec.VideoCodec))
		meta.acodec = strings.ToLower(strings.TrimSpace(spec.AudioCodec))
		meta.width = spec.TargetWidth
		meta.height = spec.TargetHeight
		meta.bps = spec.VideoBitrateBPS
		meta.bitDepth = spec.TargetBitDepth
		if spec.AudioChannels > 0 {
			meta.audioChannels = spec.AudioChannels
		}
		meta.toneMapSDR = spec.ToneMapSDR
		meta.selectedAudioIdx = spec.SelectedAudioIdx
		meta.burnSubtitleIdx = spec.BurnSubtitleIdx
	}
	lower := strings.ToLower(profile)
	if meta.vcodec == "" {
		switch {
		case strings.Contains(lower, "av1"):
			meta.vcodec = "av1"
		case strings.Contains(lower, "hevc"), strings.Contains(lower, "h265"):
			meta.vcodec = "hevc"
		default:
			meta.vcodec = "h264"
		}
	}
	if meta.acodec == "" {
		if strings.Contains(lower, "opus") {
			meta.acodec = "opus"
		} else {
			meta.acodec = "aac"
		}
	}
	if meta.bitDepth <= 0 {
		if strings.Contains(lower, "10bit") {
			meta.bitDepth = 10
		} else {
			meta.bitDepth = 8
		}
	}
	if meta.bps <= 0 {
		switch {
		case strings.HasPrefix(lower, "2160p"):
			meta.bps = 20_000_000
		case strings.HasPrefix(lower, "1080p-8m"):
			meta.bps = 8_000_000
		case strings.HasPrefix(lower, "1080p"):
			meta.bps = 4_000_000
		case strings.HasPrefix(lower, "720p"):
			meta.bps = 3_000_000
		case strings.HasPrefix(lower, "480p"):
			meta.bps = 1_500_000
		default:
			meta.bps = estimateBandwidthBPS(asset, asset.DurationMS)
		}
	}
	if meta.width <= 0 || meta.height <= 0 {
		switch {
		case strings.HasPrefix(lower, "2160p"):
			meta.width, meta.height = 3840, 2160
		case strings.HasPrefix(lower, "1080p"):
			meta.width, meta.height = 1920, 1080
		case strings.HasPrefix(lower, "720p"):
			meta.width, meta.height = 1280, 720
		case strings.HasPrefix(lower, "480p"):
			meta.width, meta.height = 854, 480
		default:
			if asset.Video != nil && asset.Video.Width > 0 && asset.Video.Height > 0 {
				meta.width, meta.height = asset.Video.Width, asset.Video.Height
			} else {
				meta.width, meta.height = 1920, 1080
			}
		}
	}
	return meta
}

func isAtOrBelowLowestABRRung(width, height int, bps int64) bool {
	lowest := canonicalABRLadder[len(canonicalABRLadder)-1]
	if bps <= lowest.bitrateBPS {
		return true
	}
	if width > 0 && height > 0 && width <= lowest.width && height <= lowest.height {
		return true
	}
	return false
}

func buildABRRungProfileHash(rungName string, spec TranscodeSpec) string {
	raw := fmt.Sprintf(
		"%s|v=%s|a=%s|ai=%d|ch=%d|%dx%d@%d|bd=%d|tm=%t|burn=%d",
		rungName, spec.VideoCodec, spec.AudioCodec, spec.SelectedAudioIdx, spec.AudioChannels,
		spec.TargetWidth, spec.TargetHeight, spec.VideoBitrateBPS, spec.TargetBitDepth,
		spec.ToneMapSDR, spec.BurnSubtitleIdx,
	)
	sum := sha256.Sum256([]byte(raw))
	parts := make([]string, 0, 6)
	parts = append(parts, rungName)
	if spec.VideoCodec != "" {
		parts = append(parts, spec.VideoCodec)
	}
	if spec.AudioCodec != "" {
		parts = append(parts, spec.AudioCodec)
	}
	if spec.TargetBitDepth >= 10 {
		parts = append(parts, "10bit")
	}
	parts = append(parts, "abr", hex.EncodeToString(sum[:4]))
	return strings.Join(parts, "-")
}

func fitEvenDimensions(srcW, srcH, maxW, maxH int) (int, int) {
	if srcW <= 0 || srcH <= 0 {
		return roundEvenDown(maxW), roundEvenDown(maxH)
	}
	if maxW <= 0 && maxH <= 0 {
		return roundEvenDown(srcW), roundEvenDown(srcH)
	}
	if maxW > 0 && maxH > 0 {
		if srcW <= maxW && srcH <= maxH {
			return roundEvenDown(srcW), roundEvenDown(srcH)
		}
		boundW := roundEvenDown(maxW)
		boundH := roundEvenDown(maxH)
		if int64(srcW)*int64(boundH) >= int64(boundW)*int64(srcH) {
			outW := boundW
			outH := roundEvenRatio(int64(outW)*int64(srcH), int64(srcW))
			if outH > boundH {
				outH = boundH
			}
			return outW, outH
		}
		outH := boundH
		outW := roundEvenRatio(int64(outH)*int64(srcW), int64(srcH))
		if outW > boundW {
			outW = boundW
		}
		return outW, outH
	}
	if maxW > 0 {
		if srcW <= maxW {
			return roundEvenDown(srcW), roundEvenDown(srcH)
		}
		outW := roundEvenDown(maxW)
		outH := roundEvenRatio(int64(outW)*int64(srcH), int64(srcW))
		return outW, outH
	}
	if srcH <= maxH {
		return roundEvenDown(srcW), roundEvenDown(srcH)
	}
	outH := roundEvenDown(maxH)
	outW := roundEvenRatio(int64(outH)*int64(srcW), int64(srcH))
	return outW, outH
}

func roundEvenDown(v int) int {
	if v <= 0 {
		return 0
	}
	if v < 2 {
		return 2
	}
	return v &^ 1
}

func roundEvenRatio(num, den int64) int {
	if num <= 0 || den <= 0 {
		return 2
	}
	units := (num + den) / (2 * den)
	res := int(units * 2)
	if res < 2 {
		return 2
	}
	return res
}

func buildTranscodeRFC6381Codecs(vcodec, acodec string, bitDepth int, hasAudio bool) string {
	var vTag string
	switch vcodec {
	case "av1":
		if bitDepth >= 10 {
			vTag = "av01.0.08M.10"
		} else {
			vTag = "av01.0.04M.08"
		}
	case "hevc", "h265":
		if bitDepth >= 10 {
			vTag = "hvc1.2.4.L120.B0"
		} else {
			vTag = "hvc1.1.6.L120.B0"
		}
	default:
		vTag = "avc1.640028"
	}
	if !hasAudio {
		return vTag
	}
	aTag := "mp4a.40.2"
	if acodec == "opus" {
		aTag = "opus"
	}
	return vTag + "," + aTag
}

// ServeTranscodePlaylist implements Tier 3 Windowed Deterministic Transcode
// 0ms fixed-grid main.m3u8 generation purely from AssetMeta.DurationMS.
func (s *Service) ServeTranscodePlaylist(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, profile, rawQuery string) error {
	if !isValidProfileHash(profile) {
		return ErrInvalidRequest
	}
	asset, _, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	if asset.DurationMS <= 0 {
		return ErrInvalidRequest
	}
	startMS, err := parseStartMSQuery(rawQuery)
	if err != nil {
		return err
	}
	tq := ticketQueryOnly(rawQuery)
	body, err := cmaf.BuildFixedGridPlaylist(cmaf.FixedGridPlaylistSpec{
		DurationMS: asset.DurationMS,
		GridMS:     s.gridMS,
		StartMS:    startMS,
		InitURI:    appendQuery("init.mp4", tq),
		SegmentURI: func(index int, _, _ int64) string {
			return appendQuery(fmt.Sprintf("seg/%d.m4s", index), tq)
		},
	})
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	writeBytesResponse(w, r, contentTypeHLS, cacheControlPlaylist, body)
	return nil
}

// ServeTranscodeSegment implements Tier 3 Windowed Deterministic Transcode
// init.mp4 (segIndex == -1) and segN.m4s (segIndex >= 0) delivery through
// segcache.Store and TranscodeProvider (mode = "window_cmaf").
func (s *Service) ServeTranscodeSegment(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	claims ticket.Claims,
	assetID int64,
	profile string,
	segIndex int,
) error {
	if !isValidProfileHash(profile) {
		return ErrInvalidRequest
	}
	if segIndex < -1 {
		return ErrInvalidSegment
	}
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	startMS, durMS, err := s.gridSlotBounds(asset.DurationMS, segIndex)
	if err != nil {
		return err
	}

	key := segcache.SegmentKey{
		AssetID:       asset.AssetID,
		MediaRevision: asset.MediaRevision,
		ProfileHash:   profile,
		Track:         "muxed",
		Index:         segIndex,
	}
	data, err := s.segments.GetOrCompute(ctx, key, func(computeCtx context.Context) ([]byte, error) {
		if s.transcoder == nil {
			return nil, ErrNoTranscoder
		}
		var specPtr *TranscodeSpec
		if spec, ok := s.LookupTranscodeSpec(profile); ok {
			specCopy := spec
			specPtr = &specCopy
		}
		audioIdx := defaultAudioTrackIndex(asset)
		if specPtr != nil && specPtr.SelectedAudioIdx >= 0 && hasAudioTrackIndex(asset, specPtr.SelectedAudioIdx) {
			audioIdx = specPtr.SelectedAudioIdx
		}
		req := TranscodeRequest{
			Mode:          TranscodeModeWindowCMAF,
			Asset:         asset,
			Backend:       backend,
			Claims:        claims,
			ProfileHash:   profile,
			Track:         "muxed",
			AudioTrackIdx: audioIdx,
			SegmentIndex:  segIndex,
			GridMS:        s.gridMS,
			StartMS:       startMS,
			DurationMS:    durMS,
			Spec:          specPtr,
		}
		needsEmbeddedSub := specPtr != nil && specPtr.BurnSubtitleIdx >= 0 && !isExternalSubtitleIndex(asset, specPtr.BurnSubtitleIdx)
		if !needsEmbeddedSub && isCMAFIndexableContainer(asset.Container, asset.RelPath) {
			if cached, idxErr := s.getOrLoadIndex(computeCtx, asset, backend); idxErr == nil && cached.index.VideoTrack != nil && len(cached.segments) > 0 {
				audioPos := -1
				canDemux := true
				if audioIdx >= 0 {
					audioPos = findAudioTrackPos(cached.index, audioIdx)
					if audioPos < 0 {
						canDemux = false
					}
				} else if len(asset.AudioTracks) > 0 {
					canDemux = false
				}
				if canDemux {
					req.DemuxInputFormat = "mp4"
					req.DemuxWindowReader = func(readCtx context.Context, winStartMS, winMS int64) (io.ReadCloser, error) {
						return s.streamDemuxWindow(readCtx, asset, backend, cached, true, audioPos, winStartMS, winMS)
					}
				}
			}
		}
		return s.transcoder.EnsureSegment(computeCtx, req)
	})
	if err != nil {
		return err
	}

	ct := contentTypeISOSegment
	if segIndex == -1 {
		ct = contentTypeMP4Video
	}
	writeBytesResponse(w, r, ct, cacheControlImmutable, data)
	return nil
}

// ServeProgressive delegates a protocol-neutral progressive transcode fallback
// stream (with millisecond StartMS) to the configured TranscodeProvider.
func (s *Service) ServeProgressive(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	claims ticket.Claims,
	assetID int64,
	req ProgressiveRequest,
) error {
	if s.transcoder == nil {
		return ErrNoTranscoder
	}
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	req.Asset = asset
	req.Backend = backend
	req.Claims = claims
	return s.transcoder.ServeProgressive(ctx, w, r, req)
}

// ServeBlob serves immutable content-addressed blobs (artwork, extracted
// subtitles, deduplicated ASS fonts) from blob.Store with strong ETag,
// If-None-Match -> 304 Not Modified, and immutable Cache-Control headers.
func (s *Service) ServeBlob(ctx context.Context, w http.ResponseWriter, r *http.Request, blobKey string) error {
	if !blob.IsValidKey(blobKey) {
		return fmt.Errorf("%w: invalid blob key", ErrInvalidRequest)
	}
	if s.blobs == nil {
		return ErrBlobNotFound
	}
	info, err := s.blobs.Stat(ctx, blobKey)
	if err != nil {
		return mapBlobError(err)
	}

	etag := `"` + blobKey + `"`
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", cacheControlImmutable)
	if !info.ModTime.IsZero() {
		w.Header().Set("Last-Modified", info.ModTime.UTC().Format(http.TimeFormat))
	}
	if ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return nil
	}

	rc, size, err := s.blobs.Get(ctx, blobKey)
	if err != nil {
		return mapBlobError(err)
	}
	defer func() { _ = rc.Close() }()

	var sniffBuf [512]byte
	n, readErr := io.ReadFull(rc, sniffBuf[:])
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return readErr
	}
	prefix := sniffBuf[:n]
	w.Header().Set("Content-Type", detectBlobContentType(prefix))
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return nil
	}
	w.WriteHeader(http.StatusOK)
	if len(prefix) > 0 {
		if _, err := w.Write(prefix); err != nil {
			return err
		}
	}
	if int64(len(prefix)) < size {
		if _, err := io.Copy(w, rc); err != nil {
			return err
		}
	}
	return nil
}

// --- Internal helpers ---

func (s *Service) resolveAsset(ctx context.Context, assetID int64) (AssetMeta, storage.Backend, error) {
	if assetID <= 0 {
		return AssetMeta{}, nil, ErrInvalidRequest
	}
	if s.assets == nil {
		return AssetMeta{}, nil, ErrAssetNotFound
	}
	meta, backend, err := s.assets.ResolveAsset(ctx, assetID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) || errors.Is(err, ErrAssetNotFound) {
			return AssetMeta{}, nil, ErrAssetNotFound
		}
		return AssetMeta{}, nil, err
	}
	if backend == nil || meta.RelPath == "" {
		return AssetMeta{}, nil, ErrAssetNotFound
	}
	return meta, backend, nil
}

func (s *Service) gridSlotBounds(durationMS int64, segIndex int) (startMS, durMS int64, err error) {
	if segIndex == -1 {
		return 0, 0, nil
	}
	if segIndex < 0 {
		return 0, 0, ErrInvalidSegment
	}
	startMS = int64(segIndex) * s.gridMS
	if durationMS > 0 {
		if startMS >= durationMS {
			return 0, 0, ErrInvalidSegment
		}
		durMS = min(s.gridMS, durationMS-startMS)
	} else {
		durMS = s.gridMS
	}
	return startMS, durMS, nil
}

func (s *Service) getOrLoadIndex(ctx context.Context, asset AssetMeta, backend storage.Backend) (*cachedMediaIndex, error) {
	key := indexCacheKey{assetID: asset.AssetID, mediaRev: asset.MediaRevision}
	return s.indexCache.getOrLoad(ctx, key, func(loadCtx context.Context) (*cachedMediaIndex, error) {
		ra, size, err := backend.OpenReaderAt(loadCtx, asset.RelPath)
		if err != nil {
			return nil, mapStorageError(err)
		}
		defer func() { _ = ra.Close() }()

		videoIdx := resolveVideoTrackIndex(asset)
		audioIdxs := selectCMAFAudioTrackIndices(asset)
		idx, err := cmaf.IndexMultiAudio(ra, size, videoIdx, audioIdxs)
		if err != nil && len(audioIdxs) > 0 {
			// Fall back to video-only indexing so Tier 2 Demuxed Hybrid can still
			// serve pure-Go CMAF video even when audio tracks are non-CMAF codecs.
			idx, err = cmaf.IndexMultiAudio(ra, size, videoIdx, nil)
		}
		if err != nil {
			return nil, err
		}

		var videoCodec string
		if idx.VideoTrack != nil {
			if cs, csErr := cmaf.CodecString(*idx.VideoTrack); csErr == nil {
				videoCodec = cs
			}
		}
		audioCodecs := make([]string, len(idx.AudioTracks))
		for i, tr := range idx.AudioTracks {
			if cs, csErr := cmaf.CodecString(tr.Config); csErr == nil {
				audioCodecs[i] = cs
			}
		}
		memBytes := idx.MemoryBytes()
		if memBytes < 1024 {
			memBytes = 1024
		}
		return &cachedMediaIndex{
			index:       idx,
			segments:    idx.Segments(s.gridMS),
			videoCodec:  videoCodec,
			audioCodecs: audioCodecs,
			sizeBytes:   memBytes,
		}, nil
	})
}

func resolveVideoTrackIndex(asset AssetMeta) int {
	taken := make(map[int]bool, len(asset.AudioTracks)+len(asset.Subtitles))
	for _, a := range asset.AudioTracks {
		if a.Index >= 0 {
			taken[a.Index] = true
		}
	}
	for _, sub := range asset.Subtitles {
		if !sub.IsExternal && sub.Index >= 0 {
			taken[sub.Index] = true
		}
	}
	for idx := 0; idx < 16; idx++ {
		if !taken[idx] {
			return idx
		}
	}
	return 0
}

func selectCMAFAudioTrackIndices(asset AssetMeta) []int {
	if len(asset.AudioTracks) == 0 {
		return nil
	}
	seen := make(map[int]bool, len(asset.AudioTracks))
	out := make([]int, 0, len(asset.AudioTracks))
	for _, tr := range asset.AudioTracks {
		if tr.Index < 0 || seen[tr.Index] {
			continue
		}
		if tr.Codec != "" && !isCMAFAudioCodecName(tr.Codec) {
			continue
		}
		seen[tr.Index] = true
		out = append(out, tr.Index)
	}
	return out
}

func isCMAFAudioCodecName(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "aac", "mp4a", "opus", "ac3", "ac-3", "eac3", "ec-3", "flac":
		return true
	default:
		return false
	}
}

func resolveRemuxTrack(idx *cmaf.MultiAudioIndex, track string) (isVideo bool, audioPos int, canonical string, err error) {
	if track == "video" {
		if idx.VideoTrack == nil {
			return false, -1, "", ErrTrackNotFound
		}
		return true, -1, "video", nil
	}
	if raw, ok := strings.CutPrefix(track, "audio-"); ok {
		n, parseErr := strconv.Atoi(raw)
		if parseErr != nil || n < 0 {
			return false, -1, "", ErrTrackNotFound
		}
		for pos, tr := range idx.AudioTracks {
			if tr.ContainerTrackIndex == n {
				return false, pos, fmt.Sprintf("audio-%d", tr.ContainerTrackIndex), nil
			}
		}
		if n < len(idx.AudioTracks) {
			return false, n, fmt.Sprintf("audio-%d", idx.AudioTracks[n].ContainerTrackIndex), nil
		}
	}
	return false, -1, "", ErrTrackNotFound
}

func parseHybridAudioTrack(track string) (audioIdx int, canonical string, err error) {
	raw := track
	if trimmed, ok := strings.CutPrefix(track, "audio-"); ok {
		raw = trimmed
	}
	n, parseErr := strconv.Atoi(raw)
	if parseErr != nil || n < 0 {
		return -1, "", ErrTrackNotFound
	}
	return n, fmt.Sprintf("audio-%d", n), nil
}

func defaultAudioTrackIndex(asset AssetMeta) int {
	if len(asset.AudioTracks) == 0 {
		return -1
	}
	for _, tr := range asset.AudioTracks {
		if tr.IsDefault {
			return tr.Index
		}
	}
	return asset.AudioTracks[0].Index
}

func indexAudioMeta(tracks []TrackMeta) map[int]TrackMeta {
	out := make(map[int]TrackMeta, len(tracks))
	for _, tr := range tracks {
		out[tr.Index] = tr
	}
	return out
}

func estimateBandwidthBPS(asset AssetMeta, durationMS int64) int64 {
	if durationMS <= 0 {
		durationMS = asset.DurationMS
	}
	if asset.FileSize > 0 && durationMS > 0 {
		bps := (asset.FileSize * 8 * 1000) / durationMS
		if bps > 0 {
			return bps
		}
	}
	return cmaf.DefaultBandwidthBPS
}

func inferHybridAudioCodecString(profile string) string {
	if strings.Contains(strings.ToLower(profile), "opus") {
		return "Opus"
	}
	return "mp4a.40.2"
}

func isValidProfileHash(profile string) bool {
	if len(profile) == 0 || len(profile) > 128 {
		return false
	}
	if strings.Contains(profile, "..") {
		return false
	}
	for i := 0; i < len(profile); i++ {
		c := profile[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			continue
		}
		return false
	}
	return true
}

func ticketQueryOnly(rawQuery string) string {
	tok := ticket.ExtractQueryParam(rawQuery, ticket.QueryParam)
	if tok == "" {
		return ""
	}
	return ticket.QueryParam + "=" + tok
}

func appendQuery(uri, query string) string {
	if query == "" {
		return uri
	}
	if strings.Contains(uri, "?") {
		return uri + "&" + query
	}
	return uri + "?" + query
}

func parseStartMSQuery(rawQuery string) (int64, error) {
	raw := ticket.ExtractQueryParam(rawQuery, "start_ms")
	if raw == "" {
		return 0, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("%w: invalid start_ms", ErrInvalidRequest)
	}
	return v, nil
}

func resolveAssetContentType(asset AssetMeta) string {
	if ct := strings.TrimSpace(asset.ContentType); ct != "" {
		return ct
	}
	key := strings.ToLower(strings.TrimSpace(asset.Container))
	if key == "" {
		key = strings.TrimPrefix(strings.ToLower(path.Ext(asset.RelPath)), ".")
	}
	switch key {
	case "mp4", "m4v":
		return "video/mp4"
	case "mov":
		return "video/quicktime"
	case "mkv", "matroska":
		return "video/x-matroska"
	case "webm":
		return "video/webm"
	case "ts", "m2ts", "mpegts":
		return "video/mp2t"
	case "m4a":
		return "audio/mp4"
	case "mp3":
		return "audio/mpeg"
	case "flac":
		return "audio/flac"
	case "ogg", "opus":
		return "audio/ogg"
	default:
		return "application/octet-stream"
	}
}

func detectBlobContentType(prefix []byte) string {
	if len(prefix) == 0 {
		return "application/octet-stream"
	}
	trimmed := strings.TrimSpace(string(prefix))
	switch {
	case strings.HasPrefix(trimmed, "WEBVTT"):
		return "text/vtt; charset=utf-8"
	case strings.HasPrefix(trimmed, "[Script Info]"):
		return "text/x-ssa; charset=utf-8"
	}
	if len(prefix) >= 4 {
		switch {
		case prefix[0] == 0x00 && prefix[1] == 0x01 && prefix[2] == 0x00 && prefix[3] == 0x00:
			return "font/ttf"
		case string(prefix[:4]) == "OTTO":
			return "font/otf"
		case string(prefix[:4]) == "wOFF":
			return "font/woff"
		case string(prefix[:4]) == "wOF2":
			return "font/woff2"
		}
	}
	return http.DetectContentType(prefix)
}

func ifNoneMatchMatches(headerVal, etag string) bool {
	if headerVal == "" {
		return false
	}
	for part := range strings.SplitSeq(headerVal, ",") {
		cand := strings.TrimSpace(part)
		if cand == "*" || cand == etag || strings.TrimPrefix(cand, "W/") == etag {
			return true
		}
	}
	return false
}

func writeBytesResponse(w http.ResponseWriter, r *http.Request, contentType, cacheControl string, body []byte) {
	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	if cacheControl != "" {
		w.Header().Set("Cache-Control", cacheControl)
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	if r != nil && r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func mapStorageError(err error) error {
	if errors.Is(err, storage.ErrNotFound) {
		return ErrAssetNotFound
	}
	if errors.Is(err, storage.ErrInvalidPath) || errors.Is(err, storage.ErrOutsideRoot) {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	return err
}

func mapBlobError(err error) error {
	if errors.Is(err, blob.ErrNotFound) {
		return ErrBlobNotFound
	}
	if errors.Is(err, blob.ErrInvalidKey) {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	return err
}

// --- Bounded LRU CMAF index cache with singleflight deduplication ---

type indexCacheKey struct {
	assetID  int64
	mediaRev int32
}

type cachedMediaIndex struct {
	index       *cmaf.MultiAudioIndex
	segments    []cmaf.SegmentSpec
	videoCodec  string
	audioCodecs []string
	sizeBytes   int64
}

type indexCacheEntry struct {
	key   indexCacheKey
	value *cachedMediaIndex
}

type indexFlight struct {
	done  chan struct{}
	value *cachedMediaIndex
	err   error
}

type mediaIndexCache struct {
	maxItems int
	maxBytes int64

	mu        sync.Mutex
	usedBytes int64
	items     map[indexCacheKey]*list.Element
	lru       *list.List

	flightMu sync.Mutex
	flights  map[indexCacheKey]*indexFlight
}

func newMediaIndexCache(maxItems int, maxBytes int64) *mediaIndexCache {
	if maxItems <= 0 {
		maxItems = defaultIndexCacheMaxItems
	}
	if maxBytes <= 0 {
		maxBytes = defaultIndexCacheMaxBytes
	}
	return &mediaIndexCache{
		maxItems: maxItems,
		maxBytes: maxBytes,
		items:    make(map[indexCacheKey]*list.Element),
		lru:      list.New(),
		flights:  make(map[indexCacheKey]*indexFlight),
	}
}

func (c *mediaIndexCache) get(key indexCacheKey) (*cachedMediaIndex, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return nil, false
	}
	c.lru.MoveToFront(el)
	return el.Value.(*indexCacheEntry).value, true
}

func (c *mediaIndexCache) put(key indexCacheKey, val *cachedMediaIndex) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		old := el.Value.(*indexCacheEntry)
		c.usedBytes -= old.value.sizeBytes
		old.value = val
		c.usedBytes += val.sizeBytes
		c.lru.MoveToFront(el)
		c.evictLocked()
		return
	}
	el := c.lru.PushFront(&indexCacheEntry{key: key, value: val})
	c.items[key] = el
	c.usedBytes += val.sizeBytes
	c.evictLocked()
}

func (c *mediaIndexCache) evictLocked() {
	for (c.lru.Len() > c.maxItems || c.usedBytes > c.maxBytes) && c.lru.Len() > 1 {
		victim := c.lru.Back()
		if victim == nil {
			break
		}
		ent := victim.Value.(*indexCacheEntry)
		c.usedBytes -= ent.value.sizeBytes
		delete(c.items, ent.key)
		c.lru.Remove(victim)
	}
}

func (c *mediaIndexCache) getOrLoad(
	ctx context.Context,
	key indexCacheKey,
	load func(context.Context) (*cachedMediaIndex, error),
) (*cachedMediaIndex, error) {
	if val, ok := c.get(key); ok {
		return val, nil
	}

	c.flightMu.Lock()
	if val, ok := c.get(key); ok {
		c.flightMu.Unlock()
		return val, nil
	}
	if f, ok := c.flights[key]; ok {
		c.flightMu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-f.done:
			return f.value, f.err
		}
	}
	f := &indexFlight{done: make(chan struct{})}
	c.flights[key] = f
	c.flightMu.Unlock()

	val, err := load(ctx)
	if err == nil && val != nil {
		c.put(key, val)
		f.value = val
	} else {
		f.err = err
	}
	close(f.done)

	c.flightMu.Lock()
	delete(c.flights, key)
	c.flightMu.Unlock()

	return val, err
}

// --- Hybrid relative URI resolution & Demux-at-Edge GOP window streaming ---

func resolveHybridVideoURI(r *http.Request, assetID int64, profile string) string {
	if r != nil && r.URL != nil && r.URL.Path != "" {
		p := path.Clean(r.URL.Path)
		var (
			base    string
			matched bool
		)
		if prefix, ok := strings.CutSuffix(p, "/hybrid/"+profile+"/master.m3u8"); ok {
			base = prefix
			matched = true
		} else if idx := strings.LastIndex(p, "/hybrid/"); idx >= 0 && strings.HasSuffix(p, "/master.m3u8") {
			base = p[:idx]
			matched = true
		}
		if matched {
			if fwd := sanitizeForwardedPrefix(r.Header.Get("X-Forwarded-Prefix")); fwd != "" &&
				base != fwd && !strings.HasPrefix(base, fwd+"/") {
				base = fwd + base
			}
			candidate := path.Clean(base + "/remux/video/main.m3u8")
			if cmaf.ValidManifestURI(candidate) {
				return candidate
			}
		}
	}
	return fmt.Sprintf("/media/v1/assets/%d/remux/video/main.m3u8", assetID)
}

func resolveTranscodeSiblingURI(r *http.Request, assetID int64, profile, rungProfile string) string {
	if r != nil && r.URL != nil && r.URL.Path != "" {
		p := path.Clean(r.URL.Path)
		var (
			base    string
			matched bool
		)
		if prefix, ok := strings.CutSuffix(p, "/"+profile+"/master.m3u8"); ok {
			base = prefix
			matched = true
		} else if idx := strings.LastIndex(p, "/transcode/"); idx >= 0 && strings.HasSuffix(p, "/master.m3u8") {
			base = p[:idx+len("/transcode")]
			matched = true
		}
		if matched {
			if fwd := sanitizeForwardedPrefix(r.Header.Get("X-Forwarded-Prefix")); fwd != "" &&
				base != fwd && !strings.HasPrefix(base, fwd+"/") {
				base = fwd + base
			}
			candidate := path.Clean(base + "/" + rungProfile + "/main.m3u8")
			if cmaf.ValidManifestURI(candidate) {
				return candidate
			}
		}
	}
	fallback := fmt.Sprintf("/media/v1/assets/%d/transcode/%s/main.m3u8", assetID, rungProfile)
	if r != nil {
		if fwd := sanitizeForwardedPrefix(r.Header.Get("X-Forwarded-Prefix")); fwd != "" {
			candidate := path.Clean(fwd + fallback)
			if cmaf.ValidManifestURI(candidate) {
				return candidate
			}
		}
	}
	return fallback
}

func sanitizeForwardedPrefix(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if i := strings.IndexByte(raw, ','); i >= 0 {
		raw = strings.TrimSpace(raw[:i])
	}
	if !strings.HasPrefix(raw, "/") || strings.Contains(raw, "..") {
		return ""
	}
	cleaned := path.Clean(raw)
	if cleaned == "/" || cleaned == "." || !strings.HasPrefix(cleaned, "/") {
		return ""
	}
	return cleaned
}

func isCMAFIndexableContainer(container, relPath string) bool {
	key := strings.ToLower(strings.TrimSpace(container))
	if key == "" {
		key = strings.TrimPrefix(strings.ToLower(path.Ext(relPath)), ".")
	}
	switch key {
	case "mp4", "m4v", "mov", "mkv", "matroska", "webm":
		return true
	default:
		return false
	}
}

func findAudioTrackPos(idx *cmaf.MultiAudioIndex, containerTrackIdx int) int {
	if idx == nil || containerTrackIdx < 0 {
		return -1
	}
	for pos, tr := range idx.AudioTracks {
		if tr.ContainerTrackIndex == containerTrackIdx {
			return pos
		}
	}
	return -1
}

func hasAudioTrackIndex(asset AssetMeta, idx int) bool {
	if len(asset.AudioTracks) == 0 {
		return false
	}
	for _, tr := range asset.AudioTracks {
		if tr.Index == idx {
			return true
		}
	}
	return false
}

func isExternalSubtitleIndex(asset AssetMeta, idx int) bool {
	for _, sub := range asset.Subtitles {
		if sub.Index == idx {
			return sub.IsExternal || sub.BlobKey != ""
		}
	}
	return false
}

// selectWindowSegments returns the keyframe-aligned natural GOP segments
// covering [startMS, startMS + windowMS), or [startMS, EOF) when windowMS <= 0.
func selectWindowSegments(segments []cmaf.SegmentSpec, startMS, windowMS int64) []cmaf.SegmentSpec {
	if len(segments) == 0 {
		return nil
	}
	if startMS < 0 {
		startMS = 0
	}
	hasEnd := windowMS > 0
	endMS := startMS + windowMS

	out := make([]cmaf.SegmentSpec, 0, min(len(segments), 8))
	for _, seg := range segments {
		if seg.EndMS <= startMS && !(seg.StartMS == startMS && seg.EndMS == startMS) {
			continue
		}
		if hasEnd && seg.StartMS >= endMS {
			break
		}
		out = append(out, seg)
	}
	if len(out) == 0 {
		if startMS < segments[0].StartMS {
			return segments[:1]
		}
		return segments[len(segments)-1:]
	}
	return out
}

// openDemuxWindowStream opens a bounded fMP4 GOP window stream covering
// [startMS, startMS + windowMS) (or [startMS, EOF) when windowMS <= 0) for an
// indexable MP4/MKV asset so FFmpeg only reads the requested GOP window.
func (s *Service) openDemuxWindowStream(
	ctx context.Context,
	asset AssetMeta,
	backend storage.Backend,
	audioTrackIdx int,
	startMS, windowMS int64,
) (io.ReadCloser, error) {
	if !isCMAFIndexableContainer(asset.Container, asset.RelPath) {
		return nil, cmaf.ErrUnsupported
	}
	cached, err := s.getOrLoadIndex(ctx, asset, backend)
	if err != nil {
		return nil, err
	}
	if cached.index.VideoTrack == nil || len(cached.segments) == 0 {
		return nil, ErrTrackNotFound
	}
	audioPos := -1
	if audioTrackIdx >= 0 {
		audioPos = findAudioTrackPos(cached.index, audioTrackIdx)
		if audioPos < 0 {
			return nil, cmaf.ErrUnsupported
		}
	} else if len(asset.AudioTracks) > 0 {
		return nil, cmaf.ErrUnsupported
	}
	return s.streamDemuxWindow(ctx, asset, backend, cached, true, audioPos, startMS, windowMS)
}

func (s *Service) streamDemuxWindow(
	ctx context.Context,
	asset AssetMeta,
	backend storage.Backend,
	cached *cachedMediaIndex,
	includeVideo bool,
	audioPos int,
	startMS, windowMS int64,
) (io.ReadCloser, error) {
	if cached == nil || cached.index == nil || len(cached.segments) == 0 {
		return nil, ErrInvalidSegment
	}
	if includeVideo && cached.index.VideoTrack == nil {
		return nil, ErrTrackNotFound
	}
	if !includeVideo && (audioPos < 0 || audioPos >= len(cached.index.AudioTracks)) {
		return nil, ErrTrackNotFound
	}

	selected := selectWindowSegments(cached.segments, startMS, windowMS)
	if len(selected) == 0 {
		return nil, ErrInvalidSegment
	}

	var (
		initBytes []byte
		err       error
	)
	switch {
	case includeVideo && audioPos >= 0:
		vCfg := *cached.index.VideoTrack
		vCfg.TrackID = 1
		aCfg := cached.index.AudioTracks[audioPos].Config
		aCfg.TrackID = 2
		initBytes, err = cmaf.BuildInitSegment([]cmaf.TrackConfig{vCfg, aCfg})
	case includeVideo:
		initBytes, err = cached.index.BuildVideoInitSegment()
	default:
		initBytes, err = cached.index.BuildAudioInitSegment(audioPos)
	}
	if err != nil {
		return nil, err
	}

	ra, _, err := backend.OpenReaderAt(ctx, asset.RelPath)
	if err != nil {
		return nil, mapStorageError(err)
	}

	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = pw.CloseWithError(ctx.Err())
		case <-done:
		}
	}()

	go func() {
		defer close(done)
		defer func() { _ = ra.Close() }()

		if _, wErr := pw.Write(initBytes); wErr != nil {
			_ = pw.CloseWithError(wErr)
			return
		}

		for i, seg := range selected {
			if ctxErr := ctx.Err(); ctxErr != nil {
				_ = pw.CloseWithError(ctxErr)
				return
			}
			seq := uint32(i + 1)
			var (
				segBytes []byte
				segErr   error
			)
			switch {
			case includeVideo && audioPos >= 0:
				vTr, vErr := cached.index.ReadVideoSegment(ra, seg)
				if vErr != nil {
					_ = pw.CloseWithError(vErr)
					return
				}
				vTr.TrackID = 1
				tracks := make([]cmaf.SegmentTrack, 0, 2)
				tracks = append(tracks, vTr)
				if aTr, aErr := cached.index.ReadAudioSegment(ra, audioPos, seg); aErr == nil && len(aTr.Samples) > 0 {
					aTr.TrackID = 2
					tracks = append(tracks, aTr)
				}
				segBytes, segErr = cmaf.BuildMediaSegment(seq, tracks)
			case includeVideo:
				segBytes, segErr = cached.index.BuildVideoMediaSegment(ra, seq, seg)
			default:
				segBytes, segErr = cached.index.BuildAudioMediaSegment(ra, audioPos, seq, seg)
			}
			if segErr != nil {
				_ = pw.CloseWithError(segErr)
				return
			}
			if _, wErr := pw.Write(segBytes); wErr != nil {
				_ = pw.CloseWithError(wErr)
				return
			}
		}
		_ = pw.Close()
	}()

	return pr, nil
}

// --- Bounded LRU cache for structured TranscodeSpec entries ---

type transcodeSpecEntry struct {
	key  string
	spec TranscodeSpec
}

type transcodeSpecCache struct {
	maxItems int
	mu       sync.Mutex
	items    map[string]*list.Element
	lru      *list.List
}

func newTranscodeSpecCache(maxItems int) *transcodeSpecCache {
	if maxItems <= 0 {
		maxItems = defaultTranscodeSpecCacheItems
	}
	return &transcodeSpecCache{
		maxItems: maxItems,
		items:    make(map[string]*list.Element),
		lru:      list.New(),
	}
}

func (c *transcodeSpecCache) put(key string, spec TranscodeSpec) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		el.Value.(*transcodeSpecEntry).spec = spec
		c.lru.MoveToFront(el)
		return
	}
	el := c.lru.PushFront(&transcodeSpecEntry{key: key, spec: spec})
	c.items[key] = el
	for c.lru.Len() > c.maxItems {
		victim := c.lru.Back()
		if victim == nil {
			break
		}
		delete(c.items, victim.Value.(*transcodeSpecEntry).key)
		c.lru.Remove(victim)
	}
}

func (c *transcodeSpecCache) get(key string) (TranscodeSpec, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return TranscodeSpec{}, false
	}
	c.lru.MoveToFront(el)
	return el.Value.(*transcodeSpecEntry).spec, true
}
