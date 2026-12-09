// Package streamhttp provides pure-stdlib HTTP media streaming primitives:
// byte-range parsing/formatting, multipart range sizing, conditional-GET/ETag
// matching, safe Content-Disposition formatting, media/subtitle/image MIME
// resolution, and cache-control / CORS expose header helpers.
package streamhttp

import (
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
)

// ByteRange represents a resolved inclusive byte range starting at Start with
// Length bytes.
type ByteRange struct {
	Start  int64
	Length int64
}

// HasConditionalRequestHeaders reports whether h carries any HTTP conditional
// request validator header.
func HasConditionalRequestHeaders(h http.Header) bool {
	return h.Get("If-Match") != "" ||
		h.Get("If-None-Match") != "" ||
		h.Get("If-Modified-Since") != "" ||
		h.Get("If-Unmodified-Since") != "" ||
		h.Get("If-Range") != ""
}

// ParseFastSingleRange parses an empty Range header or a single byte-range
// header for a representation of size bytes. Malformed, multi-range,
// empty-file, or unsatisfiable ranges return ok=false so callers can fall back
// to full http.ServeContent semantics.
func ParseFastSingleRange(rangeHeader string, size int64) (status int, start, length int64, ok bool) {
	if size <= 0 {
		return 0, 0, 0, false
	}
	if rangeHeader == "" {
		return http.StatusOK, 0, size, true
	}
	if !strings.HasPrefix(rangeHeader, "bytes=") {
		return 0, 0, 0, false
	}
	spec := textproto.TrimString(rangeHeader[len("bytes="):])
	if spec == "" {
		return 0, 0, 0, false
	}
	first, last, found := strings.Cut(spec, "-")
	if !found {
		return 0, 0, 0, false
	}
	first, last = textproto.TrimString(first), textproto.TrimString(last)
	if first == "" {
		if last == "" || strings.HasPrefix(last, "-") {
			return 0, 0, 0, false
		}
		suffix, err := strconv.ParseInt(last, 10, 64)
		if err != nil || suffix <= 0 {
			return 0, 0, 0, false
		}
		if suffix > size {
			suffix = size
		}
		return http.StatusPartialContent, size - suffix, suffix, true
	}
	s, err := strconv.ParseInt(first, 10, 64)
	if err != nil || s < 0 || s >= size {
		return 0, 0, 0, false
	}
	end := size - 1
	if last != "" {
		e, err := strconv.ParseInt(last, 10, 64)
		if err != nil || e < s {
			return 0, 0, 0, false
		}
		if e < end {
			end = e
		}
	}
	return http.StatusPartialContent, s, end - s + 1, true
}

// ParseStrictSingleRange parses a strict single byte-range value ("bytes=a-b",
// "bytes=a-", or "bytes=-n") with no whitespace, signs, commas, or integer
// overflow.
func ParseStrictSingleRange(value string, size int64) (start, length int64, ok bool) {
	rest, found := strings.CutPrefix(value, "bytes=")
	if !found || size <= 0 || strings.ContainsAny(rest, ", \t\r\n") {
		return 0, 0, false
	}
	first, last, found := strings.Cut(rest, "-")
	if !found {
		return 0, 0, false
	}
	parseNonNeg := func(raw string) (int64, bool) {
		if raw == "" {
			return 0, false
		}
		for _, ch := range raw {
			if ch < '0' || ch > '9' {
				return 0, false
			}
		}
		v, err := strconv.ParseInt(raw, 10, 64)
		return v, err == nil
	}
	if first == "" {
		n, valid := parseNonNeg(last)
		if !valid || n == 0 {
			return 0, 0, false
		}
		n = min(n, size)
		return size - n, n, true
	}
	s, valid := parseNonNeg(first)
	if !valid || s >= size {
		return 0, 0, false
	}
	end := size - 1
	if last != "" {
		end, valid = parseNonNeg(last)
		if !valid || end < s {
			return 0, 0, false
		}
		end = min(end, size-1)
	}
	return s, end - s + 1, true
}

// FormatContentRange formats an HTTP Content-Range header value
// ("bytes <start>-<end>/<size>") without printf overhead.
func FormatContentRange(start, length, size int64) string {
	var buf [64]byte
	b := append(buf[:0], "bytes "...)
	b = strconv.AppendInt(b, start, 10)
	b = append(b, '-')
	b = strconv.AppendInt(b, start+length-1, 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, size, 10)
	return string(b)
}

// FormatUnsatisfiableContentRange formats an HTTP 416 Content-Range header
// ("bytes */<size>").
func FormatUnsatisfiableContentRange(size int64) string {
	return "bytes */" + strconv.FormatInt(size, 10)
}

// ParseContentRange parses a single satisfied Content-Range header of the form
// "bytes <first>-<last>/<total>" and verifies that total matches size.
func ParseContentRange(header string, size int64) (start, length int64, ok bool) {
	rest, found := strings.CutPrefix(header, "bytes ")
	if !found {
		return 0, 0, false
	}
	span, totalStr, found := strings.Cut(rest, "/")
	if !found {
		return 0, 0, false
	}
	total, err := strconv.ParseInt(totalStr, 10, 64)
	if err != nil || total != size {
		return 0, 0, false
	}
	firstStr, lastStr, found := strings.Cut(span, "-")
	if !found {
		return 0, 0, false
	}
	first, err1 := strconv.ParseInt(firstStr, 10, 64)
	last, err2 := strconv.ParseInt(lastStr, 10, 64)
	if err1 != nil || err2 != nil || first < 0 || last < first || last >= size {
		return 0, 0, false
	}
	return first, last - first + 1, true
}

// ParseRanges parses a single- or multi-range "bytes=..." header matching Go
// net/http's suffix, trimming, and skipped-out-of-bounds behavior.
func ParseRanges(header string, size int64) ([]ByteRange, error) {
	if !strings.HasPrefix(header, "bytes=") || size <= 0 {
		return nil, io.ErrUnexpectedEOF
	}
	var ranges []ByteRange
	for _, part := range strings.Split(strings.TrimPrefix(header, "bytes="), ",") {
		part = textproto.TrimString(part)
		if part == "" {
			continue
		}
		first, last, found := strings.Cut(part, "-")
		if !found {
			return nil, io.ErrUnexpectedEOF
		}
		first, last = textproto.TrimString(first), textproto.TrimString(last)
		if first == "" {
			length, err := strconv.ParseInt(last, 10, 64)
			if err != nil || length < 0 || last == "" || strings.HasPrefix(last, "-") {
				return nil, io.ErrUnexpectedEOF
			}
			length = min(length, size)
			ranges = append(ranges, ByteRange{Start: size - length, Length: length})
			continue
		}
		start, err := strconv.ParseInt(first, 10, 64)
		if err != nil || start < 0 {
			return nil, io.ErrUnexpectedEOF
		}
		if start >= size {
			continue
		}
		end := size - 1
		if last != "" {
			end, err = strconv.ParseInt(last, 10, 64)
			if err != nil || end < start {
				return nil, io.ErrUnexpectedEOF
			}
			end = min(end, size-1)
		}
		ranges = append(ranges, ByteRange{Start: start, Length: end - start + 1})
	}
	return ranges, nil
}

// RangePartHeaders returns the MIME headers for a single part of a
// multipart/byteranges response.
func RangePartHeaders(region ByteRange, contentType string, size int64) textproto.MIMEHeader {
	return textproto.MIMEHeader{
		"Content-Range": {fmt.Sprintf("bytes %d-%d/%d", region.Start, region.Start+region.Length-1, size)},
		"Content-Type":  {contentType},
	}
}

type byteCounter struct{ n int64 }

func (c *byteCounter) Write(data []byte) (int, error) {
	if int64(len(data)) > math.MaxInt64-c.n {
		return 0, io.ErrUnexpectedEOF
	}
	c.n += int64(len(data))
	return len(data), nil
}

// MultipartRangesSize computes the exact Content-Length of a
// multipart/byteranges body for boundary, contentType, size, and ranges.
func MultipartRangesSize(boundary, contentType string, size int64, ranges []ByteRange) (int64, error) {
	counter := &byteCounter{}
	writer := multipart.NewWriter(counter)
	if err := writer.SetBoundary(boundary); err != nil {
		return 0, err
	}
	var dataBytes int64
	for _, region := range ranges {
		if _, err := writer.CreatePart(RangePartHeaders(region, contentType, size)); err != nil {
			return 0, err
		}
		if region.Length > math.MaxInt64-dataBytes {
			return 0, io.ErrUnexpectedEOF
		}
		dataBytes += region.Length
	}
	if err := writer.Close(); err != nil {
		return 0, err
	}
	if counter.n > math.MaxInt64-dataBytes {
		return 0, io.ErrUnexpectedEOF
	}
	return counter.n + dataBytes, nil
}

// IfRangeMatchesETag reports whether an HTTP If-Range header list allows
// partial range delivery against a strong quoted ETag. An absent If-Range
// allows range delivery; otherwise a single exact strong ETag match is required.
func IfRangeMatchesETag(values []string, etag string) bool {
	return len(values) == 0 || (len(values) == 1 && values[0] == etag)
}

// ApplyHeaders replaces all entries in dst with deep-copied slices from src.
func ApplyHeaders(dst, src http.Header) {
	for key := range dst {
		delete(dst, key)
	}
	for key, values := range src {
		dst[key] = append([]string(nil), values...)
	}
}
