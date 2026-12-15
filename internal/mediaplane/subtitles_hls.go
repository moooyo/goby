package mediaplane

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/kernel/cmaf/hls"
	"github.com/moooyo/goby/internal/kernel/subtitle"
	"github.com/moooyo/goby/internal/platform/blob"
)

const maxHLSSubtitleBytes = 16 << 20 // 16 MiB cap for WebVTT HLS delivery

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

func buildMasterSubtitleRenditions(r *http.Request, asset AssetMeta, burnSubtitleIdx int) []hls.SubtitleRendition {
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
			URI:        resolveAssetSubpathURI(r, asset.AssetID, fmt.Sprintf("sub/%d/main.m3u8", sub.Index)),
		})
	}
	return out
}

// resolveAssetSubpathURI constructs a clean absolute path under
// /media/v1/assets/{assetID}/{subpath}, preserving any reverse-proxy subpath or
// X-Forwarded-Prefix from r so sibling/shared renditions stay within the
// signed ticket's AllowedPrefix.
func resolveAssetSubpathURI(r *http.Request, assetID int64, subpath string) string {
	subpath = strings.TrimPrefix(subpath, "/")
	assetNeedle := fmt.Sprintf("/assets/%d/", assetID)
	if r != nil && r.URL != nil && r.URL.Path != "" {
		p := path.Clean(r.URL.Path)
		if idx := strings.LastIndex(p, assetNeedle); idx >= 0 {
			base := p[:idx+len(assetNeedle)]
			if fwd := sanitizeForwardedPrefix(r.Header.Get("X-Forwarded-Prefix")); fwd != "" &&
				base != fwd && !strings.HasPrefix(base, fwd+"/") {
				base = fwd + base
			}
			candidate := path.Clean(base + subpath)
			if hls.ValidManifestURI(candidate) {
				return candidate
			}
		}
	}
	fallback := fmt.Sprintf("/media/v1/assets/%d/%s", assetID, subpath)
	if r != nil {
		if fwd := sanitizeForwardedPrefix(r.Header.Get("X-Forwarded-Prefix")); fwd != "" {
			candidate := path.Clean(fwd + fallback)
			if hls.ValidManifestURI(candidate) {
				return candidate
			}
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

// ServeSubtitleVTT serves a text subtitle track as UTF-8 WebVTT, backed by
// BlobStore (with pure-Go conversion from SRT/ASS/SSA) or live pure-Go MKV
// cluster extraction via ExtractEmbeddedSubtitle, honoring any ticket
// [SegmentStartMS, SegmentEndMS) window offset.
func (s *Service) ServeSubtitleVTT(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	assetID int64,
	track string,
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

	var vttBytes []byte
	if blob.IsValidKey(found.BlobKey) && s.hasSubtitleBlobStore(found.IsExternal) {
		rc, _, bErr := s.openSubtitleBlob(ctx, found.BlobKey, found.IsExternal)
		if bErr != nil {
			return bErr
		}
		raw, readErr := io.ReadAll(io.LimitReader(rc, maxHLSSubtitleBytes+1))
		_ = rc.Close()
		if readErr != nil {
			return readErr
		}
		if len(raw) > maxHLSSubtitleBytes {
			return ErrInvalidRequest
		}
		converted, convErr := subtitle.ToWebVTT(found.Codec, raw)
		if convErr != nil {
			return fmt.Errorf("%w: %v", ErrInvalidRequest, convErr)
		}
		vttBytes = converted
	} else if !found.IsExternal {
		extracted, _, extErr := s.ExtractEmbeddedSubtitle(ctx, assetID, subIdx, "vtt")
		if extErr != nil {
			return extErr
		}
		vttBytes = extracted
	} else {
		return ErrTrackNotFound
	}

	win := resolveMediaWindow(ctx, nil, asset.DurationMS)
	if win.startMS > 0 {
		vttBytes = []byte(subtitle.ShiftTimestamps(string(vttBytes), "vtt", win.startMS))
	}
	writeBytesResponse(w, r, subtitleFormatContentType("vtt"), cacheControlSubtitle, vttBytes)
	return nil
}
