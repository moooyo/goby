package server

import (
	"context"
	"io"
	"net/http"
	"strconv"

	"github.com/moooyo/goby/internal/streamhttp"
)

// A BIF response accepts exactly one byte range. Multi-range, malformed and
// unsatisfiable requests return 416; an unmatched If-Range selects full content.
// Dates are deliberately not validators: source identities and immutable
// derivative digests are more precise than second-resolution modification time.
func (s *Server) serveAnalysisPreviewContent(w http.ResponseWriter, r *http.Request, content io.ReadSeeker, size int64, contentType, etag string, ranges bool) {
	if r.Context().Err() != nil {
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", streamhttp.CacheControlPrivateNoCacheNoTransform)
	if ranges {
		w.Header().Set("Accept-Ranges", "bytes")
	}
	w.Header().Set("Access-Control-Expose-Headers", streamhttp.ExposePreviewHeaders)
	if present, matched := streamhttp.IfMatchStrong(r.Header, etag); present && !matched {
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}
	if streamhttp.IfNoneMatch(r.Header, etag) {
		w.Header().Del("Content-Length")
		w.WriteHeader(http.StatusNotModified)
		return
	}
	start, length, status := int64(0), size, http.StatusOK
	if rangeValues := r.Header.Values("Range"); ranges && len(rangeValues) != 0 {
		if streamhttp.IfRangeMatchesETag(r.Header.Values("If-Range"), etag) {
			var valid bool
			if len(rangeValues) == 1 {
				start, length, valid = analysisPreviewSingleRange(rangeValues[0], size)
			}
			if !valid {
				w.Header().Set("Content-Range", streamhttp.FormatUnsatisfiableContentRange(size))
				w.Header().Set("Content-Length", "0")
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			status = http.StatusPartialContent
			w.Header().Set("Content-Range", streamhttp.FormatContentRange(start, length, size))
		}
	}
	if _, err := content.Seek(start, io.SeekStart); err != nil {
		w.Header().Del("ETag")
		w.Header().Del("Content-Range")
		s.analysisPreviewError(w, r, err)
		return
	}
	writer, err := newIdleResponseWriter(w, r.Context(), mediaWriteIdle)
	if err != nil {
		panic(http.ErrAbortHandler)
	}
	defer writer.finish()
	w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	writer.WriteHeader(status)
	if r.Method == http.MethodHead {
		return
	}
	if _, err := io.CopyN(writer, analysisPreviewContextReader{context: r.Context(), reader: content}, length); err != nil || writer.err != nil || r.Context().Err() != nil {
		panic(http.ErrAbortHandler)
	}
}

type analysisPreviewContextReader struct {
	context context.Context
	reader  io.Reader
}

func (reader analysisPreviewContextReader) Read(buffer []byte) (int, error) {
	if err := reader.context.Err(); err != nil {
		return 0, err
	}
	n, err := reader.reader.Read(buffer)
	if cancelled := reader.context.Err(); cancelled != nil {
		return n, cancelled
	}
	return n, err
}

func analysisPreviewStrongMatch(header, etag string) bool {
	return streamhttp.MatchETagStrong(header, etag)
}

func analysisPreviewSingleRange(value string, size int64) (int64, int64, bool) {
	return streamhttp.ParseStrictSingleRange(value, size)
}
