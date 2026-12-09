package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"time"
	"unicode/utf8"

	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
)

const (
	maxDetachedMetadataUploadBytes int64 = 16 << 30
	detachedMetadataUploadIdle           = 30 * time.Second
	detachedMetadataUploadLifetime       = 30 * time.Minute
)

var errDetachedMetadataPayloadLarge = errors.New("detached metadata upload body exceeds its HTTP limit")

func (s *Server) registerAdminDetachedMetadataRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /admin/v1/detached-metadata/status", s.requireAdmin(s.adminDetachedMetadataStatus))
	mux.HandleFunc("POST /admin/v1/detached-metadata/sync/preview", s.requireAdmin(s.adminDetachedMetadataSyncPreview))
	mux.HandleFunc("POST /admin/v1/detached-metadata/sync", s.requireAdmin(s.adminDetachedMetadataSync))
	mux.HandleFunc("GET /admin/v1/detached-metadata/backup/export", s.requireAdmin(s.adminDetachedMetadataBackupExport))
	mux.HandleFunc("POST /admin/v1/detached-metadata/backup/import", s.requireAdmin(s.adminDetachedMetadataBackupImport))
}

func detachedMetadataNoCache(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
}

func (s *Server) adminDetachedMetadataStatus(w http.ResponseWriter, r *http.Request) {
	detachedMetadataNoCache(w)
	if !rootBindingNoQuery(w, r) {
		return
	}
	actor := r.Context().Value(principalKey).(identity.Principal)
	status, err := s.library.GetDetachedMetadataStatus(r.Context(), actor)
	if err != nil {
		s.detachedMetadataError(w, r, err)
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{"Status": status})
}

func decodeDetachedMetadataSyncDirection(w http.ResponseWriter, r *http.Request) (library.DetachedMetadataSyncDirection, bool) {
	if !rootBindingNoQuery(w, r) {
		return "", false
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		apiError(w, r, http.StatusUnsupportedMediaType, "unsupported_media_type", "Use application/json for this request.")
		return "", false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	data, err := io.ReadAll(r.Body)
	if err != nil || !utf8.Valid(data) {
		apiError(w, r, http.StatusBadRequest, "invalid_input", "Supply a UTF-8 JSON object no larger than 4 KiB.")
		return "", false
	}
	values, invalid := managedUserObject(data, []string{"Direction"}, "")
	if invalid != nil {
		apiError(w, r, http.StatusBadRequest, "invalid_input", "Supply a JSON object with a single Direction field.")
		return "", false
	}
	invalid = make(map[string]string)
	var direction string
	managedUserValue(values["Direction"], "Direction", &direction, invalid)
	if len(invalid) != 0 || (direction != string(library.DetachedMetadataSyncImport) && direction != string(library.DetachedMetadataSyncExport)) {
		apiError(w, r, http.StatusBadRequest, "invalid_input", "Direction must be either import or export.")
		return "", false
	}
	return library.DetachedMetadataSyncDirection(direction), true
}

func (s *Server) adminDetachedMetadataSyncPreview(w http.ResponseWriter, r *http.Request) {
	detachedMetadataNoCache(w)
	direction, ok := decodeDetachedMetadataSyncDirection(w, r)
	if !ok {
		return
	}
	actor := r.Context().Value(principalKey).(identity.Principal)
	report, err := s.library.SyncDetachedMetadata(r.Context(), actor, direction, true)
	if err != nil {
		s.detachedMetadataError(w, r, err)
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{"Report": report})
}

func (s *Server) adminDetachedMetadataSync(w http.ResponseWriter, r *http.Request) {
	detachedMetadataNoCache(w)
	direction, ok := decodeDetachedMetadataSyncDirection(w, r)
	if !ok {
		return
	}
	actor := r.Context().Value(principalKey).(identity.Principal)
	report, err := s.library.SyncDetachedMetadata(r.Context(), actor, direction, false)
	if err != nil {
		s.detachedMetadataError(w, r, err)
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{"Report": report})
}

func (s *Server) adminDetachedMetadataBackupExport(w http.ResponseWriter, r *http.Request) {
	detachedMetadataNoCache(w)
	if !rootBindingNoQuery(w, r) {
		return
	}
	actor := r.Context().Value(principalKey).(identity.Principal)
	status, err := s.library.GetDetachedMetadataStatus(r.Context(), actor)
	if err != nil {
		s.detachedMetadataError(w, r, err)
		return
	}
	if !status.Enabled {
		apiError(w, r, http.StatusServiceUnavailable, "detached_metadata_disabled", "Detached metadata storage is not configured on this server.")
		return
	}

	filename := fmt.Sprintf("goby-detached-metadata-%s.tar.gz", time.Now().UTC().Format("20060102-150405Z"))
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}

	writer, err := newIdleResponseWriter(w, r.Context(), mediaWriteIdle)
	if err != nil {
		s.detachedMetadataError(w, r, err)
		return
	}
	defer writer.finish()

	if _, err := s.library.ExportDetachedMetadataBackup(r.Context(), actor, writer); err != nil {
		// Headers and partial gzip data may already have been written; record
		// the error on the idle writer so finish() aborts the HTTP stream cleanly.
		if writer.status == 0 {
			w.Header().Del("Content-Disposition")
			s.detachedMetadataError(writer, r, err)
			return
		}
		writer.err = err
		return
	}
}

func detachedMetadataArchiveContentType(r *http.Request) bool {
	if len(r.Header.Values("Content-Type")) != 1 {
		return false
	}
	mediaType, parameters, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || len(parameters) != 0 {
		return false
	}
	return mediaType == "application/gzip" || mediaType == "application/x-gzip" || mediaType == "application/octet-stream"
}

func parseDetachedMetadataConflictPolicy(r *http.Request) (library.DetachedMetadataRestoreConflictPolicy, bool) {
	if r.URL.RawQuery == "" && !r.URL.ForceQuery {
		return library.DetachedMetadataRestoreSkipExisting, true
	}
	if len(r.URL.RawQuery) > 256 || (r.URL.ForceQuery && r.URL.RawQuery == "") {
		return "", false
	}
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return "", false
	}
	for key, entries := range values {
		if key != "ConflictPolicy" || len(entries) != 1 {
			return "", false
		}
	}
	policy := library.DetachedMetadataRestoreConflictPolicy(values.Get("ConflictPolicy"))
	if policy != library.DetachedMetadataRestoreSkipExisting && policy != library.DetachedMetadataRestoreOverwrite {
		return "", false
	}
	return policy, true
}

func (s *Server) adminDetachedMetadataBackupImport(w http.ResponseWriter, r *http.Request) {
	detachedMetadataNoCache(w)
	policy, ok := parseDetachedMetadataConflictPolicy(r)
	if !ok {
		apiError(w, r, http.StatusBadRequest, "invalid_input", "ConflictPolicy must be skip or overwrite.")
		return
	}
	if !detachedMetadataArchiveContentType(r) {
		apiError(w, r, http.StatusUnsupportedMediaType, "unsupported_media_type", "Use application/gzip or application/octet-stream for metadata archive uploads.")
		return
	}
	actor := r.Context().Value(principalKey).(identity.Principal)
	if !s.library.DetachedMetadataEnabled() {
		apiError(w, r, http.StatusServiceUnavailable, "detached_metadata_disabled", "Detached metadata storage is not configured on this server.")
		return
	}

	if r.ContentLength > maxDetachedMetadataUploadBytes {
		apiError(w, r, http.StatusRequestEntityTooLarge, "payload_too_large", "The uploaded metadata archive exceeds the maximum allowed size.")
		return
	}

	uploadCtx, cancelUpload := context.WithTimeout(r.Context(), detachedMetadataUploadLifetime)
	defer cancelUpload()
	body := newDetachedMetadataUploadBody(w, r.Body, uploadCtx, maxDetachedMetadataUploadBytes)
	defer body.Close()

	report, err := s.library.RestoreDetachedMetadataBackup(uploadCtx, actor, body, library.DetachedMetadataRestoreOptions{
		ConflictPolicy: policy,
	})
	if err != nil {
		if !body.complete() && r.ProtoMajor == 1 {
			w.Header().Set("Connection", "close")
		}
		if errors.Is(err, errDetachedMetadataPayloadLarge) {
			apiError(w, r, http.StatusRequestEntityTooLarge, "payload_too_large", "The uploaded metadata archive exceeds the maximum allowed size.")
			return
		}
		s.detachedMetadataError(w, r, err)
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{"Report": report})
}

type detachedMetadataUploadBody struct {
	body       io.ReadCloser
	controller *http.ResponseController
	ctx        context.Context
	remaining  int64
	eof        bool
}

func newDetachedMetadataUploadBody(w http.ResponseWriter, body io.ReadCloser, ctx context.Context, maxBytes int64) *detachedMetadataUploadBody {
	if body == nil {
		body = http.NoBody
	}
	return &detachedMetadataUploadBody{
		body:       body,
		controller: http.NewResponseController(w),
		ctx:        ctx,
		remaining:  maxBytes,
	}
}

func (b *detachedMetadataUploadBody) complete() bool {
	return b.eof
}

func (b *detachedMetadataUploadBody) Read(p []byte) (int, error) {
	if err := b.ctx.Err(); err != nil {
		return 0, err
	}
	deadline := time.Now().Add(detachedMetadataUploadIdle)
	if bound, ok := b.ctx.Deadline(); ok && bound.Before(deadline) {
		deadline = bound
	}
	if err := supportedDeadline(b.controller.SetReadDeadline(deadline)); err != nil {
		return 0, err
	}
	if int64(len(p)) > b.remaining+1 {
		p = p[:b.remaining+1]
	}
	n, err := b.body.Read(p)
	if int64(n) > b.remaining {
		return 0, errDetachedMetadataPayloadLarge
	}
	b.remaining -= int64(n)
	if errors.Is(err, io.EOF) {
		b.eof = true
		_ = b.controller.SetReadDeadline(time.Time{})
	}
	return n, err
}

func (b *detachedMetadataUploadBody) Close() error {
	if !b.eof {
		_ = b.controller.SetReadDeadline(time.Now())
	}
	err := b.body.Close()
	_ = b.controller.SetReadDeadline(time.Time{})
	return err
}

var detachedMetadataErrorRules = []domainErrorRule{
	errorRule(http.StatusBadRequest, "invalid_archive", "The metadata archive could not be verified. Ensure it is an intact Goby detached metadata backup.", library.ErrDetachedMetadataArchiveInvalid),
	errorRule(http.StatusConflict, "operation_busy", "Another detached metadata synchronization or restore operation is already in progress.", library.ErrBusy),
}

func (s *Server) detachedMetadataError(w http.ResponseWriter, r *http.Request, err error) {
	if writeMappedError(w, r, err, detachedMetadataErrorRules) {
		return
	}
	if errors.Is(err, library.ErrUnavailable) && !s.library.DetachedMetadataEnabled() {
		apiError(w, r, http.StatusServiceUnavailable, "detached_metadata_disabled", "Detached metadata storage is not configured on this server.")
		return
	}
	s.libraryError(w, r, err)
}
