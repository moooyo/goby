package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/notificationjournal"
)

const (
	embyInvalidTokenMessage  = "Access token is invalid or expired."
	embyInvalidLoginMessage  = "Invalid username or password. Please try again."
	embyMissingClientMessage = "Value cannot be null. (Parameter 'appName')"
	embyMissingDeviceMessage = "Value cannot be null. (Parameter 'reportedDeviceId')"
)

// embyTextError preserves the authentication wire contract captured from Emby.
// http.Error cannot be used because it adds a newline and a charset parameter.
func embyTextError(w http.ResponseWriter, r *http.Request, status int, message string) {
	w.Header().Set("Content-Type", "text/plain")
	w.Header().Set("Content-Length", strconv.Itoa(len(message)))
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte(message))
	}
}

func jsonResponse(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func apiError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	if len(r.URL.Path) >= 6 && r.URL.Path[:6] == "/emby/" {
		jsonResponse(w, status, map[string]any{"ResponseStatus": map[string]string{"ErrorCode": code, "Message": message}})
		return
	}
	requestID, _ := r.Context().Value(requestIDKey).(string)
	jsonResponse(w, status, map[string]any{"Error": map[string]string{"Code": code, "Message": message}, "RequestId": requestID})
}

func apiFieldError(w http.ResponseWriter, r *http.Request, message string, fields map[string]string) {
	requestID, _ := r.Context().Value(requestIDKey).(string)
	jsonResponse(w, http.StatusBadRequest, map[string]any{
		"Error":     map[string]any{"Code": "invalid_input", "Message": message, "Fields": fields},
		"RequestId": requestID,
	})
}

func decodeBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	return decodeJSONBodyTypes(w, r, dst, false)
}

// decodeEmbyJSONBody accepts the JSON payload media types sent by the reference
// Web Client. Native administrator callers continue to use decodeBody.
func decodeEmbyJSONBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	return decodeJSONBodyTypes(w, r, dst, true)
}

func decodeJSONBodyTypes(w http.ResponseWriter, r *http.Request, dst any, allowPlainText bool) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || (allowPlainText && len(r.Header.Values("Content-Type")) != 1) ||
		(mediaType != "application/json" && (!allowPlainText || mediaType != "text/plain")) {
		message := "Use application/json for this request."
		if allowPlainText {
			message = "Use application/json or text/plain with a JSON body for this request."
		}
		apiError(w, r, 415, "unsupported_media_type", message)
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(dst); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			apiError(w, r, http.StatusRequestTimeout, "request_timeout", "The request body was not received within its time limit.")
			return false
		}
		apiError(w, r, 400, "invalid_json", "The request must contain a valid JSON object.")
		return false
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if errors.Is(err, context.DeadlineExceeded) {
			apiError(w, r, http.StatusRequestTimeout, "request_timeout", "The request body was not received within its time limit.")
			return false
		}
		apiError(w, r, 400, "invalid_json", "The request must contain exactly one JSON object.")
		return false
	}
	return true
}

// domainErrorRule maps one or more sentinel errors to an HTTP API response.
type domainErrorRule struct {
	targets []error
	status  int
	code    string
	message string
}

// matchDomainError returns the first rule whose targets match err via errors.Is.
func matchDomainError(err error, rules []domainErrorRule) (int, string, string, bool) {
	for _, rule := range rules {
		for _, target := range rule.targets {
			if errors.Is(err, target) {
				return rule.status, rule.code, rule.message, true
			}
		}
	}
	return 0, "", "", false
}

// writeMappedError writes an API error response for the first matching rule and
// reports whether err was handled.
func writeMappedError(w http.ResponseWriter, r *http.Request, err error, rules []domainErrorRule) bool {
	status, code, message, ok := matchDomainError(err, rules)
	if !ok {
		return false
	}
	apiError(w, r, status, code, message)
	return true
}

// writeLibraryError applies feature-specific domain error rules before falling
// back to the standard library error mapper.
func (s *Server) writeLibraryError(w http.ResponseWriter, r *http.Request, err error, rules []domainErrorRule) {
	if writeMappedError(w, r, err, rules) {
		return
	}
	s.libraryError(w, r, err)
}

var identityErrorRules = []domainErrorRule{
	{[]error{identity.ErrAlreadyInitialized}, http.StatusConflict, "already_initialized", "The server has already been initialized."},
	{[]error{identity.ErrInvalidInput}, http.StatusBadRequest, "invalid_input", "Check the name and password. The name must be unique and the password must meet the account requirements."},
	{[]error{identity.ErrNotFound}, http.StatusNotFound, "not_found", "The requested user was not found."},
	{[]error{notificationjournal.ErrCapacity}, http.StatusServiceUnavailable, "notification_capacity", "The notification backlog is full. Retry after it drains."},
	{[]error{notificationjournal.ErrJournal}, http.StatusServiceUnavailable, "notification_unavailable", "The notification journal is unavailable. Retry the operation later."},
}

func (s *Server) identityError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, identity.ErrInvalidCredentials) || errors.Is(err, identity.ErrUnauthorized) {
		if strings.HasPrefix(r.URL.Path, "/emby/") {
			embyTextError(w, r, http.StatusUnauthorized, embyInvalidTokenMessage)
			return
		}
		apiError(w, r, http.StatusUnauthorized, "invalid_credentials", "The credentials are invalid or no longer active.")
		return
	}
	if writeMappedError(w, r, err, identityErrorRules) {
		return
	}
	s.log.Error("identity operation failed", "request_id", r.Context().Value(requestIDKey))
	apiError(w, r, http.StatusInternalServerError, "internal_error", "The request could not be completed.")
}
