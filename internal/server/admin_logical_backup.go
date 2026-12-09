package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/logicalbackup"
)

const (
	adminLogicalBackupMaxBodyBytes    int64 = 64 << 20 // 64 MiB
	adminLogicalBackupExportJSONLimit int64 = 16 << 10 // 16 KiB
	adminLogicalBackupPassphraseHdr         = "X-Goby-Backup-Passphrase"
	adminLogicalBackupVersionHdr            = "X-Goby-Logical-Backup-Version"
)

var (
	errLogicalBackupInvalidInput = errors.New("invalid logical backup request")
	errLogicalBackupMediaType    = errors.New("unsupported logical backup media type")
	errLogicalBackupPayloadLarge = fmt.Errorf("logical backup request body exceeds limit: %w", logicalbackup.ErrLimitExceeded)
	errLogicalBackupUnavailable  = errors.New("logical backup store is unavailable")
)

type logicalBackupDeps struct {
	newSource func() logicalbackup.DataSource
	newSink   func() logicalbackup.DataSink
	adminAuth func(http.HandlerFunc) http.HandlerFunc
	now       func() time.Time
}

func (s *Server) defaultLogicalBackupDeps() logicalBackupDeps {
	return logicalBackupDeps{
		newSource: func() logicalbackup.DataSource {
			if s == nil || s.db == nil {
				return nil
			}
			return newPGLogicalBackupStore(s.db)
		},
		newSink: func() logicalbackup.DataSink {
			if s == nil || s.db == nil {
				return nil
			}
			return newPGLogicalBackupStore(s.db)
		},
		adminAuth: s.requireAdmin,
		now:       time.Now,
	}
}

func (s *Server) registerAdminLogicalBackupRoutes(mux *http.ServeMux) {
	s.registerAdminLogicalBackupRoutesWithDeps(mux, s.defaultLogicalBackupDeps())
}

func (s *Server) registerAdminLogicalBackupRoutesWithDeps(mux *http.ServeMux, deps logicalBackupDeps) {
	auth := deps.adminAuth
	if auth == nil {
		auth = s.requireAdmin
	}
	nowFn := deps.now
	if nowFn == nil {
		nowFn = time.Now
	}
	deps.now = nowFn

	mux.HandleFunc("POST /admin/v1/logical-backups/export", auth(s.requireControlPlane(func(w http.ResponseWriter, r *http.Request) {
		s.handleAdminLogicalBackupExport(w, r, deps)
	})))
	mux.HandleFunc("POST /admin/v1/logical-backups/inspect", auth(func(w http.ResponseWriter, r *http.Request) {
		s.handleAdminLogicalBackupInspect(w, r, deps)
	}))
	mux.HandleFunc("POST /admin/v1/logical-backups/import", auth(s.requireControlPlane(func(w http.ResponseWriter, r *http.Request) {
		s.handleAdminLogicalBackupImport(w, r, deps)
	})))
}

type adminLogicalBackupExportRequest struct {
	IncludeSecrets     bool   `json:"includeSecrets"`
	IncludeCredentials bool   `json:"includeCredentials"`
	Passphrase         string `json:"passphrase"`
}

func (s *Server) handleAdminLogicalBackupExport(w http.ResponseWriter, r *http.Request, deps logicalBackupDeps) {
	setLogicalBackupNoStoreHeaders(w)

	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		s.adminLogicalBackupError(w, r, errLogicalBackupInvalidInput)
		return
	}

	req, err := decodeLogicalBackupExportRequest(r)
	if err != nil {
		s.adminLogicalBackupError(w, r, err)
		return
	}

	var src logicalbackup.DataSource
	if deps.newSource != nil {
		src = deps.newSource()
	}
	if src == nil {
		s.adminLogicalBackupError(w, r, errLogicalBackupUnavailable)
		return
	}

	exportedAt := deps.now().UTC().Truncate(time.Second)
	encrypted := req.Passphrase != ""
	contentType := "application/gzip"
	filename := fmt.Sprintf("goby-logical-backup-%s.tar.gz", exportedAt.Format("20060102-150405"))
	if encrypted {
		contentType = "application/octet-stream"
		filename += ".age"
	}

	sw := &logicalBackupStreamWriter{
		w:           w,
		contentType: contentType,
		disposition: fmt.Sprintf("attachment; filename=%q", filename),
	}

	serverID := ""
	serverVersion := ""
	if s != nil {
		serverID = s.serverID
		serverVersion = s.version
	}

	_, err = logicalbackup.Export(r.Context(), sw, src, logicalbackup.ExportOptions{
		ServerID:           serverID,
		ServerVersion:      serverVersion,
		IncludeSecrets:     req.IncludeSecrets,
		IncludeCredentials: req.IncludeCredentials,
		AgePassphrase:      req.Passphrase,
		Now:                func() time.Time { return exportedAt },
	})
	if err != nil {
		if !sw.wroteHeader {
			s.adminLogicalBackupError(w, r, err)
			return
		}
		if s != nil && s.log != nil && !isRequestCanceled(r, err) {
			s.log.Warn("logical backup export failed after response streaming started", "err", err)
		}
		return
	}
}

func (s *Server) handleAdminLogicalBackupInspect(w http.ResponseWriter, r *http.Request, _ logicalBackupDeps) {
	setLogicalBackupNoStoreHeaders(w)

	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		s.adminLogicalBackupError(w, r, errLogicalBackupInvalidInput)
		return
	}
	if r.ContentLength > adminLogicalBackupMaxBodyBytes {
		s.adminLogicalBackupError(w, r, errLogicalBackupPayloadLarge)
		return
	}

	passphrase, ok := readLogicalBackupPassphraseHeader(r)
	if !ok {
		s.adminLogicalBackupError(w, r, errLogicalBackupInvalidInput)
		return
	}

	bodyReader := newBoundedLogicalBackupBody(r.Body, adminLogicalBackupMaxBodyBytes)
	manifest, err := logicalbackup.Inspect(r.Context(), bodyReader, logicalbackup.ImportOptions{
		AgePassphrase:  passphrase,
		MaxBundleBytes: logicalbackup.MaxBundleBytes,
	})
	if err != nil {
		if bodyReader.exceeded {
			s.adminLogicalBackupError(w, r, errLogicalBackupPayloadLarge)
			return
		}
		s.adminLogicalBackupError(w, r, err)
		return
	}

	w.Header().Set(adminLogicalBackupVersionHdr, logicalbackup.FormatVersion)
	jsonResponse(w, http.StatusOK, manifest)
}

func (s *Server) handleAdminLogicalBackupImport(w http.ResponseWriter, r *http.Request, deps logicalBackupDeps) {
	setLogicalBackupNoStoreHeaders(w)

	dryRun, strategy, err := parseLogicalBackupImportQuery(r)
	if err != nil {
		s.adminLogicalBackupError(w, r, err)
		return
	}
	if r.ContentLength > adminLogicalBackupMaxBodyBytes {
		s.adminLogicalBackupError(w, r, errLogicalBackupPayloadLarge)
		return
	}

	passphrase, ok := readLogicalBackupPassphraseHeader(r)
	if !ok {
		s.adminLogicalBackupError(w, r, errLogicalBackupInvalidInput)
		return
	}

	var sink logicalbackup.DataSink
	if !dryRun {
		if deps.newSink != nil {
			sink = deps.newSink()
		}
		if sink == nil {
			s.adminLogicalBackupError(w, r, errLogicalBackupUnavailable)
			return
		}
	}

	bodyReader := newBoundedLogicalBackupBody(r.Body, adminLogicalBackupMaxBodyBytes)
	report, err := logicalbackup.Import(r.Context(), bodyReader, sink, logicalbackup.ImportOptions{
		DryRun:         dryRun,
		Strategy:       strategy,
		AgePassphrase:  passphrase,
		MaxBundleBytes: logicalbackup.MaxBundleBytes,
	})
	if err != nil {
		if bodyReader.exceeded {
			s.adminLogicalBackupError(w, r, errLogicalBackupPayloadLarge)
			return
		}
		s.adminLogicalBackupError(w, r, err)
		return
	}

	w.Header().Set(adminLogicalBackupVersionHdr, logicalbackup.FormatVersion)
	jsonResponse(w, http.StatusOK, report)
}

func setLogicalBackupNoStoreHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
}

func decodeLogicalBackupExportRequest(r *http.Request) (adminLogicalBackupExportRequest, error) {
	var req adminLogicalBackupExportRequest

	if ctValues := r.Header.Values("Content-Type"); len(ctValues) > 0 {
		if len(ctValues) != 1 {
			return req, errLogicalBackupMediaType
		}
		mediaType, _, err := mime.ParseMediaType(ctValues[0])
		if err != nil || mediaType != "application/json" {
			return req, errLogicalBackupMediaType
		}
	}

	if r.Body == nil || r.Body == http.NoBody {
		return req, nil
	}
	if r.ContentLength > adminLogicalBackupExportJSONLimit {
		return req, errLogicalBackupPayloadLarge
	}

	raw, err := io.ReadAll(io.LimitReader(r.Body, adminLogicalBackupExportJSONLimit+1))
	if err != nil {
		return req, err
	}
	if int64(len(raw)) > adminLogicalBackupExportJSONLimit {
		return req, errLogicalBackupPayloadLarge
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return req, nil
	}
	if len(r.Header.Values("Content-Type")) == 0 {
		return req, errLogicalBackupMediaType
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return req, errLogicalBackupInvalidInput
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return req, errLogicalBackupInvalidInput
	}
	return req, nil
}

func readLogicalBackupPassphraseHeader(r *http.Request) (string, bool) {
	values := r.Header.Values(adminLogicalBackupPassphraseHdr)
	if len(values) == 0 {
		return "", true
	}
	if len(values) != 1 {
		return "", false
	}
	return values[0], true
}

func parseLogicalBackupImportQuery(r *http.Request) (bool, logicalbackup.ConflictStrategy, error) {
	dryRun := false
	strategy := logicalbackup.ConflictMergeLatest

	if r.URL.RawQuery == "" {
		if r.URL.ForceQuery {
			return false, "", errLogicalBackupInvalidInput
		}
		return dryRun, strategy, nil
	}
	if len(r.URL.RawQuery) > 1024 {
		return false, "", errLogicalBackupInvalidInput
	}

	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return false, "", errLogicalBackupInvalidInput
	}

	for key, entries := range values {
		if len(entries) != 1 {
			return false, "", errLogicalBackupInvalidInput
		}
		val := strings.TrimSpace(entries[0])
		switch key {
		case "dryRun":
			switch val {
			case "true":
				dryRun = true
			case "false":
				dryRun = false
			default:
				return false, "", errLogicalBackupInvalidInput
			}
		case "strategy":
			switch logicalbackup.ConflictStrategy(val) {
			case logicalbackup.ConflictSkip, logicalbackup.ConflictOverwrite, logicalbackup.ConflictMergeLatest:
				strategy = logicalbackup.ConflictStrategy(val)
			default:
				return false, "", errLogicalBackupInvalidInput
			}
		default:
			return false, "", errLogicalBackupInvalidInput
		}
	}

	return dryRun, strategy, nil
}

type logicalBackupStreamWriter struct {
	w           http.ResponseWriter
	contentType string
	disposition string
	wroteHeader bool
}

func (sw *logicalBackupStreamWriter) Write(p []byte) (int, error) {
	if !sw.wroteHeader {
		sw.wroteHeader = true
		h := sw.w.Header()
		h.Set("Content-Type", sw.contentType)
		h.Set("Content-Disposition", sw.disposition)
		h.Set("Cache-Control", "no-store")
		h.Set("Pragma", "no-cache")
		h.Set(adminLogicalBackupVersionHdr, logicalbackup.FormatVersion)
		sw.w.WriteHeader(http.StatusOK)
	}
	return sw.w.Write(p)
}

type boundedLogicalBackupBody struct {
	limited  io.Reader
	limit    int64
	read     int64
	exceeded bool
}

func newBoundedLogicalBackupBody(body io.Reader, limit int64) *boundedLogicalBackupBody {
	if body == nil {
		body = http.NoBody
	}
	return &boundedLogicalBackupBody{
		limited: io.LimitReader(body, limit+1),
		limit:   limit,
	}
}

func (b *boundedLogicalBackupBody) Read(p []byte) (int, error) {
	n, err := b.limited.Read(p)
	b.read += int64(n)
	if b.read > b.limit {
		b.exceeded = true
		return 0, errLogicalBackupPayloadLarge
	}
	return n, err
}

var adminLogicalBackupErrorRules = []domainErrorRule{
	errorRule(http.StatusUnsupportedMediaType, "unsupported_media_type", "Use application/json for logical backup export options.", errLogicalBackupMediaType),
	errorRule(http.StatusRequestEntityTooLarge, "payload_too_large", "The logical backup payload exceeds the maximum allowed size.", errLogicalBackupPayloadLarge, logicalbackup.ErrLimitExceeded),
	errorRule(http.StatusBadRequest, "secrets_require_encryption", "Exporting secrets or credentials requires an age passphrase.", logicalbackup.ErrSecretsRequireEncryption),
	errorRule(http.StatusBadRequest, "decryption_required", "This logical backup bundle is encrypted and requires X-Goby-Backup-Passphrase.", logicalbackup.ErrDecryptionRequired),
	errorRule(http.StatusBadRequest, "decryption_failed", "Failed to decrypt the logical backup bundle with the provided passphrase.", logicalbackup.ErrDecryptionFailed),
	errorRule(http.StatusBadRequest, "unsupported_format", "The logical backup bundle format version is not supported.", logicalbackup.ErrUnsupportedFormat),
	errorRule(http.StatusBadRequest, "invalid_bundle", "The logical backup bundle is invalid, incomplete, or failed integrity verification.",
		logicalbackup.ErrInvalidBundle,
		logicalbackup.ErrMissingManifest,
		logicalbackup.ErrDigestMismatch,
		logicalbackup.ErrUnsafeTarEntry,
		logicalbackup.ErrDuplicateEntry,
	),
	errorRule(http.StatusBadRequest, "invalid_input", "Check the logical backup request parameters, headers, and JSON body.", errLogicalBackupInvalidInput, logicalbackup.ErrInvalidInput),
	errorRule(http.StatusRequestTimeout, "request_timeout", "The logical backup request exceeded its time limit.", context.DeadlineExceeded),
	errorRule(http.StatusServiceUnavailable, "logical_backup_unavailable", "Logical backup storage is currently unavailable.", errLogicalBackupUnavailable),
}

func (s *Server) adminLogicalBackupError(w http.ResponseWriter, r *http.Request, err error) {
	if writeMappedError(w, r, err, adminLogicalBackupErrorRules) || isRequestCanceled(r, err) {
		return
	}
	if s != nil && s.log != nil {
		s.log.Warn("logical backup request failed", "err", err)
	}
	apiError(w, r, http.StatusInternalServerError, "logical_backup_failed", "The logical backup operation failed.")
}
