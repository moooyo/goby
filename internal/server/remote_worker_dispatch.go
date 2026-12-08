package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/workerproto"
)

const (
	defaultRemoteJobPollInterval  = 250 * time.Millisecond
	minRemoteJobPollInterval      = 10 * time.Millisecond
	maxRemoteJobPollInterval      = 10 * time.Second
	remoteJobCancelCleanupTimeout = 5 * time.Second
	remoteJobDeleteCleanupTimeout = 5 * time.Second
	maxRemoteReserveAttempts      = 16
	maxRemoteArtifactNameLen      = 128
	maxRemoteErrorSnippetBytes    = 256
)

var (
	// ErrRemoteWorkersDisabled is returned when remote worker execution is
	// attempted on a server without an initialized remote worker runtime.
	ErrRemoteWorkersDisabled = errors.New("remote workers are not enabled")
	// ErrNoRemoteWorkerAvailable is returned (wrapping workerproto.ErrNoEligibleWorker)
	// when no healthy, non-expired remote worker satisfies the job requirements
	// and has free slot capacity.
	ErrNoRemoteWorkerAvailable = errors.New("no eligible remote worker available")
	// ErrRemoteJobInvalidRequest is returned when a RemoteJobRequest fails local
	// validation before dispatch.
	ErrRemoteJobInvalidRequest = errors.New("invalid remote job request")
	// ErrRemoteArtifactInvalidName is returned when an artifact name contains
	// path separators, traversal segments, or disallowed characters.
	ErrRemoteArtifactInvalidName = errors.New("invalid remote artifact filename")
)

// RemoteJobRequest describes a bounded transcode or media-analysis job to be
// scheduled onto a remote goby-worker node with a scoped ?goby_ticket source URL.
type RemoteJobRequest struct {
	// LeaseID optionally supplies an explicit wire-safe lease identifier. When
	// empty, a collision-free random lease identifier is generated automatically.
	LeaseID string
	// JobKind selects the execution class (transcode or analysis) and matching
	// worker slot pool.
	JobKind workerproto.JobKind
	// ItemID identifies the catalog item being processed and scopes the minted
	// ephemeral media ticket.
	ItemID string
	// MediaSourcePath is the relative HTTP path under /emby/Videos/{ItemId}/...
	// (or another safe media route) signed with ?goby_ticket.
	MediaSourcePath string
	// SourceBaseURL is the control/data-plane HTTP(S) origin reachable by remote
	// workers. When empty, Server.cfg.PublicURL is used.
	SourceBaseURL string
	// SessionID binds the minted media ticket to the originating playback or
	// background lease session.
	SessionID string
	// UserID binds the minted media ticket to the originating user identifier.
	UserID string
	// RequiredBackends restricts scheduling to workers advertising all specified
	// hardware acceleration backends (for example, "vaapi" or "software").
	RequiredBackends []string
	// RequiredEncoders restricts scheduling to workers advertising all specified
	// FFmpeg video encoders.
	RequiredEncoders []string
	// RequiredDecoders restricts scheduling to workers advertising all specified
	// FFmpeg decoders.
	RequiredDecoders []string
	// PlanJSON carries the strictly allowlisted transcode or analysis JSON plan
	// interpreted by the remote worker runtime.
	PlanJSON json.RawMessage
	// TicketTTL controls the lifetime of the minted ?goby_ticket (1s..30m).
	// Defaults to mediaTicketDefaultTTL (10m) when <= 0.
	TicketTTL time.Duration
	// PollInterval overrides the status polling cadence used by Wait.
	// Defaults to 250ms when <= 0 and is clamped to [10ms, 10s].
	PollInterval time.Duration
	// Deadline optionally sets an explicit remote execution deadline.
	Deadline time.Time
	// OutputUploadURL optionally provides a presigned HTTP(S) upload endpoint
	// for worker-pushed outputs.
	OutputUploadURL string
}

// RemoteJobResult captures an immutable snapshot of a remote worker lease's
// status and discovered output artifacts.
type RemoteJobResult struct {
	WorkerID  string
	LeaseID   string
	Status    workerproto.JobStatusResponse
	Artifacts []string
}

// RemoteJobHandle tracks an active or completed job lease dispatched to a
// remote goby-worker node and guarantees exactly-once local slot release across
// completion, error, cancellation, and cleanup paths.
type RemoteJobHandle struct {
	WorkerID string
	LeaseID  string
	Client   *workerproto.Client

	worker       workerproto.WorkerSnapshot
	signer       *workerproto.Signer
	nowFn        func() time.Time
	pollInterval time.Duration

	mu        sync.RWMutex
	rpcMu     sync.Mutex
	status    workerproto.JobStatusResponse
	artifacts []string
	canceled  bool
	cleanedUp bool

	releaseOnce sync.Once
	releaseFn   func()
}

// HasEligibleRemoteWorker reports in O(workers) time whether at least one
// healthy, non-expired remote worker currently satisfies req with free slot
// capacity, without reserving a slot.
func (s *Server) HasEligibleRemoteWorker(req workerproto.DispatchRequirements) bool {
	if s == nil || s.remoteWorkers == nil || s.remoteWorkers.registry == nil || s.remoteWorkers.signer == nil {
		return false
	}
	_, err := s.remoteWorkers.registry.SelectWorker(req)
	return err == nil
}

// DispatchRemoteJob selects the best healthy remote worker matching req,
// atomically reserves a slot, mints a path-scoped ?goby_ticket without leaking
// user credentials, and dispatches the signed job lease to the remote worker.
// On any error before returning a handle, the reserved slot is released
// immediately.
func (s *Server) DispatchRemoteJob(ctx context.Context, req RemoteJobRequest) (*RemoteJobHandle, error) {
	if s == nil || s.remoteWorkers == nil || s.remoteWorkers.registry == nil || s.remoteWorkers.signer == nil {
		return nil, ErrRemoteWorkersDisabled
	}
	if ctx == nil {
		ctx = context.Background()
	}

	backends, encoders, decoders, err := normalizeRemoteJobCapabilities(req)
	if err != nil {
		return nil, err
	}

	leaseID := strings.TrimSpace(req.LeaseID)
	if leaseID == "" {
		leaseID, err = generateRemoteLeaseID()
		if err != nil {
			return nil, fmt.Errorf("generate remote lease id: %w", err)
		}
	}

	sourceURL, ticket, claims, err := s.buildRemoteJobSourceURL(req, leaseID)
	if err != nil {
		return nil, err
	}

	dispatchReq := workerproto.JobDispatchRequest{
		LeaseID:         leaseID,
		Kind:            req.JobKind,
		ItemID:          strings.TrimSpace(req.ItemID),
		SourceURL:       sourceURL,
		SourceTicket:    ticket,
		OutputUploadURL: strings.TrimSpace(req.OutputUploadURL),
		PlanJSON:        req.PlanJSON,
		DeadlineUnix:    computeRemoteJobDeadlineUnix(req.Deadline, claims.ExpiresUnix),
	}
	if len(backends) > 0 {
		dispatchReq.RequiredBackend = backends[0]
	}
	if len(encoders) > 0 {
		dispatchReq.RequiredEncoder = encoders[0]
	}
	if err := dispatchReq.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrRemoteJobInvalidRequest, err)
	}

	worker, releaseSlot, err := s.selectAndReserveRemoteWorker(req.JobKind, backends, encoders, decoders)
	if err != nil {
		return nil, err
	}

	client, err := workerproto.NewClientWithOptions(s.remoteWorkers.signer, workerproto.ClientOptions{
		Now: s.remoteWorkers.currentTime,
	})
	if err != nil {
		releaseSlot()
		return nil, fmt.Errorf("initialize remote worker client: %w", err)
	}

	initialStatus, err := client.SubmitJob(ctx, worker, dispatchReq)
	if err != nil {
		releaseSlot()
		closeClientIdleConnections(client)
		return nil, err
	}

	handle := &RemoteJobHandle{
		WorkerID:     worker.WorkerID,
		LeaseID:      leaseID,
		Client:       client,
		worker:       worker,
		signer:       s.remoteWorkers.signer,
		nowFn:        s.remoteWorkers.currentTime,
		pollInterval: normalizeRemotePollInterval(req.PollInterval),
		status:       initialStatus,
		releaseFn:    releaseSlot,
	}
	if initialStatus.State.Terminal() {
		handle.releaseSlot()
	}
	return handle, nil
}

// Status returns the most recently observed JobStatusResponse for this lease.
func (h *RemoteJobHandle) Status() workerproto.JobStatusResponse {
	if h == nil {
		return workerproto.JobStatusResponse{}
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.status
}

// Artifacts returns a defensive copy of the known artifact filenames for this
// lease, populated after completion or via ListArtifacts.
func (h *RemoteJobHandle) Artifacts() []string {
	if h == nil {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	if len(h.artifacts) == 0 {
		return nil
	}
	out := make([]string, len(h.artifacts))
	copy(out, h.artifacts)
	return out
}

// Result returns an immutable snapshot of the lease's identity, status, and
// discovered artifacts.
func (h *RemoteJobHandle) Result() RemoteJobResult {
	if h == nil {
		return RemoteJobResult{}
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	var artifacts []string
	if len(h.artifacts) > 0 {
		artifacts = make([]string, len(h.artifacts))
		copy(artifacts, h.artifacts)
	}
	return RemoteJobResult{
		WorkerID:  h.WorkerID,
		LeaseID:   h.LeaseID,
		Status:    h.status,
		Artifacts: artifacts,
	}
}

// Wait polls the remote worker until the lease reaches a terminal state
// (completed, failed, or canceled) or ctx is canceled. If ctx cancels
// mid-flight, Wait issues a bounded CancelJob request (5s timeout), releases
// the reserved slot, and returns ctx.Err().
func (h *RemoteJobHandle) Wait(ctx context.Context, onProgress func(workerproto.JobStatusResponse)) (workerproto.JobStatusResponse, error) {
	if h == nil || h.Client == nil {
		return workerproto.JobStatusResponse{}, ErrRemoteJobInvalidRequest
	}
	if ctx == nil {
		ctx = context.Background()
	}

	cur := h.Status()
	if cur.State.Terminal() {
		if onProgress != nil {
			onProgress(cur)
		}
		if cur.State == workerproto.JobStateCompleted {
			_, _ = h.ListArtifacts(ctx)
		}
		h.releaseSlot()
		return cur, nil
	}

	pollInterval := normalizeRemotePollInterval(h.pollInterval)
	timer := time.NewTimer(pollInterval)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	defer timer.Stop()

	var (
		reported     bool
		lastReported workerproto.JobStatusResponse
	)

	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			h.cancelAfterContextDone()
			return h.Status(), ctxErr
		}

		status, err := h.Client.PollJob(ctx, h.worker, h.LeaseID)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				h.cancelAfterContextDone()
				return h.Status(), ctxErr
			}
			h.releaseSlot()
			return h.Status(), err
		}

		h.setStatus(status)
		if onProgress != nil && (!reported || status != lastReported) {
			onProgress(status)
			lastReported = status
			reported = true
		}

		if status.State.Terminal() {
			if status.State == workerproto.JobStateCompleted {
				_, _ = h.ListArtifacts(ctx)
			}
			h.releaseSlot()
			return status, nil
		}

		timer.Reset(pollInterval)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			h.cancelAfterContextDone()
			return h.Status(), ctx.Err()
		case <-timer.C:
		}
	}
}

// Cancel requests cancellation of the remote lease and releases the local slot
// reservation. Repeated calls after cancellation or terminal completion are
// idempotent no-ops.
func (h *RemoteJobHandle) Cancel(ctx context.Context) error {
	if h == nil || h.Client == nil {
		return ErrRemoteJobInvalidRequest
	}
	defer h.releaseSlot()

	h.rpcMu.Lock()
	defer h.rpcMu.Unlock()

	h.mu.RLock()
	alreadyDone := h.canceled || h.cleanedUp || h.status.State.Terminal()
	h.mu.RUnlock()
	if alreadyDone {
		return nil
	}

	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), remoteJobCancelCleanupTimeout)
		defer cancel()
	}

	err := h.Client.CancelJob(ctx, h.worker, h.LeaseID)
	if err != nil {
		var httpErr *workerproto.HTTPError
		if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusNotFound {
			return err
		}
	}

	h.mu.Lock()
	h.canceled = true
	if !h.status.State.Terminal() {
		h.status.State = workerproto.JobStateCanceled
		h.status.UpdatedUnix = h.currentTime().Unix()
	}
	h.mu.Unlock()
	return nil
}

// ListArtifacts fetches the sorted list of artifact filenames produced by this
// lease from GET /v1/jobs/{leaseID}/artifacts and caches them on the handle.
func (h *RemoteJobHandle) ListArtifacts(ctx context.Context) ([]string, error) {
	if h == nil || h.Client == nil || h.signer == nil {
		return nil, ErrRemoteJobInvalidRequest
	}
	if ctx == nil {
		ctx = context.Background()
	}

	endpointPath := workerproto.JobPath(h.LeaseID) + "/artifacts"
	resp, err := h.doSignedRequest(ctx, h.Client.HTTPClient(), http.MethodGet, endpointPath, "application/json")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := readBoundedRemoteBody(resp.Body, workerproto.MaxResponseBodyBytes)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, newRemoteHTTPError(http.MethodGet, resp.Request.URL.EscapedPath(), resp.StatusCode, body)
	}

	var payload struct {
		LeaseID   string `json:"lease_id"`
		Artifacts []struct {
			Name      string `json:"name"`
			SizeBytes int64  `json:"size_bytes"`
		} `json:"artifacts"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(&payload); err != nil {
		return nil, fmt.Errorf("%w: invalid artifact list JSON: %v", workerproto.ErrUnexpectedResponse, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, fmt.Errorf("%w: trailing artifact list JSON", workerproto.ErrUnexpectedResponse)
	}
	if payload.LeaseID != h.LeaseID {
		return nil, fmt.Errorf("%w: lease_id mismatch (got %q, want %q)", workerproto.ErrUnexpectedResponse, payload.LeaseID, h.LeaseID)
	}

	names := make([]string, 0, len(payload.Artifacts))
	for _, item := range payload.Artifacts {
		if err := validateRemoteArtifactName(item.Name); err != nil {
			continue
		}
		names = append(names, item.Name)
	}
	sort.Strings(names)

	h.mu.Lock()
	h.artifacts = append([]string(nil), names...)
	h.mu.Unlock()
	return names, nil
}

// FetchArtifact streams a single output artifact produced by this lease from
// GET /v1/jobs/{leaseID}/artifacts/{name} into w using a mutually signed
// request and hardened transport.
func (h *RemoteJobHandle) FetchArtifact(ctx context.Context, name string, w io.Writer) (int64, error) {
	if h == nil || h.Client == nil || h.signer == nil || w == nil {
		return 0, ErrRemoteJobInvalidRequest
	}
	if err := validateRemoteArtifactName(name); err != nil {
		return 0, err
	}
	if ctx == nil {
		ctx = context.Background()
	}

	endpointPath := workerproto.JobPath(h.LeaseID) + "/artifacts/" + url.PathEscape(name)
	resp, err := h.doSignedRequest(ctx, h.streamingHTTPClient(), http.MethodGet, endpointPath, "*/*")
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxRemoteErrorSnippetBytes))
		return 0, newRemoteHTTPError(http.MethodGet, resp.Request.URL.EscapedPath(), resp.StatusCode, snippet)
	}

	return io.Copy(w, resp.Body)
}

// Cleanup deletes the lease and its temporary artifact directory on the remote
// worker via DELETE /v1/jobs/{leaseID} and guarantees idempotent local slot
// release. Repeated calls are safe no-ops.
func (h *RemoteJobHandle) Cleanup(ctx context.Context) error {
	if h == nil || h.Client == nil || h.signer == nil {
		return ErrRemoteJobInvalidRequest
	}
	defer h.releaseSlot()
	defer closeClientIdleConnections(h.Client)

	h.rpcMu.Lock()
	defer h.rpcMu.Unlock()

	h.mu.RLock()
	alreadyCleaned := h.cleanedUp
	h.mu.RUnlock()
	if alreadyCleaned {
		return nil
	}

	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), remoteJobDeleteCleanupTimeout)
		defer cancel()
	}

	resp, err := h.doSignedRequest(ctx, h.Client.HTTPClient(), http.MethodDelete, workerproto.JobPath(h.LeaseID), "application/json")
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxRemoteErrorSnippetBytes))
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
		return newRemoteHTTPError(http.MethodDelete, resp.Request.URL.EscapedPath(), resp.StatusCode, body)
	}

	h.mu.Lock()
	h.cleanedUp = true
	h.mu.Unlock()
	return nil
}

func (h *RemoteJobHandle) cancelAfterContextDone() {
	cancelCtx, cancel := context.WithTimeout(context.Background(), remoteJobCancelCleanupTimeout)
	defer cancel()
	_ = h.Cancel(cancelCtx)
}

func (h *RemoteJobHandle) releaseSlot() {
	if h == nil {
		return
	}
	h.releaseOnce.Do(func() {
		if h.releaseFn != nil {
			h.releaseFn()
		}
	})
}

func (h *RemoteJobHandle) setStatus(status workerproto.JobStatusResponse) {
	h.mu.Lock()
	h.status = status
	h.mu.Unlock()
}

func (h *RemoteJobHandle) currentTime() time.Time {
	if h != nil && h.nowFn != nil {
		return h.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (h *RemoteJobHandle) streamingHTTPClient() *http.Client {
	base := h.Client.HTTPClient()
	return &http.Client{
		Transport:     base.Transport,
		CheckRedirect: base.CheckRedirect,
	}
}

func (h *RemoteJobHandle) doSignedRequest(ctx context.Context, httpClient *http.Client, method, endpointPath, accept string) (*http.Response, error) {
	targetURL, err := buildRemoteWorkerEndpointURL(h.worker.BaseURL, endpointPath)
	if err != nil {
		return nil, err
	}
	signedHeaders, err := h.signer.SignHeaders(method, targetURL.EscapedPath(), nil, h.worker.WorkerID, h.currentTime())
	if err != nil {
		return nil, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, method, targetURL.String(), nil)
	if err != nil {
		return nil, err
	}
	for k, vals := range signedHeaders {
		for _, v := range vals {
			httpReq.Header.Add(k, v)
		}
	}
	if accept != "" {
		httpReq.Header.Set("Accept", accept)
	}
	httpReq.Header.Set("User-Agent", "goby-workerproto/1")

	return httpClient.Do(httpReq)
}

func (s *Server) selectAndReserveRemoteWorker(kind workerproto.JobKind, backends, encoders, decoders []string) (workerproto.WorkerSnapshot, func(), error) {
	simple := len(backends) <= 1 && len(encoders) <= 1 && len(decoders) == 0

	var simpleReq workerproto.DispatchRequirements
	if simple {
		simpleReq.Kind = kind
		if len(backends) == 1 {
			simpleReq.RequiredBackend = backends[0]
		}
		if len(encoders) == 1 {
			simpleReq.RequiredEncoder = encoders[0]
		}
	}

	for attempt := 0; attempt < maxRemoteReserveAttempts; attempt++ {
		var (
			worker workerproto.WorkerSnapshot
			err    error
		)
		if simple {
			worker, err = s.remoteWorkers.registry.SelectWorker(simpleReq)
		} else {
			worker, err = selectWorkerWithMultiCapabilities(s.remoteWorkers, kind, backends, encoders, decoders)
		}
		if err != nil {
			if errors.Is(err, workerproto.ErrNoEligibleWorker) {
				return workerproto.WorkerSnapshot{}, nil, fmt.Errorf("%w: %w", ErrNoRemoteWorkerAvailable, err)
			}
			return workerproto.WorkerSnapshot{}, nil, fmt.Errorf("%w: %w", ErrRemoteJobInvalidRequest, err)
		}

		release, err := s.remoteWorkers.registry.ReserveSlot(worker.WorkerID, kind)
		if err == nil {
			return worker, release, nil
		}
		if errors.Is(err, workerproto.ErrWorkerAtCapacity) ||
			errors.Is(err, workerproto.ErrWorkerUnavailable) ||
			errors.Is(err, workerproto.ErrWorkerNotFound) {
			continue
		}
		return workerproto.WorkerSnapshot{}, nil, err
	}

	return workerproto.WorkerSnapshot{}, nil, fmt.Errorf("%w: %w", ErrNoRemoteWorkerAvailable, workerproto.ErrNoEligibleWorker)
}

func selectWorkerWithMultiCapabilities(rw *remoteWorkerRuntime, kind workerproto.JobKind, backends, encoders, decoders []string) (workerproto.WorkerSnapshot, error) {
	now := rw.currentTime()
	ttl := rw.heartbeatTTL
	if ttl <= 0 {
		ttl = workerproto.DefaultHeartbeatTTL
	}

	snaps := rw.registry.Snapshot()
	var (
		best     *workerproto.WorkerSnapshot
		bestUsed int
		bestMax  int
	)

	for i := range snaps {
		snap := &snaps[i]
		if !snap.Healthy || now.Sub(snap.LastHeartbeatAt) > ttl {
			continue
		}
		if !workerHasAllCapabilities(snap.Capabilities, backends, encoders, decoders) {
			continue
		}

		var used, maxSlots int
		switch kind {
		case workerproto.JobKindTranscode:
			used = snap.EffectiveEncode()
			maxSlots = snap.Capabilities.MaxEncodeSlots
		case workerproto.JobKindAnalysis:
			used = snap.EffectiveAnalysis()
			maxSlots = snap.Capabilities.MaxAnalysisSlots
		default:
			return workerproto.WorkerSnapshot{}, fmt.Errorf("%w: %q", workerproto.ErrUnknownJobKind, kind)
		}
		if maxSlots <= 0 || used >= maxSlots {
			continue
		}

		if best == nil {
			best = snap
			bestUsed = used
			bestMax = maxSlots
			continue
		}

		lhs := int64(used) * int64(bestMax)
		rhs := int64(bestUsed) * int64(maxSlots)
		if lhs < rhs || (lhs == rhs && snap.WorkerID < best.WorkerID) {
			best = snap
			bestUsed = used
			bestMax = maxSlots
		}
	}

	if best == nil {
		return workerproto.WorkerSnapshot{}, workerproto.ErrNoEligibleWorker
	}
	return *best, nil
}

func workerHasAllCapabilities(caps workerproto.HardwareCapabilities, backends, encoders, decoders []string) bool {
	for _, b := range backends {
		if !caps.HasBackend(b) {
			return false
		}
	}
	for _, e := range encoders {
		if !caps.HasEncoder(e) {
			return false
		}
	}
	for _, d := range decoders {
		if !caps.HasDecoder(d) {
			return false
		}
	}
	return true
}

func normalizeRemoteJobCapabilities(req RemoteJobRequest) (backends, encoders, decoders []string, err error) {
	if !req.JobKind.Valid() {
		return nil, nil, nil, fmt.Errorf("%w: %w", ErrRemoteJobInvalidRequest, workerproto.ErrUnknownJobKind)
	}
	backends, err = dedupeCapabilityList(req.RequiredBackends, true)
	if err != nil {
		return nil, nil, nil, err
	}
	encoders, err = dedupeCapabilityList(req.RequiredEncoders, false)
	if err != nil {
		return nil, nil, nil, err
	}
	decoders, err = dedupeCapabilityList(req.RequiredDecoders, false)
	if err != nil {
		return nil, nil, nil, err
	}
	return backends, encoders, decoders, nil
}

func dedupeCapabilityList(values []string, validateBackend bool) ([]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, raw := range values {
		v := strings.TrimSpace(raw)
		if v == "" || len(v) > workerproto.MaxCodecNameLength {
			return nil, fmt.Errorf("%w: invalid capability %q", ErrRemoteJobInvalidRequest, raw)
		}
		if validateBackend && !workerproto.ValidBackend(v) {
			return nil, fmt.Errorf("%w: %w: %q", ErrRemoteJobInvalidRequest, workerproto.ErrUnknownBackend, v)
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out, nil
}

func (s *Server) buildRemoteJobSourceURL(req RemoteJobRequest, leaseID string) (string, string, MediaTicketClaims, error) {
	baseRaw := strings.TrimSpace(req.SourceBaseURL)
	if baseRaw == "" {
		baseRaw = strings.TrimSpace(s.cfg.PublicURL)
	}
	baseURL, err := parseRemoteSourceBaseURL(baseRaw)
	if err != nil {
		return "", "", MediaTicketClaims{}, err
	}

	mediaPathRaw := strings.TrimSpace(req.MediaSourcePath)
	if mediaPathRaw == "" || strings.Contains(mediaPathRaw, "://") || strings.Contains(mediaPathRaw, "#") {
		return "", "", MediaTicketClaims{}, fmt.Errorf("%w: invalid MediaSourcePath", ErrRemoteJobInvalidRequest)
	}
	if strings.HasPrefix(mediaPathRaw, "//") {
		return "", "", MediaTicketClaims{}, fmt.Errorf("%w: MediaSourcePath must be a relative path", ErrRemoteJobInvalidRequest)
	}

	pathPart, rawQuery, _ := strings.Cut(mediaPathRaw, "?")
	if !strings.HasPrefix(pathPart, "/") {
		pathPart = "/" + pathPart
	}
	if !isSafeMediaTicketPath(pathPart) {
		return "", "", MediaTicketClaims{}, fmt.Errorf("%w: unsafe MediaSourcePath", ErrRemoteJobInvalidRequest)
	}

	fullPath := strings.TrimRight(baseURL.Path, "/") + pathPart
	if !isSafeMediaTicketPath(fullPath) {
		return "", "", MediaTicketClaims{}, fmt.Errorf("%w: unsafe source URL path", ErrRemoteJobInvalidRequest)
	}

	query := url.Values{}
	if rawQuery != "" {
		parsedQuery, parseErr := url.ParseQuery(rawQuery)
		if parseErr != nil {
			return "", "", MediaTicketClaims{}, fmt.Errorf("%w: malformed MediaSourcePath query", ErrRemoteJobInvalidRequest)
		}
		for k, vals := range parsedQuery {
			if isSensitiveRemoteQueryKey(k) {
				continue
			}
			for _, v := range vals {
				query.Add(k, v)
			}
		}
	}

	var (
		ticket string
		claims MediaTicketClaims
	)
	itemID := strings.TrimSpace(req.ItemID)
	if s.mediaTickets != nil && itemID != "" {
		ttl := req.TicketTTL
		if ttl <= 0 {
			ttl = mediaTicketDefaultTTL
		}
		sessionID := strings.TrimSpace(req.SessionID)
		if sessionID == "" {
			sessionID = "worker-lease:" + leaseID
		}
		ticket, claims, err = s.mediaTickets.issueWithClaims(MediaTicketClaims{
			SessionID:  sessionID,
			UserID:     strings.TrimSpace(req.UserID),
			ItemID:     itemID,
			PathPrefix: fullPath,
		}, ttl)
		if err != nil {
			return "", "", MediaTicketClaims{}, fmt.Errorf("mint remote media ticket: %w", err)
		}
		query.Set(MediaTicketQueryParam, ticket)
	}

	finalURL := &url.URL{
		Scheme:   baseURL.Scheme,
		Host:     baseURL.Host,
		Path:     fullPath,
		RawQuery: query.Encode(),
	}
	return finalURL.String(), ticket, claims, nil
}

func parseRemoteSourceBaseURL(raw string) (*url.URL, error) {
	if raw == "" || strings.Contains(raw, "#") {
		return nil, fmt.Errorf("%w: SourceBaseURL is required", ErrRemoteJobInvalidRequest)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid SourceBaseURL: %v", ErrRemoteJobInvalidRequest, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Opaque != "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, fmt.Errorf("%w: SourceBaseURL must be a clean HTTP(S) origin", ErrRemoteJobInvalidRequest)
	}
	return u, nil
}

func isSensitiveRemoteQueryKey(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "api_key", "apikey", "x-emby-token", "x-mediabrowser-token", "token", "access_token", "authorization", MediaTicketQueryParam:
		return true
	default:
		return false
	}
}

func computeRemoteJobDeadlineUnix(deadline time.Time, ticketExpiresUnix int64) int64 {
	if !deadline.IsZero() {
		dl := deadline.UTC()
		if dl.Nanosecond() > 0 {
			dl = dl.Truncate(time.Second).Add(time.Second)
		}
		if u := dl.Unix(); u > 0 {
			return u
		}
		return 0
	}
	if ticketExpiresUnix > time.Now().UTC().Unix() {
		return ticketExpiresUnix
	}
	return 0
}

func normalizeRemotePollInterval(d time.Duration) time.Duration {
	if d <= 0 {
		return defaultRemoteJobPollInterval
	}
	if d < minRemoteJobPollInterval {
		return minRemoteJobPollInterval
	}
	if d > maxRemoteJobPollInterval {
		return maxRemoteJobPollInterval
	}
	return d
}

func generateRemoteLeaseID() (string, error) {
	var raw [16]byte
	if _, err := io.ReadFull(rand.Reader, raw[:]); err != nil {
		return "", err
	}
	return "lease-" + hex.EncodeToString(raw[:]), nil
}

func buildRemoteWorkerEndpointURL(baseRaw, endpointPath string) (*url.URL, error) {
	base, err := url.Parse(baseRaw)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", workerproto.ErrInvalidURL, err)
	}
	joined := strings.TrimRight(base.Path, "/") + endpointPath
	return &url.URL{
		Scheme: base.Scheme,
		Host:   base.Host,
		Path:   joined,
	}, nil
}

func validateRemoteArtifactName(name string) error {
	if name == "" || len(name) > maxRemoteArtifactNameLen {
		return ErrRemoteArtifactInvalidName
	}
	if name == "." || name == ".." || strings.HasPrefix(name, ".") || strings.Contains(name, "..") {
		return ErrRemoteArtifactInvalidName
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		ok := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.'
		if !ok {
			return ErrRemoteArtifactInvalidName
		}
	}
	return nil
}

func readBoundedRemoteBody(r io.Reader, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, workerproto.ErrResponseTooLarge
	}
	return data, nil
}

func newRemoteHTTPError(method, path string, statusCode int, body []byte) error {
	snippet := strings.TrimSpace(string(body))
	if len(snippet) > maxRemoteErrorSnippetBytes {
		snippet = snippet[:maxRemoteErrorSnippetBytes]
	}
	return &workerproto.HTTPError{
		StatusCode: statusCode,
		Method:     method,
		Path:       path,
		Body:       snippet,
	}
}

func closeClientIdleConnections(c *workerproto.Client) {
	if c == nil {
		return
	}
	httpClient := c.HTTPClient()
	if httpClient == nil {
		return
	}
	if tr, ok := httpClient.Transport.(interface{ CloseIdleConnections() }); ok {
		tr.CloseIdleConnections()
	}
}
