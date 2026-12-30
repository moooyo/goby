package mediaplane

import (
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const smallDirectRangeProbeMaxBytes int64 = 256 << 10

type fileAccessAdvice uint8

const (
	fileAdviceNone fileAccessAdvice = iota
	fileAdviceRandom
	fileAdviceSequential
)

type directRangeHint struct {
	valid      bool
	start      int64
	end        int64
	sequential bool
}

// ifRangeMatches mirrors net/http.ServeContent's RFC 9110 Section 13.1.5
// If-Range evaluation (strong ETag comparison or HTTP-date match) so a matching
// If-Range preserves bounded Range hints instead of amplifying probes to full
// sequential extents.
func ifRangeMatches(rawIfRange, etag string, modTime time.Time) bool {
	ir := strings.TrimSpace(rawIfRange)
	if ir == "" {
		return true
	}
	if strings.HasPrefix(ir, `"`) {
		return !strings.HasPrefix(etag, "W/") && ir == etag
	}
	if strings.HasPrefix(ir, "W/") {
		return false
	}
	if modTime.IsZero() {
		return false
	}
	t, err := http.ParseTime(ir)
	if err != nil {
		return false
	}
	return modTime.Truncate(time.Second).Equal(t)
}

func parseDirectRangeHint(r *http.Request, size int64, etag string, modTime time.Time) directRangeHint {
	if size <= 0 || r == nil || r.Method != http.MethodGet {
		return directRangeHint{}
	}
	rawRange := strings.TrimSpace(r.Header.Get("Range"))
	if rawRange == "" || !ifRangeMatches(r.Header.Get("If-Range"), etag, modTime) {
		return directRangeHint{valid: true, start: 0, end: size, sequential: true}
	}
	value, ok := strings.CutPrefix(rawRange, "bytes=")
	if !ok || strings.Contains(value, ",") {
		// Multipart ranges: keep per-subrange demand tight without forcing full blocks.
		return directRangeHint{}
	}
	first, last, ok := strings.Cut(strings.TrimSpace(value), "-")
	if !ok {
		return directRangeHint{}
	}
	first = strings.TrimSpace(first)
	last = strings.TrimSpace(last)
	if first == "" {
		tail, err := strconv.ParseInt(last, 10, 64)
		if err != nil || tail <= 0 {
			return directRangeHint{}
		}
		start := max(int64(0), size-tail)
		return directRangeHint{valid: true, start: start, end: size, sequential: false}
	}
	start, err := strconv.ParseInt(first, 10, 64)
	if err != nil || start < 0 || start >= size {
		return directRangeHint{}
	}
	if last == "" {
		return directRangeHint{valid: true, start: start, end: size, sequential: true}
	}
	tail, err := strconv.ParseInt(last, 10, 64)
	if err != nil || tail < start {
		return directRangeHint{}
	}
	end := min(tail, size-1) + 1
	return directRangeHint{valid: true, start: start, end: end, sequential: false}
}

func classifyDirectFileAdvice(r *http.Request, size int64, etag string, modTime time.Time, download bool) fileAccessAdvice {
	hint := parseDirectRangeHint(r, size, etag, modTime)
	if !hint.valid {
		return fileAdviceNone
	}
	if !hint.sequential && (hint.end-hint.start) <= smallDirectRangeProbeMaxBytes {
		return fileAdviceRandom
	}
	if hint.sequential || download || (hint.end-hint.start) > smallDirectRangeProbeMaxBytes {
		return fileAdviceSequential
	}
	return fileAdviceNone
}

func adviseDirectPOSIXFile(f *os.File, size int64, r *http.Request, etag string, modTime time.Time, download bool) {
	if f == nil {
		return
	}
	switch classifyDirectFileAdvice(r, size, etag, modTime, download) {
	case fileAdviceRandom:
		hintFileAccess(f, fileAdviceRandom)
	case fileAdviceSequential:
		hintFileAccess(f, fileAdviceSequential)
	}
}

// applyDirectRangeHint attaches an HTTP Range I/O hint to a BlockCachedReaderAt
// while leaving http.ServeContent authoritative for conditional requests,
// If-Range validation, multipart ranges, HEAD responses, and 416 handling.
//
// Full GETs, mismatched If-Range requests, and open-ended ranges (bytes=N-)
// stream sequentially in full aligned extents. Single bounded and suffix ranges
// (including requests carrying a matching If-Range) size origin reads smoothly
// to the exact aligned pages covering [start, end) without a fixed probe-size
// cliff, and automatically ramp up when consecutive requests advance
// sequentially across the file.
func applyDirectRangeHint(reader *BlockCachedReaderAt, r *http.Request, etag string, modTime time.Time, download bool) {
	if reader == nil || reader.size <= 0 {
		return
	}
	if download {
		reader.setNoPromote(true)
	}
	if hint := parseDirectRangeHint(r, reader.size, etag, modTime); hint.valid {
		reader.setRangeHint(hint.start, hint.end, hint.sequential)
	}
}
