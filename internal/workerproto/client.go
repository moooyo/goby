package workerproto

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// PathJobs is the worker HTTP endpoint for submitting new jobs.
	PathJobs = "/v1/jobs"

	// DefaultClientTimeout is the default end-to-end HTTP request timeout.
	DefaultClientTimeout = 15 * time.Second
	// MaxResponseBodyBytes caps any HTTP response body read from a remote worker (1 MiB).
	MaxResponseBodyBytes int64 = 1 << 20

	maxErrorSnippetBytes = 256
)

var (
	// ErrRedirectDisallowed is returned when a remote worker responds with an
	// HTTP redirect. Worker RPC clients never follow redirects.
	ErrRedirectDisallowed = errors.New("workerproto: HTTP redirects are disallowed")
	// ErrResponseTooLarge is returned when a worker response exceeds MaxResponseBodyBytes.
	ErrResponseTooLarge = errors.New("workerproto: worker response exceeds size cap")
	// ErrUnexpectedResponse is returned when a worker returns malformed JSON or
	// mismatched lease/worker identifiers.
	ErrUnexpectedResponse = errors.New("workerproto: unexpected worker response")
)

// HTTPError represents a non-2xx HTTP response returned by a remote worker.
type HTTPError struct {
	StatusCode int
	Method     string
	Path       string
	Body       string
}

func (e *HTTPError) Error() string {
	if e.Body != "" {
		return fmt.Sprintf("workerproto: %s %s returned HTTP %d: %s", e.Method, e.Path, e.StatusCode, e.Body)
	}
	return fmt.Sprintf("workerproto: %s %s returned HTTP %d", e.Method, e.Path, e.StatusCode)
}

// JobPath returns the canonical path for polling a job lease.
func JobPath(leaseID string) string {
	return PathJobs + "/" + url.PathEscape(leaseID)
}

// JobCancelPath returns the canonical path for canceling a job lease.
func JobCancelPath(leaseID string) string {
	return PathJobs + "/" + url.PathEscape(leaseID) + "/cancel"
}

// ClientOptions configures a hardened remote worker Client.
type ClientOptions struct {
	// Timeout overrides DefaultClientTimeout (15s) when positive.
	Timeout time.Duration
	// MaxResponseBytes overrides MaxResponseBodyBytes (1 MiB) when positive
	// and <= MaxResponseBodyBytes.
	MaxResponseBytes int64
	// Transport optionally supplies a custom RoundTripper (for example, custom
	// mutual TLS roots). When nil, a hardened *http.Transport with Proxy: nil
	// is created. When an *http.Transport is passed, it is cloned with Proxy
	// forced to nil.
	Transport http.RoundTripper
	// Now overrides the clock used for signing outgoing requests. Defaults to
	// time.Now().UTC().
	Now func() time.Time
}

// Client dispatches, polls, and cancels leases on remote workers over mutually
// authenticated HTTP using an explicitly hardened *http.Client.
type Client struct {
	httpClient       *http.Client
	signer           *Signer
	maxResponseBytes int64
	nowFn            func() time.Time
}

// NewClient constructs a hardened Client with default timeout (15s), Proxy: nil,
// redirects disabled, and a 1 MiB response body cap.
func NewClient(signer *Signer) (*Client, error) {
	return NewClientWithOptions(signer, ClientOptions{})
}

// NewClientWithOptions constructs a hardened Client with explicit overrides.
func NewClientWithOptions(signer *Signer, opts ClientOptions) (*Client, error) {
	if signer == nil || len(signer.secret) < MinSecretBytes {
		return nil, ErrInvalidSecret
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultClientTimeout
	}
	maxResp := opts.MaxResponseBytes
	if maxResp <= 0 || maxResp > MaxResponseBodyBytes {
		maxResp = MaxResponseBodyBytes
	}

	var transport http.RoundTripper
	switch tr := opts.Transport.(type) {
	case nil:
		transport = &http.Transport{
			Proxy: nil,
			DialContext: (&net.Dialer{
				Timeout:   5 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          64,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       60 * time.Second,
			TLSHandshakeTimeout:   5 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
			ResponseHeaderTimeout: timeout,
		}
	case *http.Transport:
		cloned := tr.Clone()
		cloned.Proxy = nil
		transport = cloned
	default:
		transport = tr
	}

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	httpClient := &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return ErrRedirectDisallowed
		},
	}

	return &Client{
		httpClient:       httpClient,
		signer:           signer,
		maxResponseBytes: maxResp,
		nowFn:            nowFn,
	}, nil
}

// HTTPClient returns the underlying hardened *http.Client for inspection in tests.
func (c *Client) HTTPClient() *http.Client {
	return c.httpClient
}

func (c *Client) currentTime() time.Time {
	if c.nowFn != nil {
		return c.nowFn().UTC()
	}
	return time.Now().UTC()
}

// SubmitJob validates and dispatches req to worker via a signed POST /v1/jobs
// request, returning the validated initial JobStatusResponse.
func (c *Client) SubmitJob(ctx context.Context, worker WorkerSnapshot, req JobDispatchRequest) (JobStatusResponse, error) {
	if err := req.Validate(); err != nil {
		return JobStatusResponse{}, err
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return JobStatusResponse{}, fmt.Errorf("workerproto: marshal job request: %w", err)
	}

	statusCode, body, err := c.doSigned(ctx, worker, http.MethodPost, PathJobs, payload)
	if err != nil {
		return JobStatusResponse{}, err
	}
	if statusCode != http.StatusOK && statusCode != http.StatusCreated && statusCode != http.StatusAccepted {
		return JobStatusResponse{}, fmt.Errorf("%w: unexpected HTTP %d on submit", ErrUnexpectedResponse, statusCode)
	}
	return decodeJobStatus(body, req.LeaseID, worker.WorkerID)
}

// PollJob queries the status of leaseID on worker via a signed GET /v1/jobs/{leaseID}
// request and returns the validated JobStatusResponse.
func (c *Client) PollJob(ctx context.Context, worker WorkerSnapshot, leaseID string) (JobStatusResponse, error) {
	if err := validateIdentifier("lease_id", leaseID); err != nil {
		return JobStatusResponse{}, err
	}

	statusCode, body, err := c.doSigned(ctx, worker, http.MethodGet, JobPath(leaseID), nil)
	if err != nil {
		return JobStatusResponse{}, err
	}
	if statusCode != http.StatusOK {
		return JobStatusResponse{}, fmt.Errorf("%w: unexpected HTTP %d on poll", ErrUnexpectedResponse, statusCode)
	}
	return decodeJobStatus(body, leaseID, worker.WorkerID)
}

// CancelJob requests cancellation of leaseID on worker via a signed
// POST /v1/jobs/{leaseID}/cancel request.
func (c *Client) CancelJob(ctx context.Context, worker WorkerSnapshot, leaseID string) error {
	if err := validateIdentifier("lease_id", leaseID); err != nil {
		return err
	}

	statusCode, _, err := c.doSigned(ctx, worker, http.MethodPost, JobCancelPath(leaseID), nil)
	if err != nil {
		return err
	}
	if statusCode != http.StatusOK && statusCode != http.StatusAccepted && statusCode != http.StatusNoContent {
		return fmt.Errorf("%w: unexpected HTTP %d on cancel", ErrUnexpectedResponse, statusCode)
	}
	return nil
}

func (c *Client) doSigned(ctx context.Context, worker WorkerSnapshot, method, endpointPath string, body []byte) (int, []byte, error) {
	if c == nil || c.httpClient == nil || c.signer == nil {
		return 0, nil, ErrInvalidSecret
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateIdentifier("worker_id", worker.WorkerID); err != nil {
		return 0, nil, err
	}
	if err := validateBaseURL(worker.BaseURL); err != nil {
		return 0, nil, err
	}

	targetURL, err := buildEndpointURL(worker.BaseURL, endpointPath)
	if err != nil {
		return 0, nil, err
	}

	signedHeaders, err := c.signer.SignHeaders(method, targetURL.EscapedPath(), body, worker.WorkerID, c.currentTime())
	if err != nil {
		return 0, nil, err
	}

	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, targetURL.String(), bodyReader)
	if err != nil {
		return 0, nil, err
	}
	for k, vals := range signedHeaders {
		for _, v := range vals {
			httpReq.Header.Add(k, v)
		}
	}
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("User-Agent", "goby-workerproto/1")
	if len(body) > 0 {
		httpReq.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()

	respBody, err := readBoundedBody(resp.Body, c.maxResponseBytes)
	if err != nil {
		return resp.StatusCode, nil, err
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := strings.TrimSpace(string(respBody))
		if len(snippet) > maxErrorSnippetBytes {
			snippet = snippet[:maxErrorSnippetBytes]
		}
		return resp.StatusCode, nil, &HTTPError{
			StatusCode: resp.StatusCode,
			Method:     method,
			Path:       targetURL.EscapedPath(),
			Body:       snippet,
		}
	}
	return resp.StatusCode, respBody, nil
}

func buildEndpointURL(baseRaw, endpointPath string) (*url.URL, error) {
	base, err := url.Parse(baseRaw)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidURL, err)
	}
	joined := strings.TrimRight(base.Path, "/") + endpointPath
	u := &url.URL{
		Scheme: base.Scheme,
		Host:   base.Host,
		Path:   joined,
	}
	return u, nil
}

func readBoundedBody(r io.Reader, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, ErrResponseTooLarge
	}
	return data, nil
}

func decodeJobStatus(body []byte, expectedLeaseID, expectedWorkerID string) (JobStatusResponse, error) {
	var status JobStatusResponse
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(&status); err != nil {
		return JobStatusResponse{}, fmt.Errorf("%w: invalid JSON: %v", ErrUnexpectedResponse, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return JobStatusResponse{}, fmt.Errorf("%w: trailing JSON payload", ErrUnexpectedResponse)
	}
	if err := status.Validate(); err != nil {
		return JobStatusResponse{}, fmt.Errorf("%w: %v", ErrUnexpectedResponse, err)
	}
	if status.LeaseID != expectedLeaseID {
		return JobStatusResponse{}, fmt.Errorf("%w: lease_id mismatch (got %q, want %q)", ErrUnexpectedResponse, status.LeaseID, expectedLeaseID)
	}
	if status.WorkerID != expectedWorkerID {
		return JobStatusResponse{}, fmt.Errorf("%w: worker_id mismatch (got %q, want %q)", ErrUnexpectedResponse, status.WorkerID, expectedWorkerID)
	}
	return status, nil
}
