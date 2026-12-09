// Package httperr provides a pure-stdlib declarative HTTP domain error mapping
// engine, wire error envelope writers (native JSON and Emby JSON/plain-text),
// and bounded request-body decoding and route classification helpers.
package httperr

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
)

// IsEmbyPath reports whether r targets the /emby/ compatibility namespace.
func IsEmbyPath(r *http.Request) bool {
	return r != nil && r.URL != nil && len(r.URL.Path) >= 6 && r.URL.Path[:6] == "/emby/"
}

// EmbyTextError writes a plain-text error response preserving the exact Emby
// wire contract (no trailing newline and no charset parameter).
func EmbyTextError(w http.ResponseWriter, r *http.Request, status int, message string) {
	w.Header().Set("Content-Type", "text/plain")
	w.Header().Set("Content-Length", strconv.Itoa(len(message)))
	w.WriteHeader(status)
	if r == nil || r.Method != http.MethodHead {
		_, _ = w.Write([]byte(message))
	}
}

// WriteJSON writes value as UTF-8 JSON with the given HTTP status code.
func WriteJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

// WriteAPIError writes a structured JSON API error response using the Emby
// ResponseStatus envelope on /emby/ routes and the native Error + RequestId
// envelope elsewhere.
func WriteAPIError(w http.ResponseWriter, r *http.Request, status int, code, message, requestID string) {
	if IsEmbyPath(r) {
		WriteJSON(w, status, map[string]any{
			"ResponseStatus": map[string]string{
				"ErrorCode": code,
				"Message":   message,
			},
		})
		return
	}
	WriteJSON(w, status, map[string]any{
		"Error": map[string]string{
			"Code":    code,
			"Message": message,
		},
		"RequestId": requestID,
	})
}

// WriteFieldError writes a 400 invalid_input native JSON error with per-field
// validation details.
func WriteFieldError(w http.ResponseWriter, message string, fields map[string]string, requestID string) {
	WriteJSON(w, http.StatusBadRequest, map[string]any{
		"Error": map[string]any{
			"Code":    "invalid_input",
			"Message": message,
			"Fields":  fields,
		},
		"RequestId": requestID,
	})
}

// Rule maps one or more sentinel errors (or a custom predicate) to an HTTP
// error response. When Code is empty, Respond renders a plain-text Emby error
// response instead of a structured JSON API error.
type Rule struct {
	Targets    []error
	MatchFn    func(error) bool
	Status     int
	Code       string
	Message    string
	RetryAfter string
}

// NewRule constructs a declarative Rule matching any of targets via errors.Is.
func NewRule(status int, code, message string, targets ...error) Rule {
	return Rule{
		Targets: targets,
		Status:  status,
		Code:    code,
		Message: message,
	}
}

// NewRetryRule constructs a declarative Rule that also emits a Retry-After header.
func NewRetryRule(retryAfter string, status int, code, message string, targets ...error) Rule {
	return Rule{
		Targets:    targets,
		Status:     status,
		Code:       code,
		Message:    message,
		RetryAfter: retryAfter,
	}
}

// NewEmbyTextRule constructs a declarative Rule that renders a plain-text Emby
// error response when any of targets matches.
func NewEmbyTextRule(status int, message string, targets ...error) Rule {
	return Rule{
		Targets: targets,
		Status:  status,
		Message: message,
	}
}

// RuleFunc constructs a declarative Rule matched by predicate.
func RuleFunc(predicate func(error) bool, status int, code, message string) Rule {
	return Rule{
		MatchFn: predicate,
		Status:  status,
		Code:    code,
		Message: message,
	}
}

// Matches reports whether rule matches err.
func (rule Rule) Matches(err error) bool {
	if err == nil {
		return false
	}
	if rule.MatchFn != nil {
		return rule.MatchFn(err)
	}
	return MatchesAny(err, rule.Targets...)
}

// MatchesAny reports whether err matches any non-nil target via errors.Is.
func MatchesAny(err error, targets ...error) bool {
	if err == nil {
		return false
	}
	for _, target := range targets {
		if target != nil && errors.Is(err, target) {
			return true
		}
	}
	return false
}

// IsRequestCanceled reports whether err represents request context cancellation
// while the HTTP request's own context has already been canceled.
func IsRequestCanceled(r *http.Request, err error) bool {
	return r != nil && errors.Is(err, context.Canceled) && r.Context().Err() != nil
}

// Match returns the first Rule in rules that matches err.
func Match(err error, rules []Rule) (Rule, bool) {
	if err == nil {
		return Rule{}, false
	}
	for _, rule := range rules {
		if rule.Matches(err) {
			return rule, true
		}
	}
	return Rule{}, false
}

// Respond writes an error response for the first matching rule in rules and
// reports whether err was handled.
func Respond(w http.ResponseWriter, r *http.Request, err error, rules []Rule, requestID string) bool {
	rule, ok := Match(err, rules)
	if !ok {
		return false
	}
	if rule.RetryAfter != "" {
		w.Header().Set("Retry-After", rule.RetryAfter)
	}
	if rule.Code == "" {
		EmbyTextError(w, r, rule.Status, rule.Message)
	} else {
		WriteAPIError(w, r, rule.Status, rule.Code, rule.Message, requestID)
	}
	return true
}

// RespondWithFallback writes the first matching rule in rules or falls back to
// writing a structured API error with status, code, and message.
func RespondWithFallback(w http.ResponseWriter, r *http.Request, err error, rules []Rule, requestID string, status int, code, message string) {
	if Respond(w, r, err, rules, requestID) {
		return
	}
	WriteAPIError(w, r, status, code, message, requestID)
}

// Mapper binds an ordered slice of Rules with an optional request-ID extractor
// for reusable HTTP error mapping.
type Mapper struct {
	Rules       []Rule
	RequestIDOf func(*http.Request) string
}

// NewMapper constructs a Mapper with an optional requestIDOf callback and rules.
func NewMapper(requestIDOf func(*http.Request) string, rules ...Rule) Mapper {
	return Mapper{
		Rules:       rules,
		RequestIDOf: requestIDOf,
	}
}

func (m Mapper) requestID(r *http.Request) string {
	if m.RequestIDOf == nil || r == nil {
		return ""
	}
	return m.RequestIDOf(r)
}

// Match returns the first Rule in m.Rules that matches err.
func (m Mapper) Match(err error) (Rule, bool) {
	return Match(err, m.Rules)
}

// Respond writes the first matching rule in m.Rules and reports whether err was handled.
func (m Mapper) Respond(w http.ResponseWriter, r *http.Request, err error) bool {
	return Respond(w, r, err, m.Rules, m.requestID(r))
}

// RespondWithFallback writes the first matching rule in m.Rules or falls back
// to a structured API error response.
func (m Mapper) RespondWithFallback(w http.ResponseWriter, r *http.Request, err error, status int, code, message string) {
	RespondWithFallback(w, r, err, m.Rules, m.requestID(r), status, code, message)
}
