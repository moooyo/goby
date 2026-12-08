package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/workerproto"
)

const (
	maxWorkerRequestBodyBytes int64 = 64 << 10 // 64 KiB
	maxWorkerReplayEntries          = 8192
	workerReplayWindow              = 2*workerproto.MaxClockSkew + time.Second
)

var errReplayedWorkerRequest = errors.New("remote worker request signature replayed")

type remoteWorkerRuntime struct {
	registry     *workerproto.Registry
	signer       *workerproto.Signer
	heartbeatTTL time.Duration
	nowFn        func() time.Time

	replayMu       sync.Mutex
	seenSignatures map[string]time.Time
}

func newRemoteWorkerRuntime(secret string) (*remoteWorkerRuntime, error) {
	return newRemoteWorkerRuntimeWithOptions(secret, workerproto.DefaultHeartbeatTTL, nil)
}

func newRemoteWorkerRuntimeWithOptions(secret string, heartbeatTTL time.Duration, nowFn func() time.Time) (*remoteWorkerRuntime, error) {
	if secret == "" {
		return nil, nil
	}
	signer, err := workerproto.NewSigner([]byte(secret))
	if err != nil {
		return nil, err
	}
	if heartbeatTTL <= 0 {
		heartbeatTTL = workerproto.DefaultHeartbeatTTL
	}
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	registry := workerproto.NewRegistry(workerproto.RegistryOptions{
		HeartbeatTTL: heartbeatTTL,
		Now:          nowFn,
	})
	return &remoteWorkerRuntime{
		registry:       registry,
		signer:         signer,
		heartbeatTTL:   heartbeatTTL,
		nowFn:          nowFn,
		seenSignatures: make(map[string]time.Time),
	}, nil
}

func (rw *remoteWorkerRuntime) currentTime() time.Time {
	if rw != nil && rw.nowFn != nil {
		return rw.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (rw *remoteWorkerRuntime) ttlSeconds() int {
	ttl := workerproto.DefaultHeartbeatTTL
	if rw != nil && rw.heartbeatTTL > 0 {
		ttl = rw.heartbeatTTL
	}
	return int(ttl / time.Second)
}

func (rw *remoteWorkerRuntime) authenticateRequest(method, path string, headers http.Header, body []byte) (string, error) {
	now := rw.currentTime()
	workerID, err := rw.signer.VerifyRequest(method, path, headers, body, now)
	if err != nil {
		return "", err
	}
	sigKey := strings.ToLower(headers.Get(workerproto.HeaderSignature))
	if !rw.recordUniqueSignature(sigKey, now) {
		return "", errReplayedWorkerRequest
	}
	return workerID, nil
}

func (rw *remoteWorkerRuntime) recordUniqueSignature(sigKey string, now time.Time) bool {
	rw.replayMu.Lock()
	defer rw.replayMu.Unlock()

	if rw.seenSignatures == nil {
		rw.seenSignatures = make(map[string]time.Time)
	}
	if exp, exists := rw.seenSignatures[sigKey]; exists {
		if !now.After(exp) {
			return false
		}
		delete(rw.seenSignatures, sigKey)
	}
	if len(rw.seenSignatures) >= maxWorkerReplayEntries {
		for k, exp := range rw.seenSignatures {
			if now.After(exp) {
				delete(rw.seenSignatures, k)
			}
		}
	}
	if len(rw.seenSignatures) >= maxWorkerReplayEntries {
		var oldestKey string
		var oldestExp time.Time
		first := true
		for k, exp := range rw.seenSignatures {
			if first || exp.Before(oldestExp) {
				oldestKey = k
				oldestExp = exp
				first = false
			}
		}
		if !first {
			delete(rw.seenSignatures, oldestKey)
		}
	}
	rw.seenSignatures[sigKey] = now.Add(workerReplayWindow)
	return true
}

func (s *Server) registerRemoteWorkerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/workers/register", s.workerRegister)
	mux.HandleFunc("POST /api/v1/workers/heartbeat", s.workerHeartbeat)
	mux.HandleFunc("DELETE /api/v1/workers/{workerId}", s.workerUnregister)

	mux.HandleFunc("GET /admin/v1/workers", observabilityNoCache(s.requireAdmin(s.adminListRemoteWorkers)))
	mux.HandleFunc("DELETE /admin/v1/workers/{workerId}", observabilityNoCache(s.requireAdmin(s.adminDeleteRemoteWorker)))
}

type workerControlAck struct {
	WorkerID            string `json:"worker_id"`
	Status              string `json:"status"`
	HeartbeatTTLSeconds int    `json:"heartbeat_ttl_seconds"`
}

func (s *Server) workerRegister(w http.ResponseWriter, r *http.Request) {
	authWorkerID, body, ok := s.authenticateWorkerRequest(w, r)
	if !ok {
		return
	}
	if !requireWorkerJSONContentType(w, r) {
		return
	}
	var reg workerproto.WorkerRegistration
	if !decodeStrictWorkerJSON(body, &reg) {
		apiError(w, r, http.StatusBadRequest, "invalid_json", "The request must contain a single valid JSON object.")
		return
	}
	if reg.WorkerID != "" && reg.WorkerID != authWorkerID {
		apiError(w, r, http.StatusForbidden, "worker_id_mismatch", "Authenticated worker identifier does not match payload worker_id.")
		return
	}
	if err := reg.Validate(); err != nil {
		apiError(w, r, http.StatusBadRequest, "invalid_registration", "Supply a valid worker registration payload.")
		return
	}
	if err := s.remoteWorkers.registry.Register(reg); err != nil {
		apiError(w, r, http.StatusBadRequest, "invalid_registration", "The worker registration could not be accepted.")
		return
	}
	jsonResponse(w, http.StatusOK, workerControlAck{
		WorkerID:            reg.WorkerID,
		Status:              "registered",
		HeartbeatTTLSeconds: s.remoteWorkers.ttlSeconds(),
	})
}

func (s *Server) workerHeartbeat(w http.ResponseWriter, r *http.Request) {
	authWorkerID, body, ok := s.authenticateWorkerRequest(w, r)
	if !ok {
		return
	}
	if !requireWorkerJSONContentType(w, r) {
		return
	}
	var hb workerproto.WorkerHeartbeat
	if !decodeStrictWorkerJSON(body, &hb) {
		apiError(w, r, http.StatusBadRequest, "invalid_json", "The request must contain a single valid JSON object.")
		return
	}
	if hb.WorkerID != "" && hb.WorkerID != authWorkerID {
		apiError(w, r, http.StatusForbidden, "worker_id_mismatch", "Authenticated worker identifier does not match payload worker_id.")
		return
	}
	if err := hb.Validate(); err != nil {
		apiError(w, r, http.StatusBadRequest, "invalid_heartbeat", "Supply a valid worker heartbeat payload.")
		return
	}
	if err := s.remoteWorkers.registry.Heartbeat(hb); err != nil {
		if errors.Is(err, workerproto.ErrWorkerNotFound) {
			apiError(w, r, http.StatusNotFound, "worker_not_found", "Worker is not registered.")
			return
		}
		apiError(w, r, http.StatusBadRequest, "invalid_heartbeat", "The worker heartbeat could not be accepted.")
		return
	}
	jsonResponse(w, http.StatusOK, workerControlAck{
		WorkerID:            hb.WorkerID,
		Status:              "ok",
		HeartbeatTTLSeconds: s.remoteWorkers.ttlSeconds(),
	})
}

func (s *Server) workerUnregister(w http.ResponseWriter, r *http.Request) {
	authWorkerID, body, ok := s.authenticateWorkerRequest(w, r)
	if !ok {
		return
	}
	if len(body) > 0 {
		apiError(w, r, http.StatusBadRequest, "invalid_body", "Worker unregister requests must not include a request body.")
		return
	}
	pathWorkerID := r.PathValue("workerId")
	if pathWorkerID == "" {
		apiError(w, r, http.StatusBadRequest, "invalid_worker_id", "Worker identifier path parameter is required.")
		return
	}
	if pathWorkerID != authWorkerID {
		apiError(w, r, http.StatusForbidden, "worker_id_mismatch", "Authenticated worker identifier does not match path workerId.")
		return
	}
	s.remoteWorkers.registry.Unregister(pathWorkerID)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) authenticateWorkerRequest(w http.ResponseWriter, r *http.Request) (string, []byte, bool) {
	if s.remoteWorkers == nil || s.remoteWorkers.signer == nil || s.remoteWorkers.registry == nil {
		apiError(w, r, http.StatusServiceUnavailable, "remote_workers_disabled", "Remote workers are not enabled on this server.")
		return "", nil, false
	}
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		apiError(w, r, http.StatusBadRequest, "invalid_query", "Worker control endpoints do not accept query parameters.")
		return "", nil, false
	}
	body, status, code, msg := readBoundedWorkerBody(w, r)
	if status != 0 {
		apiError(w, r, status, code, msg)
		return "", nil, false
	}
	workerID, err := s.remoteWorkers.authenticateRequest(r.Method, r.URL.EscapedPath(), r.Header, body)
	if err != nil {
		if errors.Is(err, errReplayedWorkerRequest) {
			apiError(w, r, http.StatusUnauthorized, "replayed_worker_signature", "Worker request signature has already been used.")
			return "", nil, false
		}
		apiError(w, r, http.StatusUnauthorized, "invalid_worker_signature", "Worker request signature is missing, invalid, or expired.")
		return "", nil, false
	}
	return workerID, body, true
}

func readBoundedWorkerBody(w http.ResponseWriter, r *http.Request) ([]byte, int, string, string) {
	if r.Body == nil {
		return nil, 0, "", ""
	}
	limited := http.MaxBytesReader(w, r.Body, maxWorkerRequestBodyBytes)
	body, err := io.ReadAll(limited)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, http.StatusRequestEntityTooLarge, "payload_too_large", "Worker request body exceeds the 64 KiB limit."
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, http.StatusRequestTimeout, "request_timeout", "The request body was not received within its time limit."
		}
		return nil, http.StatusBadRequest, "invalid_body", "The request body could not be read."
	}
	return body, 0, "", ""
}

func requireWorkerJSONContentType(w http.ResponseWriter, r *http.Request) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		apiError(w, r, http.StatusUnsupportedMediaType, "unsupported_media_type", "Use application/json for this request.")
		return false
	}
	return true
}

func decodeStrictWorkerJSON(body []byte, dst any) bool {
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

type adminRemoteWorkerInfo struct {
	WorkerID         string    `json:"WorkerId"`
	BaseURL          string    `json:"BaseUrl"`
	Backends         []string  `json:"Backends"`
	Encoders         []string  `json:"Encoders"`
	Decoders         []string  `json:"Decoders"`
	MaxEncodeSlots   int       `json:"MaxEncodeSlots"`
	MaxAnalysisSlots int       `json:"MaxAnalysisSlots"`
	ActiveEncode     int       `json:"ActiveEncode"`
	ActiveAnalysis   int       `json:"ActiveAnalysis"`
	ReservedEncode   int       `json:"ReservedEncode"`
	ReservedAnalysis int       `json:"ReservedAnalysis"`
	LoadAverage      float64   `json:"LoadAverage"`
	Healthy          bool      `json:"Healthy"`
	FFmpegSHA256     string    `json:"FFmpegSha256,omitempty"`
	RegisteredAt     time.Time `json:"RegisteredAt"`
	LastHeartbeatAt  time.Time `json:"LastHeartbeatAt"`
}

type adminRemoteWorkersResponse struct {
	Enabled bool                    `json:"Enabled"`
	Workers []adminRemoteWorkerInfo `json:"Workers"`
}

func (s *Server) adminListRemoteWorkers(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		apiError(w, r, http.StatusBadRequest, "invalid_query", "Workers endpoint does not accept query parameters.")
		return
	}
	principal := observabilityPrincipal(r)
	if err := s.checkObservabilityAdministrator(r.Context(), principal, identity.AdministratorNative); err != nil {
		s.observabilityError(w, r, err, true)
		return
	}
	s.writeAdminRemoteWorkers(w)
}

func (s *Server) writeAdminRemoteWorkers(w http.ResponseWriter) {
	jsonResponse(w, http.StatusOK, s.adminRemoteWorkersSnapshot())
}

func (s *Server) adminRemoteWorkersSnapshot() adminRemoteWorkersResponse {
	if s == nil || s.remoteWorkers == nil || s.remoteWorkers.registry == nil {
		return adminRemoteWorkersResponse{
			Enabled: false,
			Workers: make([]adminRemoteWorkerInfo, 0),
		}
	}
	s.remoteWorkers.registry.PruneExpired()
	snaps := s.remoteWorkers.registry.Snapshot()
	workers := make([]adminRemoteWorkerInfo, 0, len(snaps))
	for _, snap := range snaps {
		workers = append(workers, toAdminRemoteWorkerInfo(snap))
	}
	return adminRemoteWorkersResponse{
		Enabled: true,
		Workers: workers,
	}
}

func toAdminRemoteWorkerInfo(snap workerproto.WorkerSnapshot) adminRemoteWorkerInfo {
	backends := make([]string, len(snap.Capabilities.Backends))
	copy(backends, snap.Capabilities.Backends)
	encoders := make([]string, len(snap.Capabilities.Encoders))
	copy(encoders, snap.Capabilities.Encoders)
	decoders := make([]string, len(snap.Capabilities.Decoders))
	copy(decoders, snap.Capabilities.Decoders)

	return adminRemoteWorkerInfo{
		WorkerID:         snap.WorkerID,
		BaseURL:          redactWorkerBaseURL(snap.BaseURL),
		Backends:         backends,
		Encoders:         encoders,
		Decoders:         decoders,
		MaxEncodeSlots:   snap.Capabilities.MaxEncodeSlots,
		MaxAnalysisSlots: snap.Capabilities.MaxAnalysisSlots,
		ActiveEncode:     snap.ActiveEncode,
		ActiveAnalysis:   snap.ActiveAnalysis,
		ReservedEncode:   snap.ReservedEncode,
		ReservedAnalysis: snap.ReservedAnalysis,
		LoadAverage:      snap.LoadAverage,
		Healthy:          snap.Healthy,
		FFmpegSHA256:     snap.Capabilities.FFmpegSHA256,
		RegisteredAt:     snap.RegisteredAt.UTC(),
		LastHeartbeatAt:  snap.LastHeartbeatAt.UTC(),
	}
}

func redactWorkerBaseURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	clean := &url.URL{
		Scheme: u.Scheme,
		Host:   u.Host,
		Path:   u.Path,
	}
	return clean.String()
}

func (s *Server) adminDeleteRemoteWorker(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		apiError(w, r, http.StatusBadRequest, "invalid_query", "Workers endpoint does not accept query parameters.")
		return
	}
	principal := observabilityPrincipal(r)
	if err := s.checkObservabilityAdministrator(r.Context(), principal, identity.AdministratorNative); err != nil {
		s.observabilityError(w, r, err, true)
		return
	}
	s.writeAdminEvictRemoteWorker(w, r, r.PathValue("workerId"))
}

func (s *Server) writeAdminEvictRemoteWorker(w http.ResponseWriter, r *http.Request, workerID string) {
	if s.remoteWorkers == nil || s.remoteWorkers.registry == nil {
		apiError(w, r, http.StatusServiceUnavailable, "remote_workers_disabled", "Remote workers are not enabled on this server.")
		return
	}
	if !isValidRemoteWorkerID(workerID) {
		apiError(w, r, http.StatusBadRequest, "invalid_worker_id", "Supply a valid worker identifier.")
		return
	}
	s.remoteWorkers.registry.Unregister(workerID)
	if s.log != nil {
		s.log.Info("remote worker evicted by administrator", "worker_id", workerID)
	}
	w.WriteHeader(http.StatusNoContent)
}

func isValidRemoteWorkerID(id string) bool {
	if id == "" || len(id) > workerproto.MaxIDLength {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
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

func (s *Server) remoteWorkerMetrics() (enabled bool, registered, healthy, encodeMax, encodeActive, analysisMax, analysisActive int) {
	if s == nil || s.remoteWorkers == nil || s.remoteWorkers.registry == nil {
		return false, 0, 0, 0, 0, 0, 0
	}
	s.remoteWorkers.registry.PruneExpired()
	snaps := s.remoteWorkers.registry.Snapshot()
	for _, snap := range snaps {
		registered++
		if snap.Healthy {
			healthy++
		}
		encodeMax += snap.Capabilities.MaxEncodeSlots
		encodeActive += snap.EffectiveEncode()
		analysisMax += snap.Capabilities.MaxAnalysisSlots
		analysisActive += snap.EffectiveAnalysis()
	}
	return true, registered, healthy, encodeMax, encodeActive, analysisMax, analysisActive
}
