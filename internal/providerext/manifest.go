// Package providerext implements an SSRF-hardened declarative metadata provider
// extension engine backed by strict manifest validation, safe template expansion,
// bounded JSON path extraction, and public-IP-only DNS-pinned HTTP transport.
package providerext

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/netip"
	"strings"
)

const (
	// ManifestVersion is the only supported declarative provider manifest schema version.
	ManifestVersion = "goby.provider.v1"

	// MaxManifestBytes caps the raw serialized size of a provider manifest (64 KiB).
	MaxManifestBytes = 64 << 10

	// Manifest structural limits.
	MaxIDLength           = 64
	MaxNameLength         = 128
	MaxAllowedHosts       = 4
	MaxSecrets            = 4
	MaxSecretNameLength   = 64
	MinRateLimitPerSecond = 0.1
	MaxRateLimitPerSecond = 10.0
	MaxPathTemplateLength = 256
	MaxQueryParams        = 16
	MaxQueryKeyLength     = 64
	MaxQueryValueLength   = 256
	MaxHeaderTemplates    = 8
	MaxHeaderKeyLength    = 64
	MaxHeaderValueLength  = 512
	MaxJSONPathLength     = 128
	MaxJSONPathDepth      = 16
	MaxJSONPathItems      = 64
)

// ErrInvalidManifest is the sentinel error wrapped by all ValidationError values.
var ErrInvalidManifest = errors.New("invalid provider manifest")

// ProviderKind classifies the capability offered by a declarative provider.
type ProviderKind string

const (
	KindMetadata  ProviderKind = "metadata"
	KindImages    ProviderKind = "images"
	KindSubtitles ProviderKind = "subtitles"
)

// ValidationError describes a specific schema or security policy violation in a Manifest.
type ValidationError struct {
	Field   string
	Message string
}

func (e *ValidationError) Error() string {
	if e.Field == "" {
		return "manifest validation error: " + e.Message
	}
	return fmt.Sprintf("manifest validation error (%s): %s", e.Field, e.Message)
}

// Unwrap allows errors.Is(err, ErrInvalidManifest) checks on typed ValidationError values.
func (e *ValidationError) Unwrap() error {
	return ErrInvalidManifest
}

func validationErr(field, msg string) error {
	return &ValidationError{Field: field, Message: msg}
}

// Manifest declares an HTTP GET-only external metadata provider and its field mappings.
type Manifest struct {
	Version            string        `json:"version"`
	ID                 string        `json:"id"`
	Name               string        `json:"name"`
	Kind               ProviderKind  `json:"kind"`
	AllowedHosts       []string      `json:"allowed_hosts"`
	RateLimitPerSecond float64       `json:"rate_limit_per_second"`
	Secrets            []string      `json:"secrets,omitempty"`
	Search             *EndpointSpec `json:"search,omitempty"`
	Detail             *EndpointSpec `json:"detail,omitempty"`
}

// EndpointSpec defines a single GET request template and JSON extraction mapping.
type EndpointSpec struct {
	Method          string            `json:"method"`
	Host            string            `json:"host"`
	PathTemplate    string            `json:"path_template"`
	QueryTemplates  map[string]string `json:"query_templates,omitempty"`
	HeaderTemplates map[string]string `json:"header_templates,omitempty"`
	ResultsPath     string            `json:"results_path,omitempty"`
	Mapping         FieldMapping      `json:"mapping"`
}

// FieldMapping maps provider JSON response paths to normalized metadata fields.
type FieldMapping struct {
	ExternalID    string `json:"external_id,omitempty"`
	Title         string `json:"title,omitempty"`
	OriginalTitle string `json:"original_title,omitempty"`
	Overview      string `json:"overview,omitempty"`
	Year          string `json:"year,omitempty"`
	Rating        string `json:"rating,omitempty"`
	Genres        string `json:"genres,omitempty"`
	Tags          string `json:"tags,omitempty"`
	PosterURL     string `json:"poster_url,omitempty"`
	BackdropURL   string `json:"backdrop_url,omitempty"`
}

var forbiddenHeaders = map[string]bool{
	"host":                true,
	"cookie":              true,
	"content-length":      true,
	"transfer-encoding":   true,
	"connection":          true,
	"upgrade":             true,
	"proxy-authorization": true,
	"proxy-connection":    true,
	"te":                  true,
	"trailer":             true,
}

var forbiddenHostSuffixes = []string{
	".localhost",
	".local",
	".internal",
	".localdomain",
	".arpa",
	".lan",
	".corp",
	".home",
}

// ParseManifest strictly decodes and validates a JSON provider manifest.
func ParseManifest(raw []byte) (Manifest, error) {
	if len(raw) == 0 {
		return Manifest{}, validationErr("", "manifest payload is empty")
	}
	if len(raw) > MaxManifestBytes {
		return Manifest{}, validationErr("", fmt.Sprintf("manifest exceeds %d bytes", MaxManifestBytes))
	}

	var m Manifest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return Manifest{}, validationErr("", "invalid JSON: "+err.Error())
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return Manifest{}, validationErr("", "unexpected trailing data after manifest JSON")
	}
	if err := m.Validate(); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

// Validate enforces all schema, security, and SSRF policy invariants on the Manifest.
func (m Manifest) Validate() error {
	if m.Version != ManifestVersion {
		return validationErr("version", fmt.Sprintf("must equal %q", ManifestVersion))
	}
	if err := validateProviderID(m.ID); err != nil {
		return err
	}
	if err := validateProviderName(m.Name); err != nil {
		return err
	}
	switch m.Kind {
	case KindMetadata, KindImages, KindSubtitles:
	default:
		return validationErr("kind", "must be one of metadata, images, subtitles")
	}

	if len(m.AllowedHosts) == 0 || len(m.AllowedHosts) > MaxAllowedHosts {
		return validationErr("allowed_hosts", fmt.Sprintf("must contain between 1 and %d hosts", MaxAllowedHosts))
	}
	allowedSet := make(map[string]struct{}, len(m.AllowedHosts))
	for i, host := range m.AllowedHosts {
		if err := validateAllowedHost(host); err != nil {
			return validationErr(fmt.Sprintf("allowed_hosts[%d]", i), err.Error())
		}
		if _, dup := allowedSet[host]; dup {
			return validationErr(fmt.Sprintf("allowed_hosts[%d]", i), "duplicate host "+host)
		}
		allowedSet[host] = struct{}{}
	}

	if math.IsNaN(m.RateLimitPerSecond) || math.IsInf(m.RateLimitPerSecond, 0) ||
		m.RateLimitPerSecond < MinRateLimitPerSecond || m.RateLimitPerSecond > MaxRateLimitPerSecond {
		return validationErr("rate_limit_per_second", fmt.Sprintf("must be between %.1f and %.1f", MinRateLimitPerSecond, MaxRateLimitPerSecond))
	}

	if len(m.Secrets) > MaxSecrets {
		return validationErr("secrets", fmt.Sprintf("must declare at most %d secrets", MaxSecrets))
	}
	declaredSecrets := make(map[string]struct{}, len(m.Secrets))
	for i, name := range m.Secrets {
		if !isValidSecretName(name) {
			return validationErr(fmt.Sprintf("secrets[%d]", i), "must be lowercase ASCII identifier [a-z0-9][a-z0-9_-]* (max 64 chars)")
		}
		if _, dup := declaredSecrets[name]; dup {
			return validationErr(fmt.Sprintf("secrets[%d]", i), "duplicate secret name "+name)
		}
		declaredSecrets[name] = struct{}{}
	}

	if m.Search == nil && m.Detail == nil {
		return validationErr("", "at least one of search or detail endpoint must be configured")
	}
	if m.Search != nil {
		if err := validateEndpoint("search", m.Search, allowedSet, declaredSecrets); err != nil {
			return err
		}
	}
	if m.Detail != nil {
		if err := validateEndpoint("detail", m.Detail, allowedSet, declaredSecrets); err != nil {
			return err
		}
	}
	return nil
}

func (m Manifest) clone() Manifest {
	cp := m
	if m.AllowedHosts != nil {
		cp.AllowedHosts = append([]string(nil), m.AllowedHosts...)
	}
	if m.Secrets != nil {
		cp.Secrets = append([]string(nil), m.Secrets...)
	}
	if m.Search != nil {
		cp.Search = m.Search.clone()
	}
	if m.Detail != nil {
		cp.Detail = m.Detail.clone()
	}
	return cp
}

func (e *EndpointSpec) clone() *EndpointSpec {
	if e == nil {
		return nil
	}
	cp := *e
	if e.QueryTemplates != nil {
		cp.QueryTemplates = make(map[string]string, len(e.QueryTemplates))
		for k, v := range e.QueryTemplates {
			cp.QueryTemplates[k] = v
		}
	}
	if e.HeaderTemplates != nil {
		cp.HeaderTemplates = make(map[string]string, len(e.HeaderTemplates))
		for k, v := range e.HeaderTemplates {
			cp.HeaderTemplates[k] = v
		}
	}
	return &cp
}

func validateProviderID(id string) error {
	if len(id) == 0 || len(id) > MaxIDLength {
		return validationErr("id", fmt.Sprintf("must be 1..%d characters", MaxIDLength))
	}
	if id[0] == '-' || id[len(id)-1] == '-' {
		return validationErr("id", "must not start or end with '-'")
	}
	prevHyphen := false
	for i := 0; i < len(id); i++ {
		c := id[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isLower && !isDigit && c != '-' {
			return validationErr("id", "must contain only lowercase ASCII kebab-case [a-z0-9-]")
		}
		if c == '-' {
			if prevHyphen {
				return validationErr("id", "must not contain consecutive hyphens")
			}
			prevHyphen = true
		} else {
			prevHyphen = false
		}
	}
	return nil
}

func validateProviderName(name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || len(name) > MaxNameLength {
		return validationErr("name", fmt.Sprintf("must be non-empty and at most %d bytes", MaxNameLength))
	}
	if hasControlChar(name) {
		return validationErr("name", "must not contain control characters")
	}
	return nil
}

func validateAllowedHost(host string) error {
	if host == "" || len(host) > 253 {
		return errors.New("must be a non-empty DNS hostname (max 253 chars)")
	}
	if strings.Contains(host, "://") {
		return errors.New("must not include URL scheme")
	}
	if strings.ContainsAny(host, "*:/?#\\@ \t\r\n[]") || hasControlChar(host) {
		return errors.New("must be a plain hostname without wildcards, ports, paths, or whitespace")
	}
	if host != strings.ToLower(host) {
		return errors.New("must be lowercase ASCII")
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return errors.New("IP literals are forbidden")
	}
	if host == "localhost" {
		return errors.New("localhost is forbidden")
	}
	for _, suffix := range forbiddenHostSuffixes {
		if strings.HasSuffix(host, suffix) {
			return fmt.Errorf("private/reserved host suffix %q is forbidden", suffix)
		}
	}
	if strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") {
		return errors.New("must not start or end with '.'")
	}
	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return errors.New("must be a fully-qualified public DNS hostname")
	}
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return errors.New("invalid DNS label length")
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return errors.New("DNS label must not start or end with '-'")
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
				return errors.New("must contain only lowercase ASCII DNS characters")
			}
		}
	}
	tld := labels[len(labels)-1]
	if len(tld) < 2 || isAllDigits(tld) {
		return errors.New("invalid top-level domain")
	}
	return nil
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isValidSecretName(name string) bool {
	if len(name) == 0 || len(name) > MaxSecretNameLength {
		return false
	}
	first := name[0]
	if !((first >= 'a' && first <= 'z') || (first >= '0' && first <= '9')) {
		return false
	}
	for i := 1; i < len(name); i++ {
		c := name[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func validateEndpoint(prefix string, ep *EndpointSpec, allowedHosts map[string]struct{}, declaredSecrets map[string]struct{}) error {
	if ep.Method != http.MethodGet {
		return validationErr(prefix+".method", "only GET method is allowed")
	}
	if _, ok := allowedHosts[ep.Host]; !ok {
		return validationErr(prefix+".host", "must be listed in allowed_hosts")
	}
	if err := validatePathTemplate(prefix+".path_template", ep.PathTemplate, declaredSecrets); err != nil {
		return err
	}
	if len(ep.QueryTemplates) > MaxQueryParams {
		return validationErr(prefix+".query_templates", fmt.Sprintf("must have at most %d parameters", MaxQueryParams))
	}
	for k, v := range ep.QueryTemplates {
		if len(k) == 0 || len(k) > MaxQueryKeyLength || hasControlChar(k) || strings.ContainsAny(k, " \t=&?#") {
			return validationErr(prefix+".query_templates", fmt.Sprintf("invalid query parameter name %q", k))
		}
		if len(v) > MaxQueryValueLength || hasControlChar(v) {
			return validationErr(prefix+".query_templates."+k, fmt.Sprintf("value must be <= %d bytes without control characters", MaxQueryValueLength))
		}
		if err := validateTemplatePlaceholders(v, declaredSecrets); err != nil {
			return validationErr(prefix+".query_templates."+k, err.Error())
		}
	}

	if len(ep.HeaderTemplates) > MaxHeaderTemplates {
		return validationErr(prefix+".header_templates", fmt.Sprintf("must have at most %d headers", MaxHeaderTemplates))
	}
	for k, v := range ep.HeaderTemplates {
		if !isValidHeaderName(k) {
			return validationErr(prefix+".header_templates", fmt.Sprintf("invalid header name %q", k))
		}
		if forbiddenHeaders[strings.ToLower(k)] {
			return validationErr(prefix+".header_templates", fmt.Sprintf("header %q is forbidden", k))
		}
		if len(v) > MaxHeaderValueLength || hasControlChar(v) {
			return validationErr(prefix+".header_templates."+k, fmt.Sprintf("value must be <= %d bytes without control characters", MaxHeaderValueLength))
		}
		if err := validateTemplatePlaceholders(v, declaredSecrets); err != nil {
			return validationErr(prefix+".header_templates."+k, err.Error())
		}
	}

	if ep.ResultsPath != "" {
		if err := ValidateJSONPath(ep.ResultsPath); err != nil {
			return validationErr(prefix+".results_path", err.Error())
		}
	}
	if err := validateFieldMapping(prefix+".mapping", ep.Mapping); err != nil {
		return err
	}
	return nil
}

func validatePathTemplate(field, tpl string, declaredSecrets map[string]struct{}) error {
	if !strings.HasPrefix(tpl, "/") {
		return validationErr(field, "must start with '/'")
	}
	if len(tpl) > MaxPathTemplateLength {
		return validationErr(field, fmt.Sprintf("must be at most %d bytes", MaxPathTemplateLength))
	}
	if hasControlChar(tpl) || strings.ContainsAny(tpl, " \t?#\\") {
		return validationErr(field, "must not contain whitespace, control characters, '?', '#', or '\\'")
	}
	for _, seg := range strings.Split(tpl[1:], "/") {
		if seg == "." || seg == ".." {
			return validationErr(field, "must not contain dot path traversal segments")
		}
	}
	if err := validateTemplatePlaceholders(tpl, declaredSecrets); err != nil {
		return validationErr(field, err.Error())
	}
	return nil
}

func validateFieldMapping(prefix string, fm FieldMapping) error {
	fields := []struct {
		name string
		path string
	}{
		{"external_id", fm.ExternalID},
		{"title", fm.Title},
		{"original_title", fm.OriginalTitle},
		{"overview", fm.Overview},
		{"year", fm.Year},
		{"rating", fm.Rating},
		{"genres", fm.Genres},
		{"tags", fm.Tags},
		{"poster_url", fm.PosterURL},
		{"backdrop_url", fm.BackdropURL},
	}
	mapped := 0
	for _, f := range fields {
		if f.path == "" {
			continue
		}
		mapped++
		if err := ValidateJSONPath(f.path); err != nil {
			return validationErr(prefix+"."+f.name, err.Error())
		}
	}
	if mapped == 0 {
		return validationErr(prefix, "at least one field mapping must be defined")
	}
	return nil
}

func isValidHeaderName(name string) bool {
	if len(name) == 0 || len(name) > MaxHeaderKeyLength {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !isHTTPTokenChar(c) {
			return false
		}
	}
	return true
}

func isHTTPTokenChar(c byte) bool {
	if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
		return true
	}
	switch c {
	case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	default:
		return false
	}
}

func hasControlChar(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}
