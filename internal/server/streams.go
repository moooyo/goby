package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/primaryio"
	"github.com/moooyo/goby/internal/streamhttp"
	"github.com/moooyo/goby/internal/transcode"
)

// Shared media aliases dispatch to original or negotiated conversion delivery.
// A filename here is a delivery alias, never a filesystem lookup argument.
func (s *Server) registerStreamRoutes(mux *http.ServeMux) {
	for _, resource := range []string{"Videos", "Audio"} {
		var handler http.HandlerFunc
		if resource == "Videos" {
			standard := s.requireEmbyOrMediaTicket(s.videoStream)
			fastPath := s.directVideoStreamWithFastPath(standard)
			handler = func(w http.ResponseWriter, r *http.Request) {
				if _, present, _ := extractMediaTicketQueryParam(r); present {
					standard(w, r)
					return
				}
				fastPath(w, r)
			}
		} else {
			handler = s.requireEmbyOrMediaTicket(s.audioStream)
		}
		for _, base := range []string{"/emby/" + resource, "/emby/" + strings.ToLower(resource), "/" + resource, "/" + strings.ToLower(resource)} {
			mux.HandleFunc("GET "+base+"/{Id}/stream", handler)
			mux.HandleFunc("GET "+base+"/{Id}/{StreamFileName}", handler)
		}
	}
}

func streamValues(r *http.Request) (map[string]string, error) {
	return streamhttp.ParseRequestQuery(r)
}

func streamAlias(name string) (container string, original bool, valid bool) {
	return streamhttp.ParseStreamAlias(name)
}

// serveOriginalMedia consumes an owned source reopened against the exact planning
// snapshot. Universal and legacy responses use the same bounded reader and retain
// Store ownership until actual reads, cancellation cleanup and FD Close finish.
func (s *Server) serveOriginalMedia(w http.ResponseWriter, r *http.Request, file *os.File, source library.MediaFile, content *primaryio.ReadSeeker) {
	s.serveOriginalMediaWithLease(w, r, file, source, content, nil)
}

func (s *Server) serveOriginalMediaWithLease(w http.ResponseWriter, r *http.Request, file *os.File, source library.MediaFile, content *primaryio.ReadSeeker, pre *preRegisteredOriginalLease) {
	defer func() {
		if err := content.Close(); err != nil {
			panic(http.ErrAbortHandler)
		}
	}()
	ctx := content.Context()
	if ctx.Value(principalKey) == nil {
		if principal := r.Context().Value(principalKey); principal != nil {
			ctx = context.WithValue(ctx, principalKey, principal)
		}
	}
	r = r.WithContext(ctx)
	work, finish, err := s.guardOriginalMediaWithLease(w, r, file, source, pre)
	if err != nil {
		if errors.Is(err, identity.ErrUnauthorized) {
			s.identityError(w, r, err)
		} else if errors.Is(err, library.ErrBusy) || errors.Is(err, transcode.ErrBusy) {
			w.Header().Set("Retry-After", "2")
			apiError(w, r, http.StatusTooManyRequests, "stream_limit", "The authenticated owner has reached its active media stream limit.")
		} else if errors.Is(err, context.Canceled) {
			if r.Context().Err() == nil {
				apiError(w, r, http.StatusServiceUnavailable, "media_cancelled", "The original media response was cancelled.")
			}
		} else {
			s.libraryError(w, r, err)
		}
		return
	}
	defer func() {
		// Keep per-owner original admission until actual source methods and
		// descriptor cleanup finish, then join/release authorization watchers.
		defer finish()
		if err := content.Close(); err != nil {
			panic(http.ErrAbortHandler)
		}
	}()
	defer bridgeOriginalReadCancellation(work, content)()
	r = r.WithContext(work)
	writer, err := newIdleResponseWriter(w, work, mediaWriteIdle)
	if err != nil {
		panic(http.ErrAbortHandler)
	}
	finishWriter := finishOriginalPrimaryWriter(writer, func() { s.failOriginalMediaPolicy(work) })
	defer finishWriter()
	w.Header().Set("Content-Type", source.MIMEType)
	w.Header().Set("ETag", source.ETag)
	w.Header().Set("Cache-Control", streamhttp.CacheControlPrivateNoTransform)
	w.Header().Set("Access-Control-Expose-Headers", streamhttp.ExposeMediaHeaders)
	var changeTimeNs int64
	if source.Item.Media != nil {
		changeTimeNs = source.Item.Media.FileChangeTimeNs
	}
	modified := streamhttp.EffectiveModifiedTime(source.ModifiedAt, changeTimeNs)
	// net/http provides byte/suffix/multipart ranges, HEAD, If-Range and
	// conditional responses. Ticks never become a guessed source-byte offset.
	// Linux ctime invalidates date validators when a writer restores mtime;
	// ETags remain the precise validator because HTTP dates have second precision.
	counted := &originalPrimaryResponseWriter{writer: writer}
	var sf *originalPrimarySendFile
	if file != nil && r.Method == http.MethodGet && r.TLS == nil && r.ProtoMajor == 1 {
		base := w
		var logWriter *requestLogWriter
		if lw, ok := base.(*requestLogWriter); ok {
			logWriter = lw
			base = lw.writer
		}
		if rf, ok := base.(io.ReaderFrom); ok {
			sf = &originalPrimarySendFile{
				file:      file,
				rf:        rf,
				idle:      writer,
				counted:   counted,
				logWriter: logWriter,
			}
		}
	}
	if err := serveOriginalPrimaryContentWithSendFile(counted, r, "original."+source.Container, modified, source.MIMEType, source.Size, content, sf); err != nil {
		s.failOriginalMediaPolicy(work)
		panic(http.ErrAbortHandler)
	}
	if originalPrimaryBodyError(r, content, writer, counted) != nil {
		s.failOriginalMediaPolicy(work)
		panic(http.ErrAbortHandler)
	}
	if work.Err() != nil {
		s.failOriginalMediaPolicy(work)
		panic(http.ErrAbortHandler)
	}
	// Buffered transport delivery is not complete until the final flush succeeds.
	// This also stops and joins the deadline callback before reporting presence.
	finishWriter()
	if work.Err() != nil {
		s.failOriginalMediaPolicy(work)
		panic(http.ErrAbortHandler)
	}
	if r.Method != http.MethodHead && (writer.status == http.StatusOK || writer.status == http.StatusPartialContent) {
		s.touchOriginalMediaPolicy(work, r.Context().Value(principalKey).(identity.Principal))
	}
	if r.Method != http.MethodHead && writer.err == nil && writer.status == http.StatusOK && r.Header.Get("Range") == "" {
		s.completeOriginalMediaPolicy(work)
	} else if writer.err != nil || writer.status != http.StatusOK && writer.status != http.StatusPartialContent {
		s.failOriginalMediaPolicy(work)
	}
}
