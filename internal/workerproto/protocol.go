// Package workerproto defines the stateless HTTP wire protocol, mutual
// HMAC-SHA256 request authentication, worker registry/scheduler, and hardened
// HTTP client for remote Goby transcode and media-analysis workers.
//
// This package is strictly stdlib-only with zero OS, database, or internal
// domain dependencies.
package workerproto

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// ProtocolVersion identifies the wire contract spoken between Goby and
	// remote transcode/analysis workers.
	ProtocolVersion = "goby.worker.v1"

	// MaxIDLength caps wire identifiers such as WorkerID, LeaseID, and ItemID.
	MaxIDLength = 128
	// MaxCodecNameLength caps encoder, decoder, and backend identifier strings.
	MaxCodecNameLength = 64
	// MaxErrorCodeLength caps bounded error codes reported by workers.
	MaxErrorCodeLength = 128
	// MaxURLLength caps HTTP/HTTPS URLs carried on the wire.
	MaxURLLength = 2048
	// MaxSourceTicketLength caps signed media access tickets carried on dispatch.
	MaxSourceTicketLength = 4096
	// MaxPlanJSONBytes caps the serialized execution plan attached to a job.
	MaxPlanJSONBytes = 256 * 1024
	// MaxSlotCount caps per-worker encode or analysis slot capacities.
	MaxSlotCount = 4096
	// MaxBackendCount caps the number of declared hardware backends per worker.
	MaxBackendCount = 16
	// MaxCodecListCount caps the number of declared encoders or decoders per worker.
	MaxCodecListCount = 256
	// MaxLoadAverage caps reported system load averages to reject bogus values.
	MaxLoadAverage = 1e6
)

var (
	// ErrInvalidProtocolVersion is returned when a registration declares an
	// unsupported protocol version.
	ErrInvalidProtocolVersion = errors.New("workerproto: unsupported protocol version")
	// ErrInvalidField is returned when a wire field fails structural or bounds validation.
	ErrInvalidField = errors.New("workerproto: invalid field")
	// ErrInvalidURL is returned when a wire URL violates scheme or component rules.
	ErrInvalidURL = errors.New("workerproto: invalid URL")
	// ErrUnknownJobKind is returned when a JobKind is not recognized.
	ErrUnknownJobKind = errors.New("workerproto: unknown job kind")
	// ErrUnknownJobState is returned when a JobState is not recognized.
	ErrUnknownJobState = errors.New("workerproto: unknown job state")
	// ErrUnknownBackend is returned when a hardware backend identifier is not recognized.
	ErrUnknownBackend = errors.New("workerproto: unknown hardware backend")
)

// JobKind identifies the class of work executed by a remote worker.
type JobKind string

const (
	JobKindTranscode JobKind = "transcode"
	JobKindAnalysis  JobKind = "analysis"
)

// Valid reports whether k is a supported JobKind.
func (k JobKind) Valid() bool {
	return k == JobKindTranscode || k == JobKindAnalysis
}

// JobState represents the lifecycle state of a remote worker lease.
type JobState string

const (
	JobStateQueued    JobState = "queued"
	JobStateRunning   JobState = "running"
	JobStateCompleted JobState = "completed"
	JobStateFailed    JobState = "failed"
	JobStateCanceled  JobState = "canceled"
)

// Valid reports whether s is a supported JobState.
func (s JobState) Valid() bool {
	switch s {
	case JobStateQueued, JobStateRunning, JobStateCompleted, JobStateFailed, JobStateCanceled:
		return true
	default:
		return false
	}
}

// Terminal reports whether s is a terminal job state.
func (s JobState) Terminal() bool {
	return s == JobStateCompleted || s == JobStateFailed || s == JobStateCanceled
}

// Supported hardware acceleration backends advertised by workers.
const (
	BackendVAAPI    = "vaapi"
	BackendQSV      = "qsv"
	BackendNVENC    = "nvenc"
	BackendVulkan   = "vulkan"
	BackendSoftware = "software"
)

// ValidBackend reports whether backend is a supported hardware backend identifier.
func ValidBackend(backend string) bool {
	switch backend {
	case BackendVAAPI, BackendQSV, BackendNVENC, BackendVulkan, BackendSoftware:
		return true
	default:
		return false
	}
}

// HardwareCapabilities describes a remote worker's media acceleration backends,
// available FFmpeg codecs, and concurrency slot limits.
type HardwareCapabilities struct {
	Backends         []string `json:"backends"`
	Encoders         []string `json:"encoders,omitempty"`
	Decoders         []string `json:"decoders,omitempty"`
	MaxEncodeSlots   int      `json:"max_encode_slots"`
	MaxAnalysisSlots int      `json:"max_analysis_slots"`
	FFmpegSHA256     string   `json:"ffmpeg_sha256,omitempty"`
}

// Clone returns a deep copy of c with independent backing slices.
func (c HardwareCapabilities) Clone() HardwareCapabilities {
	out := c
	if c.Backends != nil {
		out.Backends = append([]string(nil), c.Backends...)
	}
	if c.Encoders != nil {
		out.Encoders = append([]string(nil), c.Encoders...)
	}
	if c.Decoders != nil {
		out.Decoders = append([]string(nil), c.Decoders...)
	}
	return out
}

// HasBackend reports whether c advertises the given backend.
func (c HardwareCapabilities) HasBackend(backend string) bool {
	for _, b := range c.Backends {
		if b == backend {
			return true
		}
	}
	return false
}

// HasEncoder reports whether c advertises the given encoder.
func (c HardwareCapabilities) HasEncoder(encoder string) bool {
	for _, e := range c.Encoders {
		if e == encoder {
			return true
		}
	}
	return false
}

// HasDecoder reports whether c advertises the given decoder.
func (c HardwareCapabilities) HasDecoder(decoder string) bool {
	for _, d := range c.Decoders {
		if d == decoder {
			return true
		}
	}
	return false
}

// Validate checks bounds and vocabulary constraints on c.
func (c HardwareCapabilities) Validate() error {
	if c.MaxEncodeSlots < 0 || c.MaxEncodeSlots > MaxSlotCount {
		return fmt.Errorf("%w: max_encode_slots %d out of bounds [0, %d]", ErrInvalidField, c.MaxEncodeSlots, MaxSlotCount)
	}
	if c.MaxAnalysisSlots < 0 || c.MaxAnalysisSlots > MaxSlotCount {
		return fmt.Errorf("%w: max_analysis_slots %d out of bounds [0, %d]", ErrInvalidField, c.MaxAnalysisSlots, MaxSlotCount)
	}
	if len(c.Backends) > MaxBackendCount {
		return fmt.Errorf("%w: backends count %d exceeds limit %d", ErrInvalidField, len(c.Backends), MaxBackendCount)
	}
	seenBackends := make(map[string]struct{}, len(c.Backends))
	for _, b := range c.Backends {
		if !ValidBackend(b) {
			return fmt.Errorf("%w: %q", ErrUnknownBackend, b)
		}
		if _, dup := seenBackends[b]; dup {
			return fmt.Errorf("%w: duplicate backend %q", ErrInvalidField, b)
		}
		seenBackends[b] = struct{}{}
	}
	if err := validateCodecList("encoders", c.Encoders); err != nil {
		return err
	}
	if err := validateCodecList("decoders", c.Decoders); err != nil {
		return err
	}
	if c.FFmpegSHA256 != "" {
		if len(c.FFmpegSHA256) != 64 {
			return fmt.Errorf("%w: ffmpeg_sha256 must be 64 hex characters", ErrInvalidField)
		}
		if _, err := hex.DecodeString(c.FFmpegSHA256); err != nil {
			return fmt.Errorf("%w: ffmpeg_sha256 is not valid hex", ErrInvalidField)
		}
	}
	return nil
}

// WorkerRegistration registers a remote worker and its capabilities with Goby.
type WorkerRegistration struct {
	ProtocolVersion string               `json:"protocol_version"`
	WorkerID        string               `json:"worker_id"`
	BaseURL         string               `json:"base_url"`
	Capabilities    HardwareCapabilities `json:"capabilities"`
	RegisteredAt    time.Time            `json:"registered_at"`
}

// Validate enforces protocol version, identifier, BaseURL, and capability rules.
func (r WorkerRegistration) Validate() error {
	if r.ProtocolVersion != ProtocolVersion {
		return fmt.Errorf("%w: got %q, want %q", ErrInvalidProtocolVersion, r.ProtocolVersion, ProtocolVersion)
	}
	if err := validateIdentifier("worker_id", r.WorkerID); err != nil {
		return err
	}
	if err := validateBaseURL(r.BaseURL); err != nil {
		return err
	}
	return r.Capabilities.Validate()
}

// WorkerHeartbeat reports point-in-time worker utilization and health.
type WorkerHeartbeat struct {
	WorkerID       string    `json:"worker_id"`
	ActiveEncode   int       `json:"active_encode"`
	ActiveAnalysis int       `json:"active_analysis"`
	LoadAverage    float64   `json:"load_average"`
	Healthy        bool      `json:"healthy"`
	ObservedAt     time.Time `json:"observed_at"`
}

// Validate checks identifier, non-negative slot counts, and load bounds.
func (h WorkerHeartbeat) Validate() error {
	if err := validateIdentifier("worker_id", h.WorkerID); err != nil {
		return err
	}
	if h.ActiveEncode < 0 || h.ActiveEncode > MaxSlotCount {
		return fmt.Errorf("%w: active_encode %d out of bounds [0, %d]", ErrInvalidField, h.ActiveEncode, MaxSlotCount)
	}
	if h.ActiveAnalysis < 0 || h.ActiveAnalysis > MaxSlotCount {
		return fmt.Errorf("%w: active_analysis %d out of bounds [0, %d]", ErrInvalidField, h.ActiveAnalysis, MaxSlotCount)
	}
	if math.IsNaN(h.LoadAverage) || math.IsInf(h.LoadAverage, 0) || h.LoadAverage < 0 || h.LoadAverage > MaxLoadAverage {
		return fmt.Errorf("%w: load_average %v out of bounds [0, %v]", ErrInvalidField, h.LoadAverage, MaxLoadAverage)
	}
	return nil
}

// JobDispatchRequest dispatches a bounded transcode or media-analysis lease
// to a remote worker without exposing direct filesystem paths or raw credentials.
type JobDispatchRequest struct {
	LeaseID         string          `json:"lease_id"`
	Kind            JobKind         `json:"kind"`
	ItemID          string          `json:"item_id"`
	SourceURL       string          `json:"source_url"`
	SourceTicket    string          `json:"source_ticket,omitempty"`
	OutputUploadURL string          `json:"output_upload_url,omitempty"`
	RequiredBackend string          `json:"required_backend,omitempty"`
	RequiredEncoder string          `json:"required_encoder,omitempty"`
	PlanJSON        json.RawMessage `json:"plan_json,omitempty"`
	DeadlineUnix    int64           `json:"deadline_unix"`
}

// Validate checks all wire invariants on r.
func (r JobDispatchRequest) Validate() error {
	if err := validateIdentifier("lease_id", r.LeaseID); err != nil {
		return err
	}
	if !r.Kind.Valid() {
		return fmt.Errorf("%w: %q", ErrUnknownJobKind, r.Kind)
	}
	if err := validateIdentifier("item_id", r.ItemID); err != nil {
		return err
	}
	if err := validateTransferURL("source_url", r.SourceURL); err != nil {
		return err
	}
	if r.SourceTicket != "" {
		if len(r.SourceTicket) > MaxSourceTicketLength {
			return fmt.Errorf("%w: source_ticket exceeds %d bytes", ErrInvalidField, MaxSourceTicketLength)
		}
		if hasControlOrSpace(r.SourceTicket) {
			return fmt.Errorf("%w: source_ticket contains whitespace or control characters", ErrInvalidField)
		}
	}
	if r.OutputUploadURL != "" {
		if err := validateTransferURL("output_upload_url", r.OutputUploadURL); err != nil {
			return err
		}
	}
	if r.RequiredBackend != "" && !ValidBackend(r.RequiredBackend) {
		return fmt.Errorf("%w: %q", ErrUnknownBackend, r.RequiredBackend)
	}
	if r.RequiredEncoder != "" {
		if err := validateCodecName("required_encoder", r.RequiredEncoder); err != nil {
			return err
		}
	}
	if len(r.PlanJSON) > MaxPlanJSONBytes {
		return fmt.Errorf("%w: plan_json exceeds %d bytes", ErrInvalidField, MaxPlanJSONBytes)
	}
	if len(r.PlanJSON) > 0 && !json.Valid(r.PlanJSON) {
		return fmt.Errorf("%w: plan_json is not valid JSON", ErrInvalidField)
	}
	if r.DeadlineUnix < 0 {
		return fmt.Errorf("%w: deadline_unix must be non-negative", ErrInvalidField)
	}
	return nil
}

// JobStatusResponse reports the current state and progress of a dispatched lease.
type JobStatusResponse struct {
	LeaseID         string   `json:"lease_id"`
	WorkerID        string   `json:"worker_id"`
	State           JobState `json:"state"`
	ProgressPercent float64  `json:"progress_percent"`
	ErrorCode       string   `json:"error_code,omitempty"`
	UpdatedUnix     int64    `json:"updated_unix"`
}

// Validate checks state, progress bounds, identifier, and error-code limits.
func (s JobStatusResponse) Validate() error {
	if err := validateIdentifier("lease_id", s.LeaseID); err != nil {
		return err
	}
	if err := validateIdentifier("worker_id", s.WorkerID); err != nil {
		return err
	}
	if !s.State.Valid() {
		return fmt.Errorf("%w: %q", ErrUnknownJobState, s.State)
	}
	if math.IsNaN(s.ProgressPercent) || math.IsInf(s.ProgressPercent, 0) || s.ProgressPercent < 0 || s.ProgressPercent > 100 {
		return fmt.Errorf("%w: progress_percent %v out of bounds [0, 100]", ErrInvalidField, s.ProgressPercent)
	}
	if len(s.ErrorCode) > MaxErrorCodeLength {
		return fmt.Errorf("%w: error_code exceeds %d bytes", ErrInvalidField, MaxErrorCodeLength)
	}
	if hasControlChar(s.ErrorCode) {
		return fmt.Errorf("%w: error_code contains control characters", ErrInvalidField)
	}
	if s.UpdatedUnix < 0 {
		return fmt.Errorf("%w: updated_unix must be non-negative", ErrInvalidField)
	}
	return nil
}

func validateIdentifier(field, value string) error {
	if value == "" {
		return fmt.Errorf("%w: %s is required", ErrInvalidField, field)
	}
	if len(value) > MaxIDLength {
		return fmt.Errorf("%w: %s exceeds %d bytes", ErrInvalidField, field, MaxIDLength)
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		ok := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == ':'
		if !ok {
			return fmt.Errorf("%w: %s contains disallowed character %q", ErrInvalidField, field, c)
		}
	}
	return nil
}

func validateCodecList(field string, values []string) error {
	if len(values) > MaxCodecListCount {
		return fmt.Errorf("%w: %s count %d exceeds limit %d", ErrInvalidField, field, len(values), MaxCodecListCount)
	}
	seen := make(map[string]struct{}, len(values))
	for _, v := range values {
		if err := validateCodecName(field, v); err != nil {
			return err
		}
		if _, dup := seen[v]; dup {
			return fmt.Errorf("%w: duplicate entry %q in %s", ErrInvalidField, v, field)
		}
		seen[v] = struct{}{}
	}
	return nil
}

func validateCodecName(field, value string) error {
	if value == "" {
		return fmt.Errorf("%w: empty entry in %s", ErrInvalidField, field)
	}
	if len(value) > MaxCodecNameLength {
		return fmt.Errorf("%w: %s entry exceeds %d bytes", ErrInvalidField, field, MaxCodecNameLength)
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		ok := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.'
		if !ok {
			return fmt.Errorf("%w: %s entry %q contains disallowed character %q", ErrInvalidField, field, value, c)
		}
	}
	return nil
}

// validateBaseURL enforces strict HTTP/HTTPS validation for a worker BaseURL:
// no userinfo/credentials, no query string, no fragment, valid host and port,
// and no path traversal segments.
func validateBaseURL(raw string) error {
	u, err := parseStrictHTTPURL("base_url", raw)
	if err != nil {
		return err
	}
	if u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "?") {
		return fmt.Errorf("%w: base_url must not contain a query string", ErrInvalidURL)
	}
	if strings.Contains(u.Path, `\`) {
		return fmt.Errorf("%w: base_url path must not contain backslashes", ErrInvalidURL)
	}
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == ".." || seg == "." {
			return fmt.Errorf("%w: base_url path must not contain dot segments", ErrInvalidURL)
		}
	}
	return nil
}

// validateTransferURL validates HTTP/HTTPS URLs used for source media fetches
// or output uploads. Query strings are allowed (e.g. presigned endpoints), but
// credentials, fragments, non-HTTP schemes, and control characters are rejected.
func validateTransferURL(field, raw string) error {
	_, err := parseStrictHTTPURL(field, raw)
	return err
}

func parseStrictHTTPURL(field, raw string) (*url.URL, error) {
	if raw == "" {
		return nil, fmt.Errorf("%w: %s is required", ErrInvalidURL, field)
	}
	if len(raw) > MaxURLLength {
		return nil, fmt.Errorf("%w: %s exceeds %d bytes", ErrInvalidURL, field, MaxURLLength)
	}
	if hasControlOrSpace(raw) {
		return nil, fmt.Errorf("%w: %s contains whitespace or control characters", ErrInvalidURL, field)
	}
	if strings.Contains(raw, "#") {
		return nil, fmt.Errorf("%w: %s must not contain a fragment", ErrInvalidURL, field)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrInvalidURL, field, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("%w: %s scheme must be http or https", ErrInvalidURL, field)
	}
	if u.Opaque != "" {
		return nil, fmt.Errorf("%w: %s must not be opaque", ErrInvalidURL, field)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%w: %s must not contain credentials", ErrInvalidURL, field)
	}
	if u.Fragment != "" || u.RawFragment != "" {
		return nil, fmt.Errorf("%w: %s must not contain a fragment", ErrInvalidURL, field)
	}
	host := u.Hostname()
	if host == "" {
		return nil, fmt.Errorf("%w: %s must include a host", ErrInvalidURL, field)
	}
	if portStr := u.Port(); portStr != "" {
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			return nil, fmt.Errorf("%w: %s has invalid port %q", ErrInvalidURL, field, portStr)
		}
	} else if strings.HasSuffix(u.Host, ":") {
		return nil, fmt.Errorf("%w: %s has empty port", ErrInvalidURL, field)
	}
	// Reject host strings with embedded spaces or invalid IPv6 brackets.
	if _, _, err := net.SplitHostPort(u.Host); err != nil && strings.Contains(u.Host, ":") && !strings.HasPrefix(u.Host, "[") {
		return nil, fmt.Errorf("%w: %s has malformed host %q", ErrInvalidURL, field, u.Host)
	}
	return u, nil
}

func hasControlChar(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func hasControlOrSpace(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] <= 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}
