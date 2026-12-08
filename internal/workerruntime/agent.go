package workerruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/workerproto"
)

const (
	// ControlPlaneRegisterPath is the Goby server endpoint for worker registration.
	ControlPlaneRegisterPath = "/api/v1/workers/register"
	// ControlPlaneHeartbeatPath is the Goby server endpoint for worker heartbeats.
	ControlPlaneHeartbeatPath = "/api/v1/workers/heartbeat"
	// ControlPlaneWorkersPath is the base path for worker unregister requests.
	ControlPlaneWorkersPath = "/api/v1/workers"

	// DefaultHeartbeatInterval is the default interval between worker heartbeats.
	DefaultHeartbeatInterval = 10 * time.Second
	// DefaultInitialBackoff is the starting retry delay for failed registrations.
	DefaultInitialBackoff = 500 * time.Millisecond
	// DefaultMaxBackoff caps exponential registration retry backoff.
	DefaultMaxBackoff = 30 * time.Second
	// DefaultUnregisterTimeout bounds the shutdown DELETE unregister request.
	DefaultUnregisterTimeout = 5 * time.Second
	// DefaultDrainTimeout bounds waiting for active jobs during graceful shutdown.
	DefaultDrainTimeout = 30 * time.Second
	// DefaultAgentRequestTimeout bounds individual control-plane HTTP calls.
	DefaultAgentRequestTimeout = 10 * time.Second

	maxControlResponseBytes int64 = 64 << 10
	maxControlErrorSnippet        = 256
)

// AgentConfig configures a ControlPlaneAgent.
type AgentConfig struct {
	WorkerID          string
	ControlPlaneURL   string
	AdvertiseURL      string
	Capabilities      workerproto.HardwareCapabilities
	Signer            *workerproto.Signer
	HeartbeatInterval time.Duration
	InitialBackoff    time.Duration
	MaxBackoff        time.Duration
	UnregisterTimeout time.Duration
	DrainTimeout      time.Duration
	RequestTimeout    time.Duration
	HTTPClient        *http.Client
	ActiveSlots       func() (encodeActive, analysisActive int)
	IsHealthy         func() bool
	LoadAverage       func() float64
	OnDraining        func()
	Drain             func(ctx context.Context) error
	Now               func() time.Time
	Logger            *slog.Logger
}

// ControlPlaneAgent manages the worker's lifecycle against the Goby control
// plane: signed startup registration with exponential backoff, periodic signed
// heartbeats with automatic re-registration on HTTP 404, and graceful
// unregister plus active-job draining on shutdown.
type ControlPlaneAgent struct {
	workerID          string
	controlPlaneURL   string
	advertiseURL      string
	capabilities      workerproto.HardwareCapabilities
	signer            *workerproto.Signer
	heartbeatInterval time.Duration
	initialBackoff    time.Duration
	maxBackoff        time.Duration
	unregisterTimeout time.Duration
	drainTimeout      time.Duration
	httpClient        *http.Client
	activeSlots       func() (int, int)
	isHealthy         func() bool
	loadAverage       func() float64
	onDraining        func()
	drainFn           func(ctx context.Context) error
	nowFn             func() time.Time
	logger            *slog.Logger
}

type controlAckResponse struct {
	WorkerID            string `json:"worker_id"`
	Status              string `json:"status"`
	HeartbeatTTLSeconds int    `json:"heartbeat_ttl_seconds"`
}

// NewControlPlaneAgent validates cfg and constructs a ControlPlaneAgent.
func NewControlPlaneAgent(cfg AgentConfig) (*ControlPlaneAgent, error) {
	if cfg.Signer == nil {
		return nil, workerproto.ErrInvalidSecret
	}
	if err := validateControlPlaneBaseURL(cfg.ControlPlaneURL); err != nil {
		return nil, err
	}
	regCheck := workerproto.WorkerRegistration{
		ProtocolVersion: workerproto.ProtocolVersion,
		WorkerID:        cfg.WorkerID,
		BaseURL:         cfg.AdvertiseURL,
		Capabilities:    cfg.Capabilities.Clone(),
	}
	if err := regCheck.Validate(); err != nil {
		return nil, err
	}

	hbInterval := cfg.HeartbeatInterval
	if hbInterval <= 0 {
		hbInterval = DefaultHeartbeatInterval
	}
	initBackoff := cfg.InitialBackoff
	if initBackoff <= 0 {
		initBackoff = DefaultInitialBackoff
	}
	maxBackoff := cfg.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = DefaultMaxBackoff
	}
	if maxBackoff < initBackoff {
		maxBackoff = initBackoff
	}
	unregTimeout := cfg.UnregisterTimeout
	if unregTimeout <= 0 {
		unregTimeout = DefaultUnregisterTimeout
	}
	drainTimeout := cfg.DrainTimeout
	if drainTimeout <= 0 {
		drainTimeout = DefaultDrainTimeout
	}
	reqTimeout := cfg.RequestTimeout
	if reqTimeout <= 0 {
		reqTimeout = DefaultAgentRequestTimeout
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = newHardenedControlHTTPClient(reqTimeout)
	} else if httpClient.CheckRedirect == nil {
		copied := *httpClient
		copied.CheckRedirect = func(*http.Request, []*http.Request) error {
			return workerproto.ErrRedirectDisallowed
		}
		httpClient = &copied
	}

	activeSlots := cfg.ActiveSlots
	if activeSlots == nil {
		activeSlots = func() (int, int) { return 0, 0 }
	}
	isHealthy := cfg.IsHealthy
	if isHealthy == nil {
		isHealthy = func() bool { return true }
	}
	loadAverage := cfg.LoadAverage
	if loadAverage == nil {
		loadAverage = SystemLoadAverage
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	return &ControlPlaneAgent{
		workerID:          cfg.WorkerID,
		controlPlaneURL:   strings.TrimRight(cfg.ControlPlaneURL, "/"),
		advertiseURL:      cfg.AdvertiseURL,
		capabilities:      cfg.Capabilities.Clone(),
		signer:            cfg.Signer,
		heartbeatInterval: hbInterval,
		initialBackoff:    initBackoff,
		maxBackoff:        maxBackoff,
		unregisterTimeout: unregTimeout,
		drainTimeout:      drainTimeout,
		httpClient:        httpClient,
		activeSlots:       activeSlots,
		isHealthy:         isHealthy,
		loadAverage:       loadAverage,
		onDraining:        cfg.OnDraining,
		drainFn:           cfg.Drain,
		nowFn:             nowFn,
		logger:            logger,
	}, nil
}

func newHardenedControlHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: (&net.Dialer{
				Timeout:   5 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          8,
			MaxIdleConnsPerHost:   4,
			IdleConnTimeout:       60 * time.Second,
			TLSHandshakeTimeout:   5 * time.Second,
			ResponseHeaderTimeout: timeout,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return workerproto.ErrRedirectDisallowed
		},
	}
}

func (a *ControlPlaneAgent) now() time.Time {
	return a.nowFn().UTC()
}

// Register sends a signed POST /api/v1/workers/register request to the control
// plane and returns the server-advertised heartbeat TTL if provided.
func (a *ControlPlaneAgent) Register(ctx context.Context) (time.Duration, error) {
	now := a.now()
	reg := workerproto.WorkerRegistration{
		ProtocolVersion: workerproto.ProtocolVersion,
		WorkerID:        a.workerID,
		BaseURL:         a.advertiseURL,
		Capabilities:    a.capabilities.Clone(),
		RegisteredAt:    now,
	}
	payload, err := json.Marshal(reg)
	if err != nil {
		return 0, fmt.Errorf("workerruntime: marshal registration: %w", err)
	}

	_, body, err := a.doSigned(ctx, http.MethodPost, ControlPlaneRegisterPath, payload)
	if err != nil {
		return 0, err
	}
	var ack controlAckResponse
	if len(body) > 0 && json.Unmarshal(body, &ack) == nil && ack.HeartbeatTTLSeconds > 0 {
		return time.Duration(ack.HeartbeatTTLSeconds) * time.Second, nil
	}
	return 0, nil
}

// Heartbeat sends a signed POST /api/v1/workers/heartbeat request reporting
// live encode/analysis slot usage, load average, and health status.
func (a *ControlPlaneAgent) Heartbeat(ctx context.Context) error {
	encActive, anaActive := a.activeSlots()
	load := a.loadAverage()
	if math.IsNaN(load) || math.IsInf(load, 0) || load < 0 {
		load = 0
	}
	if load > workerproto.MaxLoadAverage {
		load = workerproto.MaxLoadAverage
	}

	hb := workerproto.WorkerHeartbeat{
		WorkerID:       a.workerID,
		ActiveEncode:   clampSlots(encActive),
		ActiveAnalysis: clampSlots(anaActive),
		LoadAverage:    load,
		Healthy:        a.isHealthy(),
		ObservedAt:     a.now(),
	}
	payload, err := json.Marshal(hb)
	if err != nil {
		return fmt.Errorf("workerruntime: marshal heartbeat: %w", err)
	}

	_, _, err = a.doSigned(ctx, http.MethodPost, ControlPlaneHeartbeatPath, payload)
	return err
}

// Unregister sends a signed DELETE /api/v1/workers/{workerId} request with an
// empty body so the control plane immediately removes this worker from
// scheduling.
func (a *ControlPlaneAgent) Unregister(ctx context.Context) error {
	endpoint := ControlPlaneWorkersPath + "/" + url.PathEscape(a.workerID)
	_, _, err := a.doSigned(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		var httpErr *workerproto.HTTPError
		if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound {
			return nil
		}
		return err
	}
	return nil
}

// Run executes the control-plane lifecycle loop until ctx is canceled:
//  1. Register with exponential backoff.
//  2. Send periodic heartbeats, re-registering automatically on HTTP 404.
//  3. On context cancellation, mark draining, unregister from the control
//     plane, and drain active jobs up to DrainTimeout.
func (a *ControlPlaneAgent) Run(ctx context.Context) error {
	registered := false
	if err := a.registerWithBackoff(ctx); err != nil {
		if ctx.Err() != nil {
			a.shutdown(false)
			return nil
		}
		return err
	}
	registered = true

	ticker := time.NewTicker(a.heartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			a.shutdown(registered)
			return nil
		case <-ticker.C:
			err := a.Heartbeat(ctx)
			if err == nil {
				continue
			}
			if ctx.Err() != nil {
				a.shutdown(registered)
				return nil
			}
			var httpErr *workerproto.HTTPError
			if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound {
				a.logger.Warn("worker registration missing on control plane; re-registering", "worker_id", a.workerID)
				if regErr := a.registerWithBackoff(ctx); regErr != nil {
					if ctx.Err() != nil {
						a.shutdown(registered)
						return nil
					}
					a.logger.Error("worker re-registration failed", "worker_id", a.workerID, "error", regErr)
				}
				continue
			}
			a.logger.Warn("worker heartbeat failed", "worker_id", a.workerID, "error", err)
		}
	}
}

func (a *ControlPlaneAgent) registerWithBackoff(ctx context.Context) error {
	backoff := a.initialBackoff
	for {
		ttl, err := a.Register(ctx)
		if err == nil {
			a.logger.Info("worker registered with control plane",
				"worker_id", a.workerID,
				"heartbeat_ttl_seconds", int(ttl/time.Second))
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		a.logger.Warn("worker registration attempt failed; retrying",
			"worker_id", a.workerID,
			"backoff", backoff.String(),
			"error", err)

		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		backoff *= 2
		if backoff > a.maxBackoff {
			backoff = a.maxBackoff
		}
	}
}

func (a *ControlPlaneAgent) shutdown(registered bool) {
	if a.onDraining != nil {
		a.onDraining()
	}
	if registered {
		unregCtx, cancel := context.WithTimeout(context.Background(), a.unregisterTimeout)
		if err := a.Unregister(unregCtx); err != nil {
			a.logger.Warn("worker unregister failed during shutdown", "worker_id", a.workerID, "error", err)
		} else {
			a.logger.Info("worker unregistered from control plane", "worker_id", a.workerID)
		}
		cancel()
	}
	if a.drainFn != nil {
		drainCtx, cancel := context.WithTimeout(context.Background(), a.drainTimeout)
		if err := a.drainFn(drainCtx); err != nil {
			a.logger.Warn("worker job drain timed out", "worker_id", a.workerID, "error", err)
		}
		cancel()
	}
}

func (a *ControlPlaneAgent) doSigned(ctx context.Context, method, endpointPath string, body []byte) (int, []byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	targetURL, err := buildControlEndpointURL(a.controlPlaneURL, endpointPath)
	if err != nil {
		return 0, nil, err
	}

	signedHeaders, err := a.signer.SignHeaders(method, targetURL.EscapedPath(), body, a.workerID, a.now())
	if err != nil {
		return 0, nil, err
	}

	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, targetURL.String(), bodyReader)
	if err != nil {
		return 0, nil, err
	}
	for k, vals := range signedHeaders {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "goby-worker/1")
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxControlResponseBytes+1))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if int64(len(respBody)) > maxControlResponseBytes {
		return resp.StatusCode, nil, workerproto.ErrResponseTooLarge
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := strings.TrimSpace(string(respBody))
		if len(snippet) > maxControlErrorSnippet {
			snippet = snippet[:maxControlErrorSnippet]
		}
		return resp.StatusCode, nil, &workerproto.HTTPError{
			StatusCode: resp.StatusCode,
			Method:     method,
			Path:       targetURL.EscapedPath(),
			Body:       snippet,
		}
	}
	return resp.StatusCode, respBody, nil
}

func validateControlPlaneBaseURL(raw string) error {
	if raw == "" || len(raw) > workerproto.MaxURLLength {
		return fmt.Errorf("%w: control_plane_url is invalid", workerproto.ErrInvalidURL)
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] <= 0x20 || raw[i] == 0x7f {
			return fmt.Errorf("%w: control_plane_url contains whitespace or control chars", workerproto.ErrInvalidURL)
		}
	}
	if strings.Contains(raw, "#") || strings.Contains(raw, "?") {
		return fmt.Errorf("%w: control_plane_url must not contain query or fragment", workerproto.ErrInvalidURL)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%w: control_plane_url: %v", workerproto.ErrInvalidURL, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%w: control_plane_url scheme must be http or https", workerproto.ErrInvalidURL)
	}
	if u.Opaque != "" || u.User != nil || u.Hostname() == "" {
		return fmt.Errorf("%w: control_plane_url has invalid host or credentials", workerproto.ErrInvalidURL)
	}
	return nil
}

func buildControlEndpointURL(baseRaw, endpointPath string) (*url.URL, error) {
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
