package server

import (
	"errors"
	"net/http"
	"strings"

	"github.com/moooyo/goby/internal/httperr"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/notificationjournal"
)

const (
	embyInvalidTokenMessage  = "Access token is invalid or expired."
	embyInvalidLoginMessage  = "Invalid username or password. Please try again."
	embyMissingClientMessage = "Value cannot be null. (Parameter 'appName')"
	embyMissingDeviceMessage = "Value cannot be null. (Parameter 'reportedDeviceId')"
)

func requestIDFromRequest(r *http.Request) string {
	if r == nil {
		return ""
	}
	requestID, _ := r.Context().Value(requestIDKey).(string)
	return requestID
}

// embyTextError preserves the authentication wire contract captured from Emby.
// http.Error cannot be used because it adds a newline and a charset parameter.
func embyTextError(w http.ResponseWriter, r *http.Request, status int, message string) {
	httperr.EmbyTextError(w, r, status, message)
}

func jsonResponse(w http.ResponseWriter, status int, value any) {
	httperr.WriteJSON(w, status, value)
}

func apiError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	httperr.WriteAPIError(w, r, status, code, message, requestIDFromRequest(r))
}

func apiFieldError(w http.ResponseWriter, r *http.Request, message string, fields map[string]string) {
	httperr.WriteFieldError(w, message, fields, requestIDFromRequest(r))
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
	return httperr.DecodeJSONBody(w, r, dst, httperr.DefaultJSONBodyLimit, allowPlainText, requestIDFromRequest(r))
}

// domainErrorRule maps one or more sentinel errors to an HTTP API response.
// When Code is empty, writeMappedError renders a plain-text Emby error response
// instead of a structured JSON API error.
type domainErrorRule = httperr.Rule

func errorRule(status int, code, message string, targets ...error) domainErrorRule {
	return httperr.NewRule(status, code, message, targets...)
}

func retryErrorRule(retryAfter string, status int, code, message string, targets ...error) domainErrorRule {
	return httperr.NewRetryRule(retryAfter, status, code, message, targets...)
}

func embyTextErrorRule(status int, message string, targets ...error) domainErrorRule {
	return httperr.NewEmbyTextRule(status, message, targets...)
}

func matchesAnyError(err error, targets ...error) bool {
	return httperr.MatchesAny(err, targets...)
}

func isIdentityAuthError(err error) bool {
	return errors.Is(err, identity.ErrUnauthorized) || errors.Is(err, identity.ErrInvalidCredentials)
}

func isRequestCanceled(r *http.Request, err error) bool {
	return httperr.IsRequestCanceled(r, err)
}

func embyFeatureForbiddenError(w http.ResponseWriter, r *http.Request, feature string) {
	actor, _ := r.Context().Value(principalKey).(identity.Principal)
	embyTextError(w, r, http.StatusForbidden, "User "+actor.User.Name+" does not have access to "+feature+" feature.")
}

func matchDomainErrorRule(err error, rules []domainErrorRule) (domainErrorRule, bool) {
	return httperr.Match(err, rules)
}

// matchDomainError returns the first rule whose targets match err via errors.Is.
func matchDomainError(err error, rules []domainErrorRule) (int, string, string, bool) {
	rule, ok := httperr.Match(err, rules)
	if !ok {
		return 0, "", "", false
	}
	return rule.Status, rule.Code, rule.Message, true
}

// writeMappedError writes an API error response for the first matching rule and
// reports whether err was handled.
func writeMappedError(w http.ResponseWriter, r *http.Request, err error, rules []domainErrorRule) bool {
	return httperr.Respond(w, r, err, rules, requestIDFromRequest(r))
}

// writeMappedErrorWithFallback writes the first matching rule or a fallback API error.
func writeMappedErrorWithFallback(w http.ResponseWriter, r *http.Request, err error, rules []domainErrorRule, status int, code, message string) {
	httperr.RespondWithFallback(w, r, err, rules, requestIDFromRequest(r), status, code, message)
}

// writeLibraryError applies feature-specific domain error rules before falling
// back to the standard library error mapper.
func (s *Server) writeLibraryError(w http.ResponseWriter, r *http.Request, err error, rules []domainErrorRule) {
	if writeMappedError(w, r, err, rules) {
		return
	}
	s.libraryError(w, r, err)
}

// writeIdentityError applies feature-specific domain error rules before falling
// back to the standard identity error mapper.
func (s *Server) writeIdentityError(w http.ResponseWriter, r *http.Request, err error, rules []domainErrorRule) {
	if writeMappedError(w, r, err, rules) {
		return
	}
	s.identityError(w, r, err)
}

func (s *Server) logInternalAPIError(w http.ResponseWriter, r *http.Request, logMessage, message string) {
	if s.log != nil {
		s.log.Error(logMessage, "request_id", r.Context().Value(requestIDKey))
	}
	apiError(w, r, http.StatusInternalServerError, "internal_error", message)
}

func (s *Server) logInternalEmbyTextError(w http.ResponseWriter, r *http.Request, logMessage, message string) {
	if s.log != nil {
		s.log.Error(logMessage, "request_id", r.Context().Value(requestIDKey))
	}
	embyTextError(w, r, http.StatusInternalServerError, message)
}

var identityErrorRules = []domainErrorRule{
	errorRule(http.StatusConflict, "already_initialized", "The server has already been initialized.", identity.ErrAlreadyInitialized),
	errorRule(http.StatusBadRequest, "invalid_input", "Check the name and password. The name must be unique and the password must meet the account requirements.", identity.ErrInvalidInput),
	errorRule(http.StatusNotFound, "not_found", "The requested user was not found.", identity.ErrNotFound),
	errorRule(http.StatusServiceUnavailable, "notification_capacity", "The notification backlog is full. Retry after it drains.", notificationjournal.ErrCapacity),
	errorRule(http.StatusServiceUnavailable, "notification_unavailable", "The notification journal is unavailable. Retry the operation later.", notificationjournal.ErrJournal),
}

func (s *Server) identityError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case isIdentityAuthError(err):
		if strings.HasPrefix(r.URL.Path, "/emby/") {
			embyTextError(w, r, http.StatusUnauthorized, embyInvalidTokenMessage)
			return
		}
		apiError(w, r, http.StatusUnauthorized, "invalid_credentials", "The credentials are invalid or no longer active.")
	case writeMappedError(w, r, err, identityErrorRules):
	default:
		s.logInternalAPIError(w, r, "identity operation failed", "The request could not be completed.")
	}
}
