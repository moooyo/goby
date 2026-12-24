package httpedge

import (
	"context"
	"errors"
	"net/http"

	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/kernel/httputil"
)

const (
	// MaxJSONBodyBytes caps JSON request bodies accepted by native API handlers (1 MiB).
	MaxJSONBodyBytes int64 = httputil.MaxJSONBodyBytes
)

// NoBody is a zero-field placeholder type for typed handlers that have no
// JSON request body or no JSON response body (e.g. 204 No Content).
type NoBody struct{}

// ErrorEnvelope is the canonical JSON error wrapper returned by /api/v1 and /admin/v1.
type ErrorEnvelope struct {
	Error ErrorDetail `json:"error"`
}

// ErrorDetail carries a machine-readable error code and human-readable message.
type ErrorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// APIError is a typed HTTP error returned by declarative handlers and rendered
// automatically as an ErrorEnvelope with optional response headers.
type APIError struct {
	Status  int
	Code    string
	Message string
	Headers map[string]string
}

func (e *APIError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// WithHeader attaches a response header (such as Retry-After) to the error response.
func (e *APIError) WithHeader(key, value string) *APIError {
	if e.Headers == nil {
		e.Headers = make(map[string]string, 1)
	}
	e.Headers[key] = value
	return e
}

// NewError constructs an APIError with an explicit HTTP status, machine code, and message.
func NewError(status int, code, message string) *APIError {
	return &APIError{Status: status, Code: code, Message: message}
}

// BadRequest constructs a 400 invalid_request APIError.
func BadRequest(message string) *APIError {
	return NewError(http.StatusBadRequest, "invalid_request", message)
}

// Unauthorized constructs a 401 unauthorized APIError.
func Unauthorized(message string) *APIError {
	return NewError(http.StatusUnauthorized, "unauthorized", message)
}

// Forbidden constructs a 403 forbidden APIError.
func Forbidden(message string) *APIError {
	return NewError(http.StatusForbidden, "forbidden", message)
}

// NotFound constructs a 404 not_found APIError.
func NotFound(message string) *APIError {
	return NewError(http.StatusNotFound, "not_found", message)
}

// Conflict constructs a 409 conflict APIError.
func Conflict(code, message string) *APIError {
	if code == "" {
		code = "conflict"
	}
	return NewError(http.StatusConflict, code, message)
}

// ServiceUnavailable constructs a 503 service_unavailable APIError.
func ServiceUnavailable(message string) *APIError {
	return NewError(http.StatusServiceUnavailable, "service_unavailable", message)
}

// InternalError constructs a 500 internal_error APIError.
func InternalError(message string) *APIError {
	return NewError(http.StatusInternalServerError, "internal_error", message)
}

// AuditScope captures the dynamic audit target populated by an audited handler.
type AuditScope struct {
	Target string
}

// SetTarget records the target identifier emitted in the audit log entry.
func (s *AuditScope) SetTarget(target string) {
	if s != nil {
		s.Target = target
	}
}

// Auditor emits a structured audit log entry for an administrative mutation.
type Auditor func(w http.ResponseWriter, r *http.Request, principal identity.Principal, action, target string, status int)

// ErrorMapper translates domain errors into HTTP error responses, returning the
// written HTTP status code and true when handled.
type ErrorMapper func(w http.ResponseWriter, err error) (status int, handled bool)

// ExtractBearerToken parses an HTTP Authorization header carrying a Bearer token.
func ExtractBearerToken(authHeader string) (string, bool) {
	return httputil.ExtractBearerToken(authHeader)
}

// WriteJSON marshals payload as UTF-8 JSON and writes status and body to w.
func WriteJSON(w http.ResponseWriter, status int, payload any) {
	httputil.WriteJSON(w, status, payload)
}

// WriteError writes a canonical ErrorEnvelope JSON response.
func WriteError(w http.ResponseWriter, status int, code, message string) {
	WriteJSON(w, status, ErrorEnvelope{
		Error: ErrorDetail{
			Code:    code,
			Message: message,
		},
	})
}

// DecodeJSONBody reads up to MaxJSONBodyBytes from r.Body and unmarshals JSON into dst.
// When allowEmpty is true, nil or whitespace-only bodies return nil without modifying dst.
func DecodeJSONBody(w http.ResponseWriter, r *http.Request, dst any, allowEmpty bool) error {
	return httputil.DecodeJSONBody(w, r, dst, MaxJSONBodyBytes, allowEmpty)
}

// ParsePositiveID parses a strictly positive base-10 int64 identifier.
func ParsePositiveID(raw string) (int64, bool) {
	return httputil.ParsePositiveID(raw)
}

// ParseIntQuery parses an optional integer query parameter and clamps it into [minVal, maxVal].
func ParseIntQuery(r *http.Request, name string, defaultVal, minVal, maxVal int) (int, bool) {
	return httputil.ParseIntQueryClamped(r, name, defaultVal, minVal, maxVal)
}

func writeDecodedError(w http.ResponseWriter, err error, badReqMsg string) int {
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		WriteError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body too large")
		return http.StatusRequestEntityTooLarge
	}
	if badReqMsg == "" {
		badReqMsg = "invalid JSON payload"
	}
	WriteError(w, http.StatusBadRequest, "invalid_request", badReqMsg)
	return http.StatusBadRequest
}

func writeMappedError(w http.ResponseWriter, mapper ErrorMapper, err error) int {
	if errors.Is(err, context.Canceled) {
		return 0
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		for k, v := range apiErr.Headers {
			w.Header().Set(k, v)
		}
		status := apiErr.Status
		if status == 0 {
			status = http.StatusInternalServerError
		}
		code := apiErr.Code
		if code == "" {
			code = "internal_error"
		}
		WriteError(w, status, code, apiErr.Message)
		return status
	}
	if mapper != nil {
		if status, ok := mapper(w, err); ok {
			return status
		}
	}
	WriteError(w, http.StatusInternalServerError, "internal_error", "internal server error")
	return http.StatusInternalServerError
}
