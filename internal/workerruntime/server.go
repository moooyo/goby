package workerruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/workerproto"
)

const (
	// DefaultLeaseTTL is the retention period for terminal leases and their
	// artifacts before background eviction removes them.
	DefaultLeaseTTL = 15 * time.Minute
	// DefaultMaxRequestBodyBytes caps incoming control/dispatch JSON payloads.
	// Sized above workerproto.MaxPlanJSONBytes (256 KiB) to allow max-size plans.
	DefaultMaxRequestBodyBytes int64 = 512 << 10 // 512 KiB

	maxReplayEntries = 8192
	replayWindow     = 2*workerproto.MaxClockSkew + time.Second
)

// ServerConfig configures a stateless worker HTTP Server.
type ServerConfig struct {
	WorkerID            string
	Signer              *workerproto.Signer
	Executor            JobExecutor
	Capabilities        workerproto.HardwareCapabilities
	WorkDir             string
	BasePath            string
	LeaseTTL            time.Duration
	MaxArtifactBytes    int64
	MaxRequestBodyBytes int64
	Now                 func() time.Time
	Logger              *slog.Logger
}

// HealthResponse is returned by GET /healthz for unauthenticated liveness and
// readiness probes.
type HealthResponse struct {
	Status           string `json:"status"`
	WorkerID         string `json:"worker_id"`
	ProtocolVersion  string `json:"protocol_version"`
	ActiveEncode     int    `json:"active_encode"`
	MaxEncodeSlots   int    `json:"max_encode_slots"`
	ActiveAnalysis   int    `json:"active_analysis"`
	MaxAnalysisSlots int    `json:"max_analysis_slots"`
	Draining         bool   `json:"draining"`
}

// ArtifactInfo describes a single output artifact file produced by a lease.
type ArtifactInfo struct {
	Name      string `json:"name"`
	SizeBytes int64  `json:"size_bytes"`
}

// ArtifactListResponse is returned by GET /v1/jobs/{leaseID}/artifacts.
type ArtifactListResponse struct {
	LeaseID   string         `json:"lease_id"`
	Artifacts []ArtifactInfo `json:"artifacts"`
}

type apiErrorResponse struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type leaseRecord struct {
	leaseID     string
	kind        workerproto.JobKind
	state       workerproto.JobState
	progress    float64
	errorCode   string
	updatedUnix int64
	completedAt time.Time
	artifactDir string
	cancel      context.CancelFunc
	running     bool
	deleted     bool
}

func (l *leaseRecord) status(workerID string) workerproto.JobStatusResponse {
	return workerproto.JobStatusResponse{
		LeaseID:         l.leaseID,
		WorkerID:        workerID,
		State:           l.state,
		ProgressPercent: l.progress,
		ErrorCode:       l.errorCode,
		UpdatedUnix:     l.updatedUnix,
	}
}

// Server implements the stateless remote worker HTTP API called by
// workerproto.Client, enforcing mutual HMAC-SHA256 authentication, replay
// protection, bounded encode/analysis slot limits, lease lifecycle tracking,
// and safe artifact retrieval.
type Server struct {
	workerID            string
	signer              *workerproto.Signer
	executor            JobExecutor
	capabilities        workerproto.HardwareCapabilities
	workDir             string
	basePath            string
	leaseTTL            time.Duration
	maxArtifactBytes    int64
	maxRequestBodyBytes int64
	nowFn               func() time.Time
	logger              *slog.Logger

	encodeSlots   chan struct{}
	analysisSlots chan struct{}
	activeEncode  atomic.Int64
	activeAnalys  atomic.Int64
	draining      atomic.Bool

	replayMu       sync.Mutex
	seenSignatures map[string]time.Time

	mu     sync.Mutex
	leases map[string]*leaseRecord
	wg     sync.WaitGroup
}

// NewServer validates cfg and constructs a ready-to-serve worker HTTP Server.
func NewServer(cfg ServerConfig) (*Server, error) {
	if !isValidWorkerIdentifier(cfg.WorkerID) {
		return nil, fmt.Errorf("%w: invalid worker_id", workerproto.ErrInvalidField)
	}
	if cfg.Signer == nil {
		return nil, workerproto.ErrInvalidSecret
	}
	if cfg.Executor == nil {
		return nil, errors.New("workerruntime: executor is required")
	}
	if err := cfg.Capabilities.Validate(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.WorkDir) == "" {
		return nil, errors.New("workerruntime: work_dir is required")
	}
	absWorkDir, err := filepath.Abs(cfg.WorkDir)
	if err != nil {
		return nil, fmt.Errorf("workerruntime: resolve work_dir: %w", err)
	}
	if err := os.MkdirAll(absWorkDir, 0700); err != nil {
		return nil, fmt.Errorf("workerruntime: create work_dir: %w", err)
	}

	leaseTTL := cfg.LeaseTTL
	if leaseTTL <= 0 {
		leaseTTL = DefaultLeaseTTL
	}
	maxArtifact := cfg.MaxArtifactBytes
	if maxArtifact <= 0 {
		maxArtifact = DefaultMaxArtifactBytes
	}
	maxBody := cfg.MaxRequestBodyBytes
	if maxBody <= 0 {
		maxBody = DefaultMaxRequestBodyBytes
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	basePath := strings.TrimRight(strings.TrimSpace(cfg.BasePath), "/")
	if basePath != "" && !strings.HasPrefix(basePath, "/") {
		basePath = "/" + basePath
	}

	return &Server{
		workerID:            cfg.WorkerID,
		signer:              cfg.Signer,
		executor:            cfg.Executor,
		capabilities:        cfg.Capabilities.Clone(),
		workDir:             absWorkDir,
		basePath:            basePath,
		leaseTTL:            leaseTTL,
		maxArtifactBytes:    maxArtifact,
		maxRequestBodyBytes: maxBody,
		nowFn:               nowFn,
		logger:              logger,
		encodeSlots:         make(chan struct{}, cfg.Capabilities.MaxEncodeSlots),
		analysisSlots:       make(chan struct{}, cfg.Capabilities.MaxAnalysisSlots),
		seenSignatures:      make(map[string]time.Time),
		leases:              make(map[string]*leaseRecord),
	}, nil
}

func (s *Server) now() time.Time {
	return s.nowFn().UTC()
}

// WorkerID returns this worker's configured identifier.
func (s *Server) WorkerID() string {
	return s.workerID
}

// Capabilities returns a defensive copy of this worker's capabilities.
func (s *Server) Capabilities() workerproto.HardwareCapabilities {
	return s.capabilities.Clone()
}

// ActiveSlots returns the current number of active encode and analysis jobs.
func (s *Server) ActiveSlots() (encodeActive, analysisActive int) {
	return int(s.activeEncode.Load()), int(s.activeAnalys.Load())
}

// SetDraining toggles draining mode. While draining, new job submissions are
// rejected with HTTP 503 and /healthz reports draining=true.
func (s *Server) SetDraining(draining bool) {
	s.draining.Store(draining)
}

// IsDraining reports whether the worker is currently draining.
func (s *Server) IsDraining() bool {
	return s.draining.Load()
}

// Drain enters draining mode and waits for all in-flight jobs to complete until
// ctx expires. If ctx expires with jobs still running, it cancels all remaining
// in-flight job contexts and returns ctx.Err().
func (s *Server) Drain(ctx context.Context) error {
	s.SetDraining(true)
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		s.cancelAllActive()
		return ctx.Err()
	}
}

func (s *Server) cancelAllActive() {
	s.mu.Lock()
	var cancels []context.CancelFunc
	for _, rec := range s.leases {
		if rec.running && rec.cancel != nil {
			cancels = append(cancels, rec.cancel)
		}
	}
	s.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// StartCleanupLoop periodically evicts expired terminal leases and deletes
// their artifact directories until ctx is canceled.
func (s *Server) StartCleanupLoop(ctx context.Context) {
	interval := s.leaseTTL / 4
	if interval < time.Second {
		interval = time.Second
	}
	if interval > time.Minute {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.EvictExpiredLeases()
		}
	}
}

// EvictExpiredLeases deletes terminal leases whose completion timestamp is
// older than LeaseTTL and removes their artifact directories from disk.
func (s *Server) EvictExpiredLeases() int {
	now := s.now()
	var dirsToRemove []string

	s.mu.Lock()
	for id, rec := range s.leases {
		if rec.running || !rec.state.Terminal() || rec.completedAt.IsZero() {
			continue
		}
		if now.Sub(rec.completedAt) >= s.leaseTTL {
			dirsToRemove = append(dirsToRemove, rec.artifactDir)
			delete(s.leases, id)
		}
	}
	s.mu.Unlock()

	for _, dir := range dirsToRemove {
		if dir != "" {
			_ = os.RemoveAll(dir)
		}
	}
	return len(dirsToRemove)
}

// CleanupAllLeases cancels any remaining active jobs, waits for them to exit,
// and removes all lease artifact directories created by this Server.
func (s *Server) CleanupAllLeases() {
	s.SetDraining(true)
	s.cancelAllActive()
	s.wg.Wait()

	s.mu.Lock()
	dirs := make([]string, 0, len(s.leases))
	for id, rec := range s.leases {
		if rec.artifactDir != "" {
			dirs = append(dirs, rec.artifactDir)
		}
		delete(s.leases, id)
	}
	s.mu.Unlock()

	for _, dir := range dirs {
		_ = os.RemoveAll(dir)
	}
}

// ServeHTTP dispatches all worker HTTP requests directly without ServeMux path
// rewriting so path-traversal attempts receive explicit 400 rejections instead
// of HTTP 301 redirects.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if s.basePath != "" {
		if strings.HasPrefix(path, s.basePath+"/") || path == s.basePath {
			path = strings.TrimPrefix(path, s.basePath)
			if path == "" {
				path = "/"
			}
		}
	}

	if path == "/healthz" {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Use GET for /healthz.")
			return
		}
		s.handleHealthz(w, r)
		return
	}

	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		writeJSONError(w, http.StatusBadRequest, "invalid_query", "Worker endpoints do not accept query parameters.")
		return
	}

	body, ok := s.authenticate(w, r)
	if !ok {
		return
	}

	if path == workerproto.PathJobs {
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Use POST to submit a job.")
			return
		}
		s.handleSubmitJob(w, r, body)
		return
	}

	prefix := workerproto.PathJobs + "/"
	if !strings.HasPrefix(path, prefix) {
		writeJSONError(w, http.StatusNotFound, "not_found", "Endpoint not found.")
		return
	}

	rest := strings.TrimPrefix(path, prefix)
	leaseID, tail, hasSlash := strings.Cut(rest, "/")
	if !isValidWorkerIdentifier(leaseID) {
		writeJSONError(w, http.StatusBadRequest, "invalid_lease_id", "Supply a valid lease identifier.")
		return
	}

	if !hasSlash {
		switch r.Method {
		case http.MethodGet:
			s.handleGetJob(w, leaseID)
		case http.MethodDelete:
			if len(body) > 0 {
				writeJSONError(w, http.StatusBadRequest, "invalid_body", "DELETE requests must not include a body.")
				return
			}
			s.handleDeleteJob(w, leaseID)
		default:
			writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed for lease resource.")
		}
		return
	}

	if tail == "cancel" {
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Use POST to cancel a lease.")
			return
		}
		s.handleCancelJob(w, leaseID)
		return
	}

	if tail == "artifacts" {
		if r.Method != http.MethodGet {
			writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Use GET to list lease artifacts.")
			return
		}
		s.handleListArtifacts(w, leaseID)
		return
	}

	if strings.HasPrefix(tail, "artifacts/") {
		if r.Method != http.MethodGet {
			writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Use GET to download a lease artifact.")
			return
		}
		artifactName := strings.TrimPrefix(tail, "artifacts/")
		s.handleDownloadArtifact(w, r, leaseID, artifactName)
		return
	}

	writeJSONError(w, http.StatusNotFound, "not_found", "Endpoint not found.")
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	encActive, anaActive := s.ActiveSlots()
	draining := s.IsDraining()
	status := "ok"
	code := http.StatusOK
	if draining {
		status = "draining"
		code = http.StatusServiceUnavailable
	}
	resp := HealthResponse{
		Status:           status,
		WorkerID:         s.workerID,
		ProtocolVersion:  workerproto.ProtocolVersion,
		ActiveEncode:     encActive,
		MaxEncodeSlots:   s.capabilities.MaxEncodeSlots,
		ActiveAnalysis:   anaActive,
		MaxAnalysisSlots: s.capabilities.MaxAnalysisSlots,
		Draining:         draining,
	}
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodHead {
		w.WriteHeader(code)
		return
	}
	writeJSON(w, code, resp)
}

func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, status, code, msg := s.readBoundedBody(w, r)
	if status != 0 {
		writeJSONError(w, status, code, msg)
		return nil, false
	}

	now := s.now()
	authWorkerID, err := s.signer.VerifyRequest(r.Method, r.URL.EscapedPath(), r.Header, body, now)
	if err != nil {
		writeJSONError(w, http.StatusUnauthorized, "invalid_worker_signature", "Worker request signature is missing, invalid, or expired.")
		return nil, false
	}
	if authWorkerID != s.workerID {
		writeJSONError(w, http.StatusForbidden, "worker_id_mismatch", "Authenticated worker identifier does not match this worker.")
		return nil, false
	}

	// Enforce single-use replay rejection on all state-mutating requests.
	// Read-only GET requests still obey strict HMAC verification and the
	// ±MaxClockSkew window, allowing sub-second status polling within the
	// 1-second Unix timestamp granularity of X-Goby-Worker-Timestamp.
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		sigKey := strings.ToLower(r.Header.Get(workerproto.HeaderSignature))
		if !s.recordUniqueSignature(sigKey, now) {
			writeJSONError(w, http.StatusUnauthorized, "replayed_worker_signature", "Worker request signature has already been used.")
			return nil, false
		}
	}
	return body, true
}

func (s *Server) recordUniqueSignature(sigKey string, now time.Time) bool {
	s.replayMu.Lock()
	defer s.replayMu.Unlock()

	if s.seenSignatures == nil {
		s.seenSignatures = make(map[string]time.Time)
	}
	if exp, exists := s.seenSignatures[sigKey]; exists {
		if !now.After(exp) {
			return false
		}
		delete(s.seenSignatures, sigKey)
	}
	if len(s.seenSignatures) >= maxReplayEntries {
		for k, exp := range s.seenSignatures {
			if now.After(exp) {
				delete(s.seenSignatures, k)
			}
		}
	}
	if len(s.seenSignatures) >= maxReplayEntries {
		var oldestKey string
		var oldestExp time.Time
		first := true
		for k, exp := range s.seenSignatures {
			if first || exp.Before(oldestExp) {
				oldestKey = k
				oldestExp = exp
				first = false
			}
		}
		if !first {
			delete(s.seenSignatures, oldestKey)
		}
	}
	s.seenSignatures[sigKey] = now.Add(replayWindow)
	return true
}

func (s *Server) readBoundedBody(w http.ResponseWriter, r *http.Request) ([]byte, int, string, string) {
	if r.Body == nil {
		return nil, 0, "", ""
	}
	limited := http.MaxBytesReader(w, r.Body, s.maxRequestBodyBytes)
	body, err := io.ReadAll(limited)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, http.StatusRequestEntityTooLarge, "payload_too_large", "Request body exceeds maximum allowed size."
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, http.StatusRequestTimeout, "request_timeout", "Request body read timed out."
		}
		return nil, http.StatusBadRequest, "invalid_body", "Request body could not be read."
	}
	return body, 0, "", ""
}

func (s *Server) handleSubmitJob(w http.ResponseWriter, r *http.Request, body []byte) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeJSONError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Use application/json for job submission.")
		return
	}

	var req workerproto.JobDispatchRequest
	if !decodeStrictJSON(body, &req) {
		writeJSONError(w, http.StatusBadRequest, "invalid_json", "Request must contain a single valid JSON object.")
		return
	}
	if err := req.Validate(); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "Job dispatch payload failed validation.")
		return
	}
	if s.IsDraining() {
		w.Header().Set("Retry-After", "5")
		writeJSONError(w, http.StatusServiceUnavailable, "worker_draining", "Worker is draining and not accepting new jobs.")
		return
	}
	if req.RequiredBackend != "" && !s.capabilities.HasBackend(req.RequiredBackend) {
		writeJSONError(w, http.StatusUnprocessableEntity, "unsupported_backend", "Worker does not support the required hardware backend.")
		return
	}
	if req.RequiredEncoder != "" && !s.capabilities.HasEncoder(req.RequiredEncoder) {
		writeJSONError(w, http.StatusUnprocessableEntity, "unsupported_encoder", "Worker does not support the required encoder.")
		return
	}

	now := s.now()
	if req.DeadlineUnix > 0 && time.Unix(req.DeadlineUnix, 0).UTC().Before(now) {
		writeJSONError(w, http.StatusBadRequest, "deadline_expired", "Job deadline is already in the past.")
		return
	}

	if !s.tryAcquireSlot(req.Kind) {
		w.Header().Set("Retry-After", "1")
		writeJSONError(w, http.StatusTooManyRequests, "slots_saturated", "Worker has no free capacity for the requested job kind.")
		return
	}

	artifactDir := s.leaseArtifactDir(req.LeaseID)
	s.mu.Lock()
	if _, exists := s.leases[req.LeaseID]; exists {
		s.mu.Unlock()
		s.releaseSlot(req.Kind)
		writeJSONError(w, http.StatusConflict, "lease_already_exists", "A job with this lease_id already exists.")
		return
	}
	if err := os.MkdirAll(artifactDir, 0700); err != nil {
		s.mu.Unlock()
		s.releaseSlot(req.Kind)
		writeJSONError(w, http.StatusInternalServerError, "workdir_unavailable", "Could not prepare lease artifact directory.")
		return
	}

	var jobCtx context.Context
	var cancel context.CancelFunc
	if req.DeadlineUnix > 0 {
		jobCtx, cancel = context.WithDeadline(context.Background(), time.Unix(req.DeadlineUnix, 0).UTC())
	} else {
		jobCtx, cancel = context.WithCancel(context.Background())
	}

	rec := &leaseRecord{
		leaseID:     req.LeaseID,
		kind:        req.Kind,
		state:       workerproto.JobStateQueued,
		progress:    0,
		updatedUnix: now.Unix(),
		artifactDir: artifactDir,
		cancel:      cancel,
		running:     true,
	}
	s.leases[req.LeaseID] = rec
	initialStatus := rec.status(s.workerID)
	s.wg.Add(1)
	s.mu.Unlock()

	go s.runLease(jobCtx, rec, req)

	writeJSON(w, http.StatusAccepted, initialStatus)
}

func (s *Server) runLease(jobCtx context.Context, rec *leaseRecord, req workerproto.JobDispatchRequest) {
	defer s.wg.Done()
	defer s.releaseSlot(req.Kind)
	defer func() {
		if rec.cancel != nil {
			rec.cancel()
		}
	}()

	var execErr error
	var panicked bool

	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()

		s.mu.Lock()
		if rec.deleted || rec.state == workerproto.JobStateCanceled {
			s.mu.Unlock()
			execErr = context.Canceled
			return
		}
		rec.state = workerproto.JobStateRunning
		rec.updatedUnix = s.now().Unix()
		s.mu.Unlock()

		progressFn := func(pct float64) {
			if math.IsNaN(pct) || math.IsInf(pct, 0) {
				return
			}
			if pct < 0 {
				pct = 0
			}
			if pct > 100 {
				pct = 100
			}
			s.mu.Lock()
			if !rec.state.Terminal() {
				rec.progress = pct
				rec.updatedUnix = s.now().Unix()
			}
			s.mu.Unlock()
		}

		execErr = s.executor.Execute(jobCtx, req, rec.artifactDir, progressFn)
	}()

	now := s.now()
	var removeDir string

	s.mu.Lock()
	rec.running = false
	rec.completedAt = now
	rec.updatedUnix = now.Unix()
	if rec.deleted {
		removeDir = rec.artifactDir
	} else if panicked {
		rec.state = workerproto.JobStateFailed
		rec.errorCode = "internal_panic"
	} else if rec.state == workerproto.JobStateCanceled || errors.Is(execErr, context.Canceled) || errors.Is(jobCtx.Err(), context.Canceled) {
		rec.state = workerproto.JobStateCanceled
		rec.errorCode = ""
	} else if execErr != nil {
		rec.state = workerproto.JobStateFailed
		rec.errorCode = classifyErrorCode(execErr)
	} else {
		rec.state = workerproto.JobStateCompleted
		rec.progress = 100
		rec.errorCode = ""
	}
	s.mu.Unlock()

	if removeDir != "" {
		_ = os.RemoveAll(removeDir)
	}
}

func (s *Server) handleGetJob(w http.ResponseWriter, leaseID string) {
	s.mu.Lock()
	rec, ok := s.leases[leaseID]
	if !ok {
		s.mu.Unlock()
		writeJSONError(w, http.StatusNotFound, "lease_not_found", "Lease not found.")
		return
	}
	status := rec.status(s.workerID)
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, status)
}

func (s *Server) handleCancelJob(w http.ResponseWriter, leaseID string) {
	var cancel context.CancelFunc

	s.mu.Lock()
	rec, ok := s.leases[leaseID]
	if !ok {
		s.mu.Unlock()
		writeJSONError(w, http.StatusNotFound, "lease_not_found", "Lease not found.")
		return
	}
	if !rec.state.Terminal() {
		rec.state = workerproto.JobStateCanceled
		rec.updatedUnix = s.now().Unix()
		cancel = rec.cancel
	}
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleDeleteJob(w http.ResponseWriter, leaseID string) {
	var (
		cancel    context.CancelFunc
		removeDir string
	)

	s.mu.Lock()
	rec, ok := s.leases[leaseID]
	if !ok {
		s.mu.Unlock()
		writeJSONError(w, http.StatusNotFound, "lease_not_found", "Lease not found.")
		return
	}
	delete(s.leases, leaseID)
	rec.deleted = true
	if !rec.state.Terminal() {
		rec.state = workerproto.JobStateCanceled
		rec.updatedUnix = s.now().Unix()
	}
	cancel = rec.cancel
	if !rec.running {
		removeDir = rec.artifactDir
	}
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if removeDir != "" {
		_ = os.RemoveAll(removeDir)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListArtifacts(w http.ResponseWriter, leaseID string) {
	s.mu.Lock()
	rec, ok := s.leases[leaseID]
	if !ok {
		s.mu.Unlock()
		writeJSONError(w, http.StatusNotFound, "lease_not_found", "Lease not found.")
		return
	}
	artifactDir := rec.artifactDir
	s.mu.Unlock()

	entries, err := os.ReadDir(artifactDir)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "artifacts_unavailable", "Lease artifacts are not available.")
		return
	}

	root, err := os.OpenRoot(artifactDir)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "artifacts_unavailable", "Could not open lease artifact directory.")
		return
	}
	defer root.Close()

	artifacts := make([]ArtifactInfo, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if err := ValidateArtifactName(name); err != nil {
			continue
		}
		info, err := root.Lstat(name)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		artifacts = append(artifacts, ArtifactInfo{
			Name:      name,
			SizeBytes: info.Size(),
		})
	}
	sort.Slice(artifacts, func(i, j int) bool {
		return artifacts[i].Name < artifacts[j].Name
	})

	writeJSON(w, http.StatusOK, ArtifactListResponse{
		LeaseID:   leaseID,
		Artifacts: artifacts,
	})
}

func (s *Server) handleDownloadArtifact(w http.ResponseWriter, r *http.Request, leaseID, artifactName string) {
	// Reject any encoded separator or traversal attempt in the raw URL as well
	// as the decoded artifact filename.
	if err := ValidateArtifactName(artifactName); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_artifact_name", "Artifact filename is invalid.")
		return
	}
	rawPathLower := strings.ToLower(r.URL.EscapedPath())
	if strings.Contains(rawPathLower, "%2f") || strings.Contains(rawPathLower, "%5c") || strings.Contains(rawPathLower, "%2e") {
		writeJSONError(w, http.StatusBadRequest, "invalid_artifact_name", "Artifact filename contains disallowed encoding.")
		return
	}

	s.mu.Lock()
	rec, ok := s.leases[leaseID]
	if !ok {
		s.mu.Unlock()
		writeJSONError(w, http.StatusNotFound, "lease_not_found", "Lease not found.")
		return
	}
	artifactDir := rec.artifactDir
	s.mu.Unlock()

	root, err := os.OpenRoot(artifactDir)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "artifact_not_found", "Lease artifact directory not found.")
		return
	}
	defer root.Close()

	linfo, err := root.Lstat(artifactName)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "artifact_not_found", "Artifact not found.")
		return
	}
	if !linfo.Mode().IsRegular() {
		writeJSONError(w, http.StatusForbidden, "invalid_artifact", "Artifact is not a regular file.")
		return
	}
	if linfo.Size() > s.maxArtifactBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "artifact_too_large", "Artifact exceeds configured download size cap.")
		return
	}

	f, err := root.Open(artifactName)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "artifact_not_found", "Artifact could not be opened.")
		return
	}
	defer f.Close()

	finfo, err := f.Stat()
	if err != nil || !finfo.Mode().IsRegular() {
		writeJSONError(w, http.StatusForbidden, "invalid_artifact", "Artifact is not a regular file.")
		return
	}
	if finfo.Size() > s.maxArtifactBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "artifact_too_large", "Artifact exceeds configured download size cap.")
		return
	}

	w.Header().Set("Content-Type", artifactContentType(artifactName))
	w.Header().Set("Content-Length", strconv.FormatInt(finfo.Size(), 10))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.CopyN(w, f, finfo.Size())
}

func (s *Server) tryAcquireSlot(kind workerproto.JobKind) bool {
	switch kind {
	case workerproto.JobKindTranscode:
		if cap(s.encodeSlots) == 0 {
			return false
		}
		select {
		case s.encodeSlots <- struct{}{}:
			s.activeEncode.Add(1)
			return true
		default:
			return false
		}
	case workerproto.JobKindAnalysis:
		if cap(s.analysisSlots) == 0 {
			return false
		}
		select {
		case s.analysisSlots <- struct{}{}:
			s.activeAnalys.Add(1)
			return true
		default:
			return false
		}
	default:
		return false
	}
}

func (s *Server) releaseSlot(kind workerproto.JobKind) {
	switch kind {
	case workerproto.JobKindTranscode:
		select {
		case <-s.encodeSlots:
			s.activeEncode.Add(-1)
		default:
		}
	case workerproto.JobKindAnalysis:
		select {
		case <-s.analysisSlots:
			s.activeAnalys.Add(-1)
		default:
		}
	}
}

// leaseArtifactDir derives a collision-free, OS-safe directory name inside
// WorkDir from leaseID so arbitrary wire identifiers (including ':' or '.')
// can never traverse out of WorkDir.
func (s *Server) leaseArtifactDir(leaseID string) string {
	sum := sha256.Sum256([]byte(leaseID))
	dirName := "lease-" + hex.EncodeToString(sum[:16])
	return filepath.Join(s.workDir, dirName)
}

func classifyErrorCode(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, ErrInvalidPlan):
		return "invalid_plan"
	case errors.Is(err, ErrInvalidSourceURL):
		return "invalid_source_url"
	case errors.Is(err, ErrSourceTooLarge):
		return "source_too_large"
	case errors.Is(err, ErrSourceFetchFailed):
		return "source_fetch_failed"
	case errors.Is(err, ErrInvalidArtifactName):
		return "invalid_artifact_name"
	case errors.Is(err, ErrArtifactTooLarge):
		return "artifact_too_large"
	case errors.Is(err, ErrExecutionFailed):
		return "execution_failed"
	default:
		return "job_failed"
	}
}

func artifactContentType(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".json":
		return "application/json"
	case ".mp4", ".m4s", ".fmp4":
		return "video/mp4"
	case ".mkv":
		return "video/x-matroska"
	case ".ts":
		return "video/mp2t"
	case ".webm":
		return "video/webm"
	case ".m3u8":
		return "application/vnd.apple.mpegurl"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".webp":
		return "image/webp"
	default:
		return "application/octet-stream"
	}
}

func isValidWorkerIdentifier(value string) bool {
	if value == "" || len(value) > workerproto.MaxIDLength {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		ok := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == ':'
		if !ok {
			return false
		}
	}
	return true
}

func decodeStrictJSON(body []byte, dst any) bool {
	if len(body) == 0 {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(dst); err != nil {
		return false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, `{"code":"encode_error","message":"failed to encode JSON"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func writeJSONError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, apiErrorResponse{
		Code:    code,
		Message: msg,
	})
}
