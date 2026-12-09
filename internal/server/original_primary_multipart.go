package server

import (
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/primaryio"
	"github.com/moooyo/goby/internal/streamhttp"
)

const originalPrimarySendFileChunk = 2 * 1024 * 1024

var originalPrimaryUnixEpoch = time.Unix(0, 0)

func hasConditionalRequestHeaders(h http.Header) bool {
	return streamhttp.HasConditionalRequestHeaders(h)
}

func parseFastSingleRange(rangeHeader string, size int64) (status int, start, length int64, ok bool) {
	return streamhttp.ParseFastSingleRange(rangeHeader, size)
}

func formatContentRange(start, length, size int64) string {
	return streamhttp.FormatContentRange(start, length, size)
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

type originalPrimaryRange = streamhttp.ByteRange

func originalPrimaryRanges(header string, size int64) ([]originalPrimaryRange, error) {
	return streamhttp.ParseRanges(header, size)
}

func originalPrimaryRangeHeaders(region originalPrimaryRange, contentType string, size int64) textproto.MIMEHeader {
	return streamhttp.RangePartHeaders(region, contentType, size)
}

func originalPrimaryMultipartSize(boundary, contentType string, size int64, ranges []originalPrimaryRange) (int64, error) {
	return streamhttp.MultipartRangesSize(boundary, contentType, size, ranges)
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
	return streamhttp.ParseContentRange(header, size)
}

func applyOriginalPrimaryHeaders(dst, src http.Header) {
	streamhttp.ApplyHeaders(dst, src)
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
		if region.Length > size-rangeBytes {
			full := r.Clone(r.Context())
			full.Header.Del("Range")
			http.ServeContent(w, full, name, modified, content)
			return nil
		}
		rangeBytes += region.Length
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
		if _, err := content.Seek(region.Start, io.SeekStart); err != nil {
			return err
		}
		if err := copyOriginalPrimaryRange(part, content, region.Length, buffer); err != nil {
			return err
		}
	}
	return writer.Close()
}
