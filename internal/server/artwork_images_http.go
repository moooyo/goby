package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/moooyo/goby/internal/artwork"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/streamhttp"
)

// Every open is an authorization/source operation, including the second open
// before a cache validator or response. Public avatars supply their own narrow
// public-login predicate; item and entity openers always require current ACLs.
func (s *Server) serveArtworkImage(w http.ResponseWriter, r *http.Request, open func(context.Context) (io.ReadCloser, library.Image, error)) {
	request, err := parseImageRequest(r)
	if err != nil {
		s.artworkManagementError(w, r, artwork.ErrInvalidOptions)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	select {
	case s.images.slots <- struct{}{}:
	case <-ctx.Done():
		s.artworkManagementError(w, r, ctx.Err())
		return
	}
	processing := true
	defer func() {
		if processing {
			<-s.images.slots
		}
	}()
	reader, source, err := open(ctx)
	if err != nil {
		s.artworkManagementError(w, r, err)
		return
	}
	key := imageVariantKey(source.Tag, request.options)
	etag, keyHash := imageETagForKey(source.Tag, key, request.options)
	result, found := s.images.getWithHash(key, keyHash)
	if !found {
		rendered, renderErr := artwork.RenderJoinedInputTagged(ctx, reader, request.options)
		renderErr = errors.Join(renderErr, reader.Close())
		if renderErr != nil {
			s.artworkManagementError(w, r, renderErr)
			return
		}
		if rendered.Source.Tag != source.ContentDigest() {
			s.artworkManagementError(w, r, library.ErrUnavailable)
			return
		}
		result = cachedImage{key: key, keyHash: keyHash, contentType: rendered.MIMEType, etag: etag, data: rendered.Bytes}
		s.images.put(result)
	} else {
		if err := reader.Close(); err != nil {
			s.artworkManagementError(w, r, err)
			return
		}
	}
	fresh, current, err := open(ctx)
	if err != nil {
		s.artworkManagementError(w, r, err)
		return
	}
	if err := fresh.Close(); err != nil {
		s.artworkManagementError(w, r, err)
		return
	}
	if source.Tag != current.Tag || source.ContentDigest() != current.ContentDigest() {
		s.artworkManagementError(w, r, library.ErrRevisionConflict)
		return
	}
	if err := ctx.Err(); err != nil {
		s.artworkManagementError(w, r, err)
		return
	}
	transferSize := cap(result.data)
	unchanged := streamhttp.IfNoneMatch(r.Header, result.etag)
	if r.Method == http.MethodHead || unchanged {
		transferSize = 0
	}
	release, admitted := s.images.beginTransfer(transferSize)
	if !admitted {
		s.artworkManagementError(w, r, artwork.ErrManagedLimit)
		return
	}
	defer release()
	<-s.images.slots
	processing = false
	writer, err := newIdleResponseWriter(w, r.Context(), mediaWriteIdle)
	if err != nil {
		panic(http.ErrAbortHandler)
	}
	defer writer.finish()
	w.Header().Set("Content-Type", result.contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("ETag", result.etag)
	w.Header().Set("Cache-Control", streamhttp.CacheControlPrivateNoCacheNoTransform)
	if unchanged {
		w.Header().Del("Content-Length")
		writer.WriteHeader(http.StatusNotModified)
		return
	}
	if request.tag == source.Tag && !source.ModifiedAt.IsZero() {
		w.Header().Set("Last-Modified", source.ModifiedAt.UTC().Format(http.TimeFormat))
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(result.data)))
	writer.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = writer.Write(result.data)
	}
}

var artworkManagementErrorRules = []domainErrorRule{
	errorRule(http.StatusForbidden, "access_denied", "The image operation is not permitted.", identity.ErrClientSessionForbidden, library.ErrForbidden),
	errorRule(http.StatusNotFound, "not_found", "The image or its owner was not found.", identity.ErrNotFound, library.ErrNotFound),
	retryErrorRule("2", http.StatusTooManyRequests, "artwork_limit", "The bounded artwork storage or transfer capacity has been reached.", artwork.ErrManagedLimit),
	errorRule(http.StatusBadRequest, "invalid_artwork_request", "Check the target, type, index, revision and image order.", artwork.ErrManagedTarget, artwork.ErrInvalidOptions, library.ErrInvalidInput, identity.ErrInvalidInput),
	errorRule(http.StatusServiceUnavailable, "artwork_unavailable", "The artwork is currently unavailable.", artwork.ErrManagedStorage, library.ErrUnavailable, context.DeadlineExceeded),
}

func (s *Server) artworkManagementError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, context.Canceled):
	case matchesAnyError(err, library.ErrRevisionConflict, artwork.ErrManagedConflict):
		apiError(w, r, http.StatusConflict, "artwork_conflict", "The images changed. Reload them before applying this edit.")
	case isIdentityAuthError(err):
		s.identityError(w, r, err)
	case writeMappedError(w, r, err, artworkManagementErrorRules):
	default:
		s.imageError(w, r, err)
	}
}
