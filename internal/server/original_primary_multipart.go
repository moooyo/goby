package server

import (
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/primaryio"
)

const originalPrimarySendFileChunk = 2 * 1024 * 1024

var originalPrimaryUnixEpoch = time.Unix(0, 0)

func hasConditionalRequestHeaders(h http.Header) bool {
	return h.Get("If-Match") != "" ||
		h.Get("If-None-Match") != "" ||
		h.Get("If-Modified-Since") != "" ||
		h.Get("If-Unmodified-Since") != "" ||
		h.Get("If-Range") != ""
}

// parseFastSingleRange parses the common single byte-range (or empty Range)
// header without cloning http.Request or running a synthetic HEAD ServeContent.
// Any malformed, multi-range, empty-file, or unsatisfiable range returns ok=false
// so the caller falls back cleanly to standard http.ServeContent semantics.
func parseFastSingleRange(rangeHeader string, size int64) (status int, start, length int64, ok bool) {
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

func formatContentRange(start, length, size int64) string {
	var buf [64]byte
	b := append(buf[:0], "bytes "...)
	b = strconv.AppendInt(b, start, 10)
	b = append(b, '-')
	b = strconv.AppendInt(b, start+length-1, 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, size, 10)
	return string(b)
}

type originalPrimarySendFile struct {
	file      *os.File
	rf        io.ReaderFrom
	idle      *idleResponseWriter
	counted   *originalPrimaryResponseWriter
	logWriter *requestLogWriter
	status    int
}

func copyOriginalPrimarySendFile(sf *originalPrimarySendFile, content *primaryio.ReadSeeker, start, remaining int64) error {
	seeked := false
	for remaining > 0 {
		if err := sf.idle.arm(); err != nil {
			sf.idle.err = err
			return err
		}
		chunk := min(remaining, int64(originalPrimarySendFileChunk))
		n, err := content.SendChunk(func() (int64, error) {
			if !seeked {
				if _, seekErr := sf.file.Seek(start, io.SeekStart); seekErr != nil {
					return 0, seekErr
				}
				seeked = true
			}
			lr := io.LimitedReader{R: sf.file, N: chunk}
			return sf.rf.ReadFrom(&lr)
		})
		if n > 0 {
			sf.counted.written += n
			sf.logWriter.recordExternalWrite(sf.status, n, err)
			remaining -= n
		} else if err != nil {
			sf.logWriter.recordExternalWrite(sf.status, 0, err)
		}
		if err != nil {
			sf.idle.err = err
			return err
		}
		if n == 0 {
			return io.ErrUnexpectedEOF
		}
	}
	return nil
}

var originalPrimaryCopyBuffers = sync.Pool{
	New: func() any {
		buffer := make([]byte, mediaWriteChunk)
		return &buffer
	},
}

type originalPrimaryHeaderPlan struct {
	header http.Header
	status int
}

func (p *originalPrimaryHeaderPlan) Header() http.Header { return p.header }
func (p *originalPrimaryHeaderPlan) WriteHeader(status int) {
	if p.status == 0 {
		p.status = status
	}
}
func (p *originalPrimaryHeaderPlan) Write(data []byte) (int, error) {
	if p.status == 0 {
		p.status = http.StatusOK
	}
	return len(data), nil
}

type originalPrimaryRange struct{ start, length int64 }

// A single-range HEAD probe delegates validators and If-Range to ServeContent
// without invoking its multipart producer. The original range syntax retains
// the pinned standard library's suffix, trimming and skipped-overlap behavior.
func originalPrimaryRanges(header string, size int64) ([]originalPrimaryRange, error) {
	if !strings.HasPrefix(header, "bytes=") || size <= 0 {
		return nil, io.ErrUnexpectedEOF
	}
	var ranges []originalPrimaryRange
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
			ranges = append(ranges, originalPrimaryRange{size - length, length})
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
		ranges = append(ranges, originalPrimaryRange{start, end - start + 1})
	}
	return ranges, nil
}

func originalPrimaryRangeHeaders(region originalPrimaryRange, contentType string, size int64) textproto.MIMEHeader {
	return textproto.MIMEHeader{
		"Content-Range": {fmt.Sprintf("bytes %d-%d/%d", region.start, region.start+region.length-1, size)},
		"Content-Type":  {contentType},
	}
}

type originalPrimarySizeCounter struct{ bytes int64 }

func (c *originalPrimarySizeCounter) Write(data []byte) (int, error) {
	if int64(len(data)) > math.MaxInt64-c.bytes {
		return 0, io.ErrUnexpectedEOF
	}
	c.bytes += int64(len(data))
	return len(data), nil
}

func originalPrimaryMultipartSize(boundary, contentType string, size int64, ranges []originalPrimaryRange) (int64, error) {
	counter := &originalPrimarySizeCounter{}
	writer := multipart.NewWriter(counter)
	if err := writer.SetBoundary(boundary); err != nil {
		return 0, err
	}
	var dataBytes int64
	for _, region := range ranges {
		if _, err := writer.CreatePart(originalPrimaryRangeHeaders(region, contentType, size)); err != nil {
			return 0, err
		}
		if region.length > math.MaxInt64-dataBytes {
			return 0, io.ErrUnexpectedEOF
		}
		dataBytes += region.length
	}
	if err := writer.Close(); err != nil {
		return 0, err
	}
	if counter.bytes > math.MaxInt64-dataBytes {
		return 0, io.ErrUnexpectedEOF
	}
	return counter.bytes + dataBytes, nil
}

func copyOriginalPrimaryRange(writer io.Writer, reader io.Reader, remaining int64, buffer []byte) error {
	for remaining > 0 {
		length := len(buffer)
		if remaining < int64(length) {
			length = int(remaining)
		}
		n, readErr := reader.Read(buffer[:length])
		if n < 0 || n > length {
			return primaryio.ErrReadResult
		}
		if n > 0 {
			written, writeErr := writer.Write(buffer[:n])
			if writeErr != nil {
				return writeErr
			}
			if written != n {
				return io.ErrShortWrite
			}
			remaining -= int64(n)
		}
		if readErr != nil {
			if remaining == 0 && errors.Is(readErr, io.EOF) {
				return nil
			}
			return readErr
		}
		if n == 0 {
			return io.ErrNoProgress
		}
	}
	return nil
}

func parseOriginalPrimaryContentRange(header string, size int64) (start, length int64, ok bool) {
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

func applyOriginalPrimaryHeaders(dst, src http.Header) {
	for key := range dst {
		delete(dst, key)
	}
	for key, values := range src {
		dst[key] = append([]string(nil), values...)
	}
}

// Direct-play GET bodies (full, single-range, and genuine multipart) are copied
// synchronously with a pooled mediaWriteChunk buffer (or bounded kernel sendfile
// when an unwrapped HTTP/1.1 ReaderFrom is available), reducing per-chunk
// primaryio lock acquisitions and syscalls while retaining standard conditional
// and If-Range semantics.
func serveOriginalPrimaryContent(w http.ResponseWriter, r *http.Request, name string, modified time.Time, contentType string, size int64, content *primaryio.ReadSeeker) error {
	return serveOriginalPrimaryContentWithSendFile(w, r, name, modified, contentType, size, content, nil)
}

func serveOriginalPrimaryContentWithSendFile(w http.ResponseWriter, r *http.Request, name string, modified time.Time, contentType string, size int64, content *primaryio.ReadSeeker, sf *originalPrimarySendFile) error {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.ServeContent(w, r, name, modified, content)
		return nil
	}
	rangeHeader := r.Header.Get("Range")
	if !strings.Contains(rangeHeader, ",") {
		if r.Method == http.MethodHead {
			http.ServeContent(w, r, name, modified, content)
			return nil
		}
		if !hasConditionalRequestHeaders(r.Header) {
			if status, start, length, ok := parseFastSingleRange(rangeHeader, size); ok {
				h := w.Header()
				h.Set("Accept-Ranges", "bytes")
				if !modified.IsZero() && !modified.Equal(originalPrimaryUnixEpoch) {
					h.Set("Last-Modified", modified.UTC().Format(http.TimeFormat))
				}
				if status == http.StatusPartialContent {
					h.Set("Content-Range", formatContentRange(start, length, size))
				}
				h.Set("Content-Length", strconv.FormatInt(length, 10))
				w.WriteHeader(status)
				if sf != nil {
					sf.status = status
					return copyOriginalPrimarySendFile(sf, content, start, length)
				}
				if _, err := content.Seek(start, io.SeekStart); err != nil {
					return err
				}
				bufPtr := originalPrimaryCopyBuffers.Get().(*[]byte)
				defer originalPrimaryCopyBuffers.Put(bufPtr)
				return copyOriginalPrimaryRange(w, content, length, *bufPtr)
			}
		}
		head := r.Clone(r.Context())
		head.Method = http.MethodHead
		plan := &originalPrimaryHeaderPlan{header: w.Header().Clone()}
		http.ServeContent(plan, head, name, modified, content)
		if plan.status != http.StatusOK && plan.status != http.StatusPartialContent {
			http.ServeContent(w, r, name, modified, content)
			return nil
		}
		start, length := int64(0), size
		if plan.status == http.StatusPartialContent {
			var ok bool
			start, length, ok = parseOriginalPrimaryContentRange(plan.header.Get("Content-Range"), size)
			if !ok {
				http.ServeContent(w, r, name, modified, content)
				return nil
			}
		}
		applyOriginalPrimaryHeaders(w.Header(), plan.header)
		w.WriteHeader(plan.status)
		if length == 0 {
			return nil
		}
		if sf != nil {
			sf.status = plan.status
			return copyOriginalPrimarySendFile(sf, content, start, length)
		}
		if _, err := content.Seek(start, io.SeekStart); err != nil {
			return err
		}
		bufPtr := originalPrimaryCopyBuffers.Get().(*[]byte)
		defer originalPrimaryCopyBuffers.Put(bufPtr)
		return copyOriginalPrimaryRange(w, content, length, *bufPtr)
	}
	head := r.Clone(r.Context())
	head.Method = http.MethodHead
	// Multi-range HEAD also starts an unjoined producer in the pinned standard
	// library. A single-range probe exercises the same preconditions without it.
	head.Header.Set("Range", "bytes=0-0")
	plan := &originalPrimaryHeaderPlan{header: w.Header().Clone()}
	http.ServeContent(plan, head, name, modified, content)
	if plan.status != http.StatusPartialContent {
		http.ServeContent(w, r, name, modified, content)
		return nil
	}
	ranges, err := originalPrimaryRanges(r.Header.Get("Range"), size)
	if err != nil || len(ranges) < 2 {
		http.ServeContent(w, r, name, modified, content)
		return nil
	}
	var rangeBytes int64
	for _, region := range ranges {
		if region.length > size-rangeBytes {
			full := r.Clone(r.Context())
			full.Header.Del("Range")
			http.ServeContent(w, full, name, modified, content)
			return nil
		}
		rangeBytes += region.length
	}
	writer := multipart.NewWriter(w)
	length, err := originalPrimaryMultipartSize(writer.Boundary(), contentType, size, ranges)
	if err != nil {
		return err
	}
	plan.header.Del("Content-Range")
	plan.header.Set("Content-Type", "multipart/byteranges; boundary="+writer.Boundary())
	plan.header.Set("Content-Length", strconv.FormatInt(length, 10))
	applyOriginalPrimaryHeaders(w.Header(), plan.header)
	w.WriteHeader(plan.status)
	if r.Method == http.MethodHead {
		return nil
	}
	bufPtr := originalPrimaryCopyBuffers.Get().(*[]byte)
	defer originalPrimaryCopyBuffers.Put(bufPtr)
	buffer := *bufPtr
	for _, region := range ranges {
		if err := r.Context().Err(); err != nil {
			return err
		}
		part, err := writer.CreatePart(originalPrimaryRangeHeaders(region, contentType, size))
		if err != nil {
			return err
		}
		if _, err := content.Seek(region.start, io.SeekStart); err != nil {
			return err
		}
		if err := copyOriginalPrimaryRange(part, content, region.length, buffer); err != nil {
			return err
		}
	}
	return writer.Close()
}
