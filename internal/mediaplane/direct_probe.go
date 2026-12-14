package mediaplane

import (
	"net/http"
	"strconv"
	"strings"
)

// Keep ServeContent authoritative for conditional requests and range parsing.
// A single bounded or suffix probe is only an I/O hint. Round to 64 KiB so
// tiny probes cannot fill the cache with millions of entries. A tail probe
// uses a full quantum ending at EOF. Sequential requests retain large blocks.
const probeQuantum int64 = 64 << 10

type probeReader struct {
	*BlockCachedReaderAt
	start, end int64
}

func directProbe(reader *BlockCachedReaderAt, r *http.Request) *probeReader {
	if r == nil || r.Method != http.MethodGet || r.Header.Get("If-Range") != "" || reader.size <= reader.cache.blockSize || reader.cache.blockSize <= 4*probeQuantum {
		return nil
	}
	value, ok := strings.CutPrefix(r.Header.Get("Range"), "bytes=")
	if !ok {
		return nil
	}
	first, last, ok := strings.Cut(value, "-")
	if !ok {
		return nil
	}
	tail, err := strconv.ParseInt(last, 10, 64)
	if err != nil || tail < 0 {
		return nil
	}
	var start, end int64
	if first == "" {
		if tail == 0 || tail > reader.size {
			return nil
		}
		start, end = reader.size-tail, reader.size
	} else {
		start, err = strconv.ParseInt(first, 10, 64)
		if err != nil || start < 0 || start >= reader.size || tail < start {
			return nil
		}
		end = min(tail, reader.size-1) + 1
	}
	if end-start > 2*probeQuantum {
		return nil
	}
	return &probeReader{reader, start, end}
}

func (r *probeReader) ReadAt(p []byte, off int64) (int, error) {
	if off < r.start || off >= r.end || int64(len(p)) > r.end-off || len(p) == 0 {
		return r.BlockCachedReaderAt.ReadAt(p, off)
	}
	// Never replace a resident full block with a redundant origin request.
	bs := r.cache.blockSize
	if data, ok := r.cache.get(makeBlockKey(r.assetID, r.mediaRevision, r.relPath, off/bs)); ok && off%bs < int64(len(data)) {
		n := copy(p, data[off%bs:])
		if n == len(p) {
			return n, nil
		}
		if off%bs+int64(n) == bs {
			if next, ok := r.cache.get(makeBlockKey(r.assetID, r.mediaRevision, r.relPath, off/bs+1)); ok && len(next) >= len(p)-n {
				return n + copy(p[n:], next), nil
			}
		}
	}
	start := r.start - r.start%probeQuantum
	length := ((r.end - start + probeQuantum - 1) / probeQuantum) * probeQuantum
	start = min(start, r.size-length)
	key := makeBlockKey(r.assetID, r.mediaRevision, r.relPath, start)
	key.probeBytes = int32(length)
	data, err := r.loadBlock(key)
	if err != nil {
		return 0, err
	}
	return copy(p, data[off-start:]), nil
}
