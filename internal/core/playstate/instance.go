package playstate

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	// MinPlaybackID and MaxPlaybackID bound generated server-side playback
	// instance IDs to JS-safe positive int64 values (<= Number.MAX_SAFE_INTEGER)
	// while remaining strictly above small auto-increment auth_sessions.id values.
	// On the wire these are serialized as JSON strings (`json:"playback_id,string"`).
	MinPlaybackID int64 = 1 << 40       // 1_099_511_627_776
	MaxPlaybackID int64 = (1 << 53) - 1 // 9_007_199_254_740_991

	// CompletionEndToleranceMS is the documented tolerance near the logical end
	// of media for audio/container padding and frame-boundary alignment when
	// evaluating StopReasonCompleted.
	CompletionEndToleranceMS int64 = 2000
)

// Domain errors for RFC v6.0 ordered playback instances and admission.
var (
	ErrInvalidPlaybackID    = errors.New("playstate: invalid playback_id")
	ErrInvalidStopReason    = errors.New("playstate: invalid stop reason")
	ErrConcurrencyLimit     = errors.New("playstate: maximum concurrent playback instances reached")
	ErrAdmissionUnavailable = errors.New("playstate: strict admission store unavailable")
	ErrPlaybackTerminal     = errors.New("playstate: playback instance is already terminal")
	ErrPlaybackMismatch     = errors.New("playstate: playback instance principal, auth session, or item mismatch")
	ErrPlaybackNotFound     = errors.New("playstate: playback instance not found")
	ErrStaleIntentRevision  = errors.New("playstate: stale intent_revision for playback instance")
	ErrStaleStop            = errors.New("playstate: stale stop revision or event_seq for playback instance")
	ErrTerminalOpConflict   = errors.New("playstate: terminal_op_id already committed for a different playback instance")
)

// PlaybackState models the RFC v6.0 §7.4 playback instance lifecycle:
// planned -> presenting <-> paused/seeking/recovering -> terminal.
type PlaybackState string

const (
	PlaybackStatePlanned    PlaybackState = "planned"
	PlaybackStatePresenting PlaybackState = "presenting"
	PlaybackStatePaused     PlaybackState = "paused"
	PlaybackStateSeeking    PlaybackState = "seeking"
	PlaybackStateRecovering PlaybackState = "recovering"
	PlaybackStateTerminal   PlaybackState = "terminal"
)

// IsValid reports whether st is a recognized PlaybackState.
func (st PlaybackState) IsValid() bool {
	switch st {
	case PlaybackStatePlanned,
		PlaybackStatePresenting,
		PlaybackStatePaused,
		PlaybackStateSeeking,
		PlaybackStateRecovering,
		PlaybackStateTerminal:
		return true
	default:
		return false
	}
}

// IsActive reports whether st is a non-terminal active playback state.
func (st PlaybackState) IsActive() bool {
	return st.IsValid() && st != PlaybackStateTerminal
}

// NormalizePlaybackState normalizes a raw playback state, defaulting empty to
// presenting (or paused when paused is true).
func NormalizePlaybackState(raw PlaybackState, paused bool) PlaybackState {
	s := PlaybackState(strings.ToLower(strings.TrimSpace(string(raw))))
	if s.IsValid() {
		return s
	}
	if paused {
		return PlaybackStatePaused
	}
	return PlaybackStatePresenting
}

// StopReason classifies why a playback instance terminated.
// Only StopReasonNormal and StopReasonCompleted may auto-complete under the
// server completion policy; error, superseded, aborted, and expired never do.
type StopReason string

const (
	StopReasonNormal     StopReason = "normal"
	StopReasonCompleted  StopReason = "completed"
	StopReasonError      StopReason = "error"
	StopReasonSuperseded StopReason = "superseded"
	StopReasonAborted    StopReason = "aborted"
	StopReasonExpired    StopReason = "expired"
)

// NormalizeStopReason validates and normalizes a terminal stop reason.
// An empty string defaults to StopReasonNormal.
func NormalizeStopReason(raw string) (StopReason, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return StopReasonNormal, nil
	}
	r := StopReason(s)
	switch r {
	case StopReasonNormal,
		StopReasonCompleted,
		StopReasonError,
		StopReasonSuperseded,
		StopReasonAborted,
		StopReasonExpired:
		return r, nil
	default:
		return "", fmt.Errorf("%w: %q", ErrInvalidStopReason, raw)
	}
}

// AllowsAutoComplete reports whether this terminal reason is eligible for
// server-side watch auto-completion.
func (r StopReason) AllowsAutoComplete() bool {
	return r == StopReasonNormal || r == StopReasonCompleted
}

// ShouldAutoComplete evaluates the RFC v6.0 §7.4 completion policy against the
// server-confirmed logical duration and terminal reason:
//   - Failures, superseded actions, aborts, and expirations never auto-complete.
//   - Unknown/zero logical duration never auto-completes (preserves resume).
//   - StopReasonNormal requires position_ms >= 90% of logical_duration_ms.
//   - StopReasonCompleted requires >= 90%, or (>= 80% AND within CompletionEndToleranceMS
//     of logical_duration_ms) to accommodate padding and frame boundaries without
//     allowing truncated streams (e.g. 2s out of 8s) to false-complete.
func ShouldAutoComplete(reason StopReason, positionMS, logicalDurationMS int64) bool {
	if !reason.AllowsAutoComplete() || logicalDurationMS <= 0 || positionMS <= 0 {
		return false
	}
	pos := min(positionMS, logicalDurationMS)
	if pos*100 >= logicalDurationMS*90 {
		return true
	}
	if reason == StopReasonCompleted &&
		pos*100 >= logicalDurationMS*80 &&
		logicalDurationMS-pos <= CompletionEndToleranceMS {
		return true
	}
	return false
}

// ProgressRejectReason explains why an ordered progress observation was rejected
// before mutating active streams or playstate overlays.
type ProgressRejectReason string

const (
	RejectNone              ProgressRejectReason = ""
	RejectInvalidInput      ProgressRejectReason = "invalid_input"
	RejectUnknownPlayback   ProgressRejectReason = "unknown_playback"
	RejectPostTerminal      ProgressRejectReason = "post_terminal"
	RejectDuplicateSeq      ProgressRejectReason = "duplicate_seq"
	RejectStaleIntent       ProgressRejectReason = "stale_intent"
	RejectStalePlan         ProgressRejectReason = "stale_plan"
	RejectPrincipalMismatch ProgressRejectReason = "principal_mismatch"
	RejectSupersededOwner   ProgressRejectReason = "superseded_owner"
)

// NewPlaybackID generates a cryptographically random positive int64 playback
// instance ID in [MinPlaybackID, MaxPlaybackID].
func NewPlaybackID() (int64, error) {
	span := uint64(MaxPlaybackID - MinPlaybackID + 1)
	// Rejection-free uniform sampling over [0, span) using 64-bit crypto/rand.
	limit := ^uint64(0) - (^uint64(0) % span)
	var buf [8]byte
	for {
		if _, err := rand.Read(buf[:]); err != nil {
			return 0, fmt.Errorf("playstate: generate playback_id: %w", err)
		}
		v := binary.BigEndian.Uint64(buf[:])
		if v < limit {
			return MinPlaybackID + int64(v%span), nil
		}
	}
}

// FormatPlaybackID returns the canonical base-10 string representation of a
// positive playback ID (or "" if id <= 0).
func FormatPlaybackID(id int64) string {
	if id <= 0 {
		return ""
	}
	return strconv.FormatInt(id, 10)
}

// ParsePlaybackID parses a canonical base-10 positive int64 playback ID string.
func ParsePlaybackID(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, ErrInvalidPlaybackID
	}
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("%w: %q", ErrInvalidPlaybackID, raw)
	}
	return id, nil
}

// AdmitPlaybackRequest reserves or renegotiates one server-ordered playback
// instance bound to (UserID, ItemID) and separated from AuthSessionID.
//
// Pre-minted fresh IDs vs explicit renewals:
//   - Renegotiate == false, PlaybackID == 0: server mints a fresh NewPlaybackID().
//   - Renegotiate == false, PlaybackID > 0: admits a fresh pre-minted ID (e.g.
//     from NewPlaybackID() used to sign media ticket claims before admission).
//     Retrying the same pre-minted ID or CreateOpID for the same (UserID, ItemID)
//     is idempotent and does not consume an extra concurrency slot.
//   - Renegotiate == true: explicitly renews/renegotiates an existing active
//     PlaybackID without consuming an extra slot; returns ErrPlaybackNotFound
//     if unknown/expired, ErrPlaybackTerminal if already stopped, or
//     ErrPlaybackMismatch on principal/item mismatch.
type AdmitPlaybackRequest struct {
	PlaybackID        int64     // 0 = mint new ID; >0 = pre-minted fresh ID (Renegotiate=false) or existing ID (Renegotiate=true)
	Renegotiate       bool      // true = explicit renewal/renegotiation of an existing active PlaybackID
	CreateOpID        string    // optional idempotency key so create retries do not consume another slot
	AuthSessionID     int64     // authentication session ID (login), distinct from PlaybackID
	UserID            int64
	ItemID            int64
	AssetID           int64
	LogicalDurationMS int64 // server-resolved logical window/item duration in ms; persisted on lease and enforced at StopPlayback
	Tier              string
	PositionMS        int64
	IntentRevision    int64
	PlanRevision      int64 // 0 defaults to 1 on new instance or increments on renegotiation
	MaxActiveSessions int   // 0 = unlimited; >0 = enforce per-user active cap
	StrictAdmission   bool  // if true, fail with ErrAdmissionUnavailable if durable store is unavailable
	NodeID            string
	Now               time.Time
}

// AdmitPlaybackResult describes an admitted or renegotiated playback instance.
type AdmitPlaybackResult struct {
	PlaybackID        int64         `json:"playback_id,string"`
	AuthSessionID     int64         `json:"auth_session_id"`
	UserID            int64         `json:"user_id"`
	ItemID            int64         `json:"item_id"`
	AssetID           int64         `json:"asset_id"`
	LogicalDurationMS int64         `json:"logical_duration_ms,omitempty"`
	State             PlaybackState `json:"state"`
	IntentRevision    int64         `json:"intent_revision"`
	PlanRevision      int64         `json:"plan_revision"`
	OwnerVersion      int64         `json:"owner_version"`
	Deduplicated      bool          `json:"deduplicated,omitempty"`
	Renegotiated      bool          `json:"renegotiated,omitempty"`
	ExpiresAtUnix     int64         `json:"expires_at_unix"`
}

// ConfirmPresentedRequest transitions a planned playback instance to presenting
// and claims the latest server-assigned resume ownership version for (UserID, ItemID).
type ConfirmPresentedRequest struct {
	PlaybackID     int64
	AuthSessionID  int64
	UserID         int64
	ItemID         int64
	IntentRevision int64
	PlanRevision   int64
	PositionMS     int64
	Now            time.Time
}

// ConfirmPresentedResult reports the outcome of a presentation confirmation.
type ConfirmPresentedResult struct {
	PlaybackID   int64                `json:"playback_id,string"`
	State        PlaybackState        `json:"state"`
	OwnerVersion int64                `json:"owner_version"`
	Accepted     bool                 `json:"accepted"`
	RejectReason ProgressRejectReason `json:"reject_reason,omitempty"`
}

// PlaybackProgressReport is an ordered v6 progress observation for one playback instance.
type PlaybackProgressReport struct {
	PlaybackID     int64
	AuthSessionID  int64
	UserID         int64
	ItemID         int64
	AssetID        int64
	Tier           string
	PositionMS     int64
	Paused         bool
	State          PlaybackState
	EventSeq       int64
	IntentRevision int64
	PlanRevision   int64
	Presented      bool
	Now            time.Time
}

// ProgressResult reports whether an ordered progress observation was accepted
// or rejected before mutating active streams or playstate overlays.
type ProgressResult struct {
	Accepted       bool                 `json:"accepted"`
	RejectReason   ProgressRejectReason `json:"reject_reason,omitempty"`
	PlaybackID     int64                `json:"playback_id,string"`
	EventSeq       int64                `json:"event_seq"`
	IntentRevision int64                `json:"intent_revision"`
	OwnerVersion   int64                `json:"owner_version,omitempty"`
}

// StopPlaybackRequest commits a durable terminal transition for one playback instance.
type StopPlaybackRequest struct {
	PlaybackID        int64
	TerminalOpID      string // stable operation ID retained across client retries
	AuthSessionID     int64
	UserID            int64
	ItemID            int64
	AssetID           int64
	PositionMS        int64      // logical playback position in ms
	LogicalDurationMS int64      // server-authoritative logical duration in ms
	Reason            StopReason // empty defaults to StopReasonNormal
	EventSeq          int64
	IntentRevision    int64
	PlanRevision      int64
	Presented         *bool // nil infers from tracked/leased state; false prevents history write for unpresented plans
	ClientName        string
	DeviceID          string
	DeliveryTier      string
	Now               time.Time
}

// TerminalReceipt is the persisted immutable outcome of a playback instance's
// single terminal transition, used for cross-node replay deduplication and
// in-flight progress-batch fencing.
type TerminalReceipt struct {
	PlaybackID         int64      `json:"playback_id,string"`
	UserID             int64      `json:"user_id"`
	ItemID             int64      `json:"item_id"`
	AuthSessionID      int64      `json:"auth_session_id,omitempty"`
	AssetID            int64      `json:"asset_id,omitempty"`
	TerminalOpID       string     `json:"terminal_op_id,omitempty"`
	EventSeq           int64      `json:"event_seq"`
	IntentRevision     int64      `json:"intent_revision"`
	PlanRevision       int64      `json:"plan_revision"`
	Reason             StopReason `json:"reason"`
	ReportedPositionMS int64      `json:"reported_position_ms"`
	LogicalDurationMS  int64      `json:"logical_duration_ms"`
	Completed          bool       `json:"completed"`
	StateMutated       bool       `json:"state_mutated"`
	ResultState        ItemState  `json:"result_state"`
	CommittedAtUnixMS  int64      `json:"committed_at_unix_ms"`
}

// StopPlaybackResult is returned by Service.StopPlayback and PlaybackInstanceStore.CommitPlaybackStop.
type StopPlaybackResult struct {
	State        ItemState       `json:"state"`
	Receipt      TerminalReceipt `json:"receipt"`
	Deduplicated bool            `json:"deduplicated"`
}

// LeaseHeartbeatUpdate carries coalesced lease state synced by Service.Flush
// so cross-node stops observe the latest state, monotonic revisions, and
// heartbeat-derived lease expiry without extending idle streams.
type LeaseHeartbeatUpdate struct {
	PlaybackID     int64
	State          PlaybackState
	EventSeq       int64
	IntentRevision int64
	PlanRevision   int64
	ExpiresAt      time.Time
}

// PlaybackInstanceStore is an optional extension of Store supporting atomic
// cross-node per-user playback admission leases, monotonic resume ownership
// versions, and durable idempotent terminal receipts with progress fencing.
type PlaybackInstanceStore interface {
	AdmitPlaybackLease(ctx context.Context, req AdmitPlaybackRequest, expiresAt time.Time) (AdmitPlaybackResult, error)
	LookupActivePlaybackLease(ctx context.Context, playbackID int64, now time.Time) (ActiveStream, bool, error)
	ConfirmPlaybackPresented(ctx context.Context, playbackID, authSessionID, userID, itemID int64, now time.Time) (int64, error)
	RenewPlaybackLeases(ctx context.Context, updates []LeaseHeartbeatUpdate) error
	ReleasePlaybackLease(ctx context.Context, playbackID int64) error
	CommitPlaybackStop(ctx context.Context, req StopPlaybackRequest, wasPresented bool, ownerVersion int64) (StopPlaybackResult, error)
	GetTerminalReceipt(ctx context.Context, playbackID int64) (TerminalReceipt, bool, error)
}

func authSessionMatches(expected, actual int64) bool {
	return expected <= 0 || actual == expected
}
