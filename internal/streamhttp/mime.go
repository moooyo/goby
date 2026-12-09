package streamhttp

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Standard Cache-Control directives for private media, image, subtitle, and
// download responses.
const (
	CacheControlPrivateNoTransform        = "private, no-transform"
	CacheControlPrivateNoCache            = "private, no-cache"
	CacheControlPrivateNoCacheNoTransform = "private, no-cache, no-transform"
	CacheControlPrivateImmutable          = "private, max-age=31536000, immutable"
	CacheControlNoStore                   = "no-store"
	CacheControlNoCacheNoStoreNoTransform = "no-cache, no-store, no-transform, must-revalidate"
)

// Standard Access-Control-Expose-Headers values for media streaming responses.
const (
	ExposeMediaHeaders    = "Accept-Ranges, Content-Length, Content-Range, ETag, Last-Modified"
	ExposeDownloadHeaders = "Accept-Ranges, Content-Disposition, Content-Length, Content-Range, ETag, Last-Modified"
	ExposePreviewHeaders  = "Accept-Ranges, Content-Length, Content-Range, ETag"
)

// AppendExposedHeaders ensures every header name in names appears in
// Access-Control-Expose-Headers without duplicating existing entries
// (case-insensitive).
func AppendExposedHeaders(header http.Header, names ...string) {
	exposed := strings.Join(header.Values("Access-Control-Expose-Headers"), ", ")
	for _, name := range names {
		found := false
		for _, existing := range strings.Split(exposed, ",") {
			if strings.EqualFold(strings.TrimSpace(existing), name) {
				found = true
				break
			}
		}
		if !found {
			if exposed != "" {
				exposed += ", "
			}
			exposed += name
		}
	}
	header.Set("Access-Control-Expose-Headers", exposed)
}

// ImageCacheControl returns an immutable private cache directive when the
// client requested the current content tag, or private revalidation otherwise.
func ImageCacheControl(requestTag, sourceTag string) string {
	if requestTag != "" && requestTag == sourceTag {
		return CacheControlPrivateImmutable
	}
	return CacheControlPrivateNoCache
}

// ImageResponseMIMEType resolves the response MIME type for a requested
// canonical image output format ("jpeg", "png", "gif") or falls back to
// sourceMIME.
func ImageResponseMIMEType(sourceMIME, requestedFormat string) string {
	switch strings.ToLower(strings.TrimSpace(requestedFormat)) {
	case "jpg", "jpeg":
		return "image/jpeg"
	case "png":
		return "image/png"
	case "gif":
		return "image/gif"
	case "webp":
		return "image/webp"
	default:
		return sourceMIME
	}
}

var canonicalImageTypes = []string{
	"Primary", "Backdrop", "Thumb", "Banner", "Logo",
	"Art", "Disc", "Box", "BoxRear", "Menu", "Screenshot",
}

// ImageTypeFromParam canonicalizes an Emby image type route parameter
// (including mapping "ClearArt" to "Art").
func ImageTypeFromParam(raw string) (string, bool) {
	if strings.EqualFold(raw, "ClearArt") {
		return "Art", true
	}
	for _, name := range canonicalImageTypes {
		if strings.EqualFold(name, raw) {
			return name, true
		}
	}
	return "", false
}

// FontAttachmentMIMEType returns "font/otf" for OpenType CFF payloads
// beginning with the "OTTO" magic tag and "font/ttf" otherwise.
func FontAttachmentMIMEType(data []byte) string {
	if len(data) >= 4 && string(data[:4]) == "OTTO" {
		return "font/otf"
	}
	return "font/ttf"
}

// SubtitleMIMEType returns the HTTP Content-Type for a normalized subtitle
// format ("vtt"/"webvtt", "sup", "srt", "ass", "ssa", etc.).
func SubtitleMIMEType(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "vtt", "webvtt":
		return "text/vtt"
	case "sup", "pgs":
		return "application/x-pgs"
	default:
		return "text/plain"
	}
}

// ContainerMIMEType resolves the canonical HTTP Content-Type for a media
// container extension and audio-only flag.
func ContainerMIMEType(container string, audioOnly bool) string {
	c := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(container)), ".")
	switch c {
	case "mp4", "m4v", "m4a", "mov", "mj2":
		if audioOnly {
			return "audio/mp4"
		}
		if c == "mov" {
			return "video/quicktime"
		}
		return "video/mp4"
	case "mkv", "mka":
		if audioOnly {
			return "audio/x-matroska"
		}
		return "video/x-matroska"
	case "webm":
		if audioOnly {
			return "audio/webm"
		}
		return "video/webm"
	case "mp3":
		return "audio/mpeg"
	case "flac":
		return "audio/flac"
	case "wav":
		return "audio/wav"
	case "ogg", "oga", "opus":
		if audioOnly {
			return "audio/ogg"
		}
		return "video/ogg"
	case "aac":
		return "audio/aac"
	case "ts", "m2ts", "mts", "mpegts":
		return "video/mp2t"
	case "mpeg", "mpg":
		return "video/mpeg"
	case "avi":
		return "video/x-msvideo"
	case "3gp":
		if audioOnly {
			return "audio/3gpp"
		}
		return "video/3gpp"
	case "3g2":
		if audioOnly {
			return "audio/3gpp2"
		}
		return "video/3gpp2"
	default:
		return "application/octet-stream"
	}
}

// ParseStreamAlias parses an Emby stream delivery alias ("stream",
// "stream.<ext>", or "original.<ext>") and validates that the container
// extension is a short lowercase alphanumeric token.
func ParseStreamAlias(name string) (container string, original bool, valid bool) {
	if name == "" || strings.EqualFold(name, "stream") {
		return "", false, true
	}
	prefix, extension, found := strings.Cut(strings.ToLower(name), ".")
	if !found || (prefix != "stream" && prefix != "original") || extension == "" || len(extension) > 16 {
		return "", false, false
	}
	for _, ch := range extension {
		if !(ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9') {
			return "", false, false
		}
	}
	return extension, prefix == "original", true
}

// ParseUniqueLowerQuery normalizes url.Values keys to lowercase and rejects
// duplicate keys carrying conflicting values.
func ParseUniqueLowerQuery(values url.Values) (map[string]string, error) {
	result := make(map[string]string, len(values))
	for name, entries := range values {
		name = strings.ToLower(name)
		for _, value := range entries {
			if previous, ok := result[name]; ok && previous != value {
				return nil, fmt.Errorf("conflicting query values for %q", name)
			}
			result[name] = value
		}
	}
	return result, nil
}

// ParseRequestQuery parses r.URL.RawQuery via url.ParseQuery and normalizes
// keys to lowercase while rejecting conflicting duplicate values.
func ParseRequestQuery(r *http.Request) (map[string]string, error) {
	if r == nil || r.URL == nil {
		return map[string]string{}, nil
	}
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, err
	}
	return ParseUniqueLowerQuery(values)
}

// ValidateDownloadRequest validates that a media download request carries a
// safe item ID, no request body or transfer encoding, and only allowed Emby
// credential/client query parameters.
func ValidateDownloadRequest(r *http.Request, itemID string) bool {
	if r == nil || r.URL == nil {
		return false
	}
	if itemID == "" || len(itemID) > 256 || strings.TrimSpace(itemID) != itemID || !utf8.ValidString(itemID) ||
		strings.IndexFunc(itemID, unicode.IsControl) >= 0 || strings.ContainsAny(itemID, `/\`) ||
		r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
		return false
	}
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return false
	}
	for name := range values {
		switch strings.ToLower(name) {
		case "api_key", "x-emby-token", "x-emby-client", "x-emby-client-version", "x-emby-device-id", "x-emby-device-name":
		default:
			return false
		}
	}
	return true
}

// EffectiveModifiedTime returns the later of modified and fileChangeTimeNs
// (when positive) so Linux ctime updates invalidate HTTP Last-Modified
// validators even if mtime was restored.
func EffectiveModifiedTime(modified time.Time, fileChangeTimeNs int64) time.Time {
	if fileChangeTimeNs > 0 {
		changed := time.Unix(0, fileChangeTimeNs).UTC()
		if changed.After(modified) {
			return changed
		}
	}
	return modified
}
