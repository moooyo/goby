package mediaplane

import (
	"net/http"
	"strconv"
	"strings"
)

// applyDirectRangeHint attaches an HTTP Range I/O hint to a BlockCachedReaderAt
// while leaving http.ServeContent authoritative for conditional requests,
// If-Range validation, multipart ranges, HEAD responses, and 416 handling.
//
// Full GETs and open-ended ranges (bytes=N-) stream sequentially in full
// aligned extents. Single bounded and suffix ranges size origin reads smoothly
// to the exact aligned pages covering [start, end) without a fixed probe-size
// cliff, and automatically ramp up when consecutive requests advance
// sequentially across the file.
func applyDirectRangeHint(reader *BlockCachedReaderAt, r *http.Request, download bool) {
	if reader == nil || reader.size <= 0 {
		return
	}
	if download {
		reader.setNoPromote(true)
	}
	if r == nil || r.Method != http.MethodGet {
		return
	}
	rawRange := strings.TrimSpace(r.Header.Get("Range"))
	if rawRange == "" || r.Header.Get("If-Range") != "" {
		reader.setRangeHint(0, reader.size, true)
		return
	}
	value, ok := strings.CutPrefix(rawRange, "bytes=")
	if !ok {
		return
	}
	if strings.Contains(value, ",") {
		// Multipart ranges: keep per-subrange demand tight without forcing full blocks.
		return
	}
	first, last, ok := strings.Cut(strings.TrimSpace(value), "-")
	if !ok {
		return
	}
	first = strings.TrimSpace(first)
	last = strings.TrimSpace(last)
	if first == "" {
		tail, err := strconv.ParseInt(last, 10, 64)
		if err != nil || tail <= 0 {
			return
		}
		start := max(int64(0), reader.size-tail)
		reader.setRangeHint(start, reader.size, false)
		return
	}
	start, err := strconv.ParseInt(first, 10, 64)
	if err != nil || start < 0 || start >= reader.size {
		return
	}
	if last == "" {
		reader.setRangeHint(start, reader.size, true)
		return
	}
	tail, err := strconv.ParseInt(last, 10, 64)
	if err != nil || tail < start {
		return
	}
	end := min(tail, reader.size-1) + 1
	reader.setRangeHint(start, end, false)
}
