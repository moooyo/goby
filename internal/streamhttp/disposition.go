package streamhttp

import (
	"mime"
	"strconv"
	"strings"
)

// PathBasename returns the final non-empty path component of p, handling both
// forward slashes and backslashes without OS filesystem dependencies.
func PathBasename(p string) string {
	if p == "" {
		return "."
	}
	for len(p) > 0 && (p[len(p)-1] == '/' || p[len(p)-1] == '\\') {
		p = p[:len(p)-1]
	}
	if p == "" {
		return "/"
	}
	if idx := strings.LastIndexAny(p, `/\`); idx >= 0 {
		p = p[idx+1:]
	}
	if p == "" {
		return "/"
	}
	return p
}

// SanitizeFilename reduces raw to a safe Content-Disposition filename by
// stripping directory components, ASCII control characters (including CR/LF
// and NUL), and surrounding whitespace. Unsafe or empty names fall back to
// "download".
func SanitizeFilename(raw string) string {
	base := PathBasename(raw)
	if base == "" || base == "." || base == ".." || base == "/" {
		return "download"
	}
	var b strings.Builder
	b.Grow(len(base))
	for _, r := range base {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' {
			continue
		}
		b.WriteRune(r)
	}
	cleaned := strings.TrimSpace(b.String())
	if cleaned == "" || cleaned == "." || cleaned == ".." {
		return "download"
	}
	return cleaned
}

// DownloadDispositionType returns "attachment" when requestPath ends with a
// "Download" segment (case-insensitive) and "inline" otherwise.
func DownloadDispositionType(requestPath string) string {
	if strings.EqualFold(PathBasename(requestPath), "Download") {
		return "attachment"
	}
	return "inline"
}

// FormatDisposition formats a Content-Disposition header value with the given
// disposition type ("attachment" or "inline") and sanitized filename.
func FormatDisposition(disposition, filename string) string {
	safe := SanitizeFilename(filename)
	return mime.FormatMediaType(disposition, map[string]string{"filename": safe})
}

// FormatAttachmentDisposition formats an "attachment" Content-Disposition
// header value with a sanitized filename.
func FormatAttachmentDisposition(filename string) string {
	return FormatDisposition("attachment", filename)
}

// DownloadDisposition formats the Content-Disposition header for a media
// download or inline file endpoint given the HTTP request path and source path.
func DownloadDisposition(requestPath, sourcePath string) string {
	return FormatDisposition(DownloadDispositionType(requestPath), sourcePath)
}

// FontAttachmentDisposition formats the attachment Content-Disposition header
// for an extracted subtitle font stream at index.
func FontAttachmentDisposition(index int) string {
	return `attachment; filename="font-` + strconv.Itoa(index) + `.ttf"`
}
