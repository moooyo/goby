package mediaplane

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/kernel/cmaf/hls"
	"github.com/moooyo/goby/internal/kernel/subtitle"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/segcache"
)

const (
	maxHLSSubtitleBytes = 16 << 20 // 16 MiB cap for WebVTT HLS delivery
	maxSubtitleBytes    = 64 << 20 // 64 MiB safety cap for general subtitle conversion
)

// ErrUnsupportedSubtitleFormat is returned when a requested subtitle delivery
// format or conversion target is unsupported.
var ErrUnsupportedSubtitleFormat = errors.New("mediaplane: unsupported subtitle format")

// SubtitleDeliveryRequest specifies a text subtitle stream to load or extract,
// convert to Format (vtt/srt/ass/ssa), optionally shift by StartOffsetMS, and
// serve over HTTP.
type SubtitleDeliveryRequest struct {
	AssetID       int64
	StreamIndex   int
	Codec         string
	BlobKey       string
	IsExternal    bool
	Format        string
	StartOffsetMS int64
	MaxBytes      int64
}

func parseSubtitleTrackIndex(track string) (int, error) {
	raw := strings.TrimSpace(track)
	if trimmed, ok := strings.CutPrefix(raw, "sub-"); ok {
		raw = trimmed
	}
	idx, err := strconv.Atoi(raw)
	if err != nil || idx < 0 {
		return -1, ErrTrackNotFound
	}
	return idx, nil
}

func isHLSTextSubtitleCodec(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "srt", "subrip", "vtt", "webvtt", "ass", "ssa":
		return true
	default:
		return false
	}
}

func canServeHLSTextSubtitle(asset AssetMeta, sub SubtitleMeta) bool {
	if !isHLSTextSubtitleCodec(sub.Codec) {
		return false
	}
	if blob.IsValidKey(sub.BlobKey) {
		return true
	}
	return !sub.IsExternal && isMKVContainer(asset.Container, asset.RelPath)
}

// PlanLiveSubtitleURL returns an on-demand signed /media/v1 subtitle extraction
// URL for an unextracted embedded Matroska text subtitle track so playback can
// render subtitles immediately without pre-demuxing full MKV files during scan.
func (s *Service) PlanLiveSubtitleURL(asset AssetMeta, sub SubtitleMeta, assetTicket string) string {
	if s == nil || asset.AssetID <= 0 || assetTicket == "" || sub.IsExternal || sub.BlobKey != "" {
		return ""
	}
	if !isMKVContainer(asset.Container, asset.RelPath) {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(sub.Codec)) {
	case "ass", "ssa":
		return fmt.Sprintf("/media/v1/assets/%d/sub/%d/sub.ass?%s=%s",
			asset.AssetID, sub.Index, ticket.QueryParam, url.QueryEscape(assetTicket))
	case "srt", "subrip", "vtt", "webvtt":
		return fmt.Sprintf("/media/v1/assets/%d/sub/%d/sub.vtt?%s=%s",
			asset.AssetID, sub.Index, ticket.QueryParam, url.QueryEscape(assetTicket))
	default:
		return ""
	}
}

func (s *Service) buildMasterSubtitleRenditions(r *http.Request, asset AssetMeta, burnSubtitleIdx int) []hls.SubtitleRendition {
	if burnSubtitleIdx >= 0 || len(asset.Subtitles) == 0 {
		return nil
	}
	out := make([]hls.SubtitleRendition, 0, len(asset.Subtitles))
	for _, sub := range asset.Subtitles {
		if !canServeHLSTextSubtitle(asset, sub) {
			continue
		}
		name := strings.TrimSpace(sub.Title)
		if name == "" {
			if lang := strings.TrimSpace(sub.Language); lang != "" {
				name = subtitle.DisplayLanguage(lang)
			}
		}
		if name == "" {
			name = fmt.Sprintf("Subtitle %d", len(out)+1)
		}
		lang := strings.ToLower(strings.TrimSpace(sub.Language))
		if lang == "" {
			lang = "und"
		}
		out = append(out, hls.SubtitleRendition{
			Name:       name,
			Language:   lang,
			Default:    sub.IsDefault,
			AutoSelect: sub.IsDefault || sub.IsForced,
			Forced:     sub.IsForced,
			URI:        s.resolveAssetSubpathURI(r, asset.AssetID, fmt.Sprintf("sub/%d/main.m3u8", sub.Index)),
		})
	}
	return out
}

// resolveAssetSubpathURI constructs a clean absolute path under
// /media/v1/assets/{assetID}/{subpath}, preserving any reverse-proxy subpath or
// trusted X-Forwarded-Prefix from r so sibling/shared renditions stay within
// the signed ticket's AllowedPrefix.
func (s *Service) resolveAssetSubpathURI(r *http.Request, assetID int64, subpath string) string {
	return resolveAssetSubpathURIWithPrefix(r, s.forwardedPrefix(r), assetID, subpath)
}

func resolveAssetSubpathURIWithPrefix(r *http.Request, fwdPrefix string, assetID int64, subpath string) string {
	subpath = strings.TrimPrefix(subpath, "/")
	assetNeedle := fmt.Sprintf("/assets/%d/", assetID)
	if r != nil && r.URL != nil && r.URL.Path != "" {
		p := path.Clean(r.URL.Path)
		if idx := strings.LastIndex(p, assetNeedle); idx >= 0 {
			base := p[:idx+len(assetNeedle)]
			if fwdPrefix != "" && base != fwdPrefix && !strings.HasPrefix(base, fwdPrefix+"/") {
				base = fwdPrefix + base
			}
			candidate := path.Clean(base + subpath)
			if hls.ValidManifestURI(candidate) {
				return candidate
			}
		}
	}
	fallback := fmt.Sprintf("/media/v1/assets/%d/%s", assetID, subpath)
	if fwdPrefix != "" {
		candidate := path.Clean(fwdPrefix + fallback)
		if hls.ValidManifestURI(candidate) {
			return candidate
		}
	}
	return fallback
}

// ServeSubtitlePlaylist serves a lightweight RFC 8216 HLS v7 WebVTT VOD media
// playlist referencing sub.vtt for native Safari/tvOS/AVPlayer HLS subtitle
// delivery across Tier 1, Tier 2, and Tier 3.
func (s *Service) ServeSubtitlePlaylist(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	assetID int64,
	track string,
	rawQuery string,
) error {
	subIdx, err := parseSubtitleTrackIndex(track)
	if err != nil {
		return err
	}
	asset, err := s.resolveAssetMeta(ctx, assetID)
	if err != nil {
		return err
	}
	var found *SubtitleMeta
	for i := range asset.Subtitles {
		if asset.Subtitles[i].Index == subIdx {
			found = &asset.Subtitles[i]
			break
		}
	}
	if found == nil || !canServeHLSTextSubtitle(asset, *found) {
		return ErrTrackNotFound
	}

	win := resolveMediaWindow(ctx, nil, asset.DurationMS)
	durMS := win.durationMS
	if durMS <= 0 {
		durMS = 60_000
	}
	targetSec := max(1, int((durMS+999)/1000))
	vttURI := appendQuery("sub.vtt", ticketQueryOnly(rawQuery))
	if !hls.ValidManifestURI(vttURI) {
		return ErrInvalidRequest
	}

	var b strings.Builder
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXTINF:%s,\n%s\n#EXT-X-ENDLIST\n",
		targetSec, hls.FormatDurationMS(durMS), vttURI)
	writeBytesResponse(w, r, contentTypeHLS, cacheControlPlaylist, []byte(b.String()))
	return nil
}

// ServeSubtitle loads or extracts a text subtitle track, converts it to
// req.Format (caching converted blob outputs in segcache.Store when configured),
// applies an optional req.StartOffsetMS timestamp shift, and writes the HTTP
// response (honoring HEAD).
func (s *Service) ServeSubtitle(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	req SubtitleDeliveryRequest,
) error {
	reqFmt := canonicalSubtitleOutputFormat(req.Format)
	switch reqFmt {
	case "vtt", "srt", "ass", "ssa":
	default:
		return fmt.Errorf("%w: %q", ErrUnsupportedSubtitleFormat, req.Format)
	}

	handle, err := s.openConvertedSubtitleHandle(ctx, req, reqFmt)
	if err != nil {
		return err
	}
	defer func() { _ = handle.Close() }()

	if req.StartOffsetMS > 0 {
		out, berr := handle.Bytes()
		if berr != nil {
			return berr
		}
		shifted := []byte(subtitle.ShiftTimestamps(string(out), reqFmt, req.StartOffsetMS))
		writeBytesResponse(w, r, subtitle.ContentType(reqFmt), cacheControlSubtitle, shifted)
		return nil
	}
	writeSegmentHandleResponse(w, r, subtitle.ContentType(reqFmt), cacheControlSubtitle, handle)
	return nil
}

func (s *Service) openConvertedSubtitleHandle(
	ctx context.Context,
	req SubtitleDeliveryRequest,
	reqFmt string,
) (*segcache.SegmentHandle, error) {
	if req.BlobKey == "" {
		if req.IsExternal {
			return nil, ErrTrackNotFound
		}
		handle, _, err := s.openEmbeddedSubtitleHandle(ctx, req.AssetID, req.StreamIndex, reqFmt)
		if err != nil {
			return nil, err
		}
		return handle, nil
	}

	maxBytes := req.MaxBytes
	if maxBytes <= 0 {
		maxBytes = maxSubtitleBytes
	}
	srcCodec := canonicalSubtitleOutputFormat(req.Codec)
	if srcCodec == "" {
		srcCodec = reqFmt
	}

	compute := func(computeCtx context.Context) ([]byte, error) {
		raw, err := s.ReadSubtitleBlob(computeCtx, req.BlobKey, req.IsExternal, maxBytes)
		if err != nil {
			return nil, err
		}
		if reqFmt == srcCodec && reqFmt != "vtt" {
			return raw, nil
		}
		converted, convErr := subtitle.Convert(srcCodec, reqFmt, raw)
		if convErr != nil {
			return nil, fmt.Errorf("%w: %v", ErrUnsupportedSubtitleFormat, convErr)
		}
		return converted, nil
	}

	if store := s.subtitleCache(); store != nil && blob.IsValidKey(req.BlobKey) {
		key := segcache.SegmentKey{
			AssetID:       req.AssetID,
			MediaRevision: 0,
			ProfileHash:   "sub-blob-" + req.BlobKey,
			Track:         fmt.Sprintf("sub-%s-%s", srcCodec, reqFmt),
			Index:         0,
		}
		handle, _, err := segcache.OpenOrCompute(ctx, store, key, compute)
		return handle, err
	}
	raw, err := compute(ctx)
	if err != nil {
		return nil, err
	}
	return segcache.NewBytesHandle(raw), nil
}

// ServeSubtitleVTT serves a text subtitle track as UTF-8 WebVTT, backed by
// BlobStore (with pure-Go conversion from SRT/ASS/SSA cached in segcache) or
// live pure-Go MKV cluster extraction via ExtractEmbeddedSubtitle, honoring
// any ticket [SegmentStartMS, SegmentEndMS) window offset.
func (s *Service) ServeSubtitleVTT(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	assetID int64,
	track string,
) error {
	return s.serveTextSubtitleTrack(ctx, w, r, assetID, track, "vtt")
}

// ServeSubtitleASS serves an ASS/SSA subtitle track from BlobStore or live
// on-demand MKV cluster extraction, honoring ticket window offsets.
func (s *Service) ServeSubtitleASS(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	assetID int64,
	track string,
) error {
	return s.serveTextSubtitleTrack(ctx, w, r, assetID, track, "ass")
}

func (s *Service) serveTextSubtitleTrack(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	assetID int64,
	track string,
	outFormat string,
) error {
	subIdx, err := parseSubtitleTrackIndex(track)
	if err != nil {
		return err
	}
	asset, err := s.resolveAssetMeta(ctx, assetID)
	if err != nil {
		return err
	}
	var found *SubtitleMeta
	for i := range asset.Subtitles {
		if asset.Subtitles[i].Index == subIdx {
			found = &asset.Subtitles[i]
			break
		}
	}
	if found == nil || !isHLSTextSubtitleCodec(found.Codec) {
		return ErrTrackNotFound
	}
	if outFormat == "ass" {
		switch strings.ToLower(strings.TrimSpace(found.Codec)) {
		case "ass", "ssa":
		default:
			return ErrTrackNotFound
		}
	}

	blobKey := ""
	if blob.IsValidKey(found.BlobKey) && s.hasSubtitleBlobStore(found.IsExternal) {
		blobKey = found.BlobKey
	} else if found.IsExternal {
		return ErrTrackNotFound
	}

	win := resolveMediaWindow(ctx, nil, asset.DurationMS)
	if err := s.ServeSubtitle(ctx, w, r, SubtitleDeliveryRequest{
		AssetID:       assetID,
		StreamIndex:   subIdx,
		Codec:         found.Codec,
		BlobKey:       blobKey,
		IsExternal:    found.IsExternal,
		Format:        outFormat,
		StartOffsetMS: win.startMS,
		MaxBytes:      maxHLSSubtitleBytes,
	}); err != nil {
		if errors.Is(err, ErrUnsupportedSubtitleFormat) {
			return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
		}
		return err
	}
	return nil
}
