// Package playstate holds pure, deterministic playback session domain rules,
// state transitions, player-state validation, client reference rules, and
// time-update batch partitioning with zero OS, database, or HTTP dependencies.
package playstate

import (
	"errors"
	"math"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// TicksPerSecond matches Emby/100ns playback tick resolution.
	TicksPerSecond int64 = 10_000_000

	// ProgressUserDataCoalesceTicks is the 15-second delta threshold below which
	// in-bucket TimeUpdate heartbeats coalesce without flushing user_item_data.
	ProgressUserDataCoalesceTicks = 15 * TicksPerSecond

	// MinResumeDurationTicks is the 120-second minimum duration required before
	// partial playback positions qualify for Resume visibility.
	MinResumeDurationTicks = 120 * TicksPerSecond

	// MaxClientReferenceBytes bounds accepted client playback reference IDs.
	MaxClientReferenceBytes = 256

	// MaxClientReferencesPerAuth bounds bound client playback nonces per auth session.
	MaxClientReferencesPerAuth = 65_536

	// MaxClientReferencesPerUser bounds bound client playback nonces per user.
	MaxClientReferencesPerUser = 262_144

	// ClientReferenceCleanupBatch caps inactive client reference deletions per pass.
	ClientReferenceCleanupBatch = 256

	// ReservedSessionPrefix identifies server-minted canonical play session IDs.
	ReservedSessionPrefix = "play_"
)

const (
	StatePrepared = "Prepared"
	StatePlaying  = "Playing"
	StatePaused   = "Paused"
	StateStopped  = "Stopped"
	StateExpired  = "Expired"
)

const (
	EventStarted  = "Started"
	EventProgress = "Progress"
	EventPing     = "Ping"
	EventStopped  = "Stopped"
)

var (
	// ErrInvalidInput indicates malformed playback parameters or unsupported values.
	ErrInvalidInput = errors.New("invalid playback state input")
	// ErrCorruptState indicates stored player state failed strict projection validation.
	ErrCorruptState = errors.New("stored player state is invalid")
	// ErrIdentityMismatch indicates a playback session does not match its claimed owner/target.
	ErrIdentityMismatch = errors.New("playback identity mismatch")
)

// Owner identifies the authenticated credential, client, and device scope that
// owns a playback session.
type Owner struct {
	UserID, SessionID, DeviceID string
	// PeerIP is the transport address retained from the authenticated principal.
	PeerIP              string
	ApplicationClientID string
	ApplicationKey      bool
}

// ValidOwner reports whether owner carries a consistent, bounded, NUL-free
// UTF-8 identity for either a user session or a userless application key client.
func ValidOwner(owner Owner) bool {
	if owner.ApplicationKey && owner.UserID != "" || !owner.ApplicationKey && strings.TrimSpace(owner.UserID) == "" {
		return false
	}
	if !owner.ApplicationKey && owner.ApplicationClientID != "" {
		return false
	}
	identifiers := []string{owner.SessionID}
	if owner.ApplicationKey {
		identifiers = append(identifiers, owner.ApplicationClientID)
	}
	for _, value := range identifiers {
		if strings.TrimSpace(value) == "" || len(value) > MaxClientReferenceBytes ||
			strings.ContainsRune(value, '\x00') || !utf8.ValidString(value) {
			return false
		}
	}
	return len(owner.UserID) <= MaxClientReferenceBytes && !strings.ContainsRune(owner.UserID, '\x00') && utf8.ValidString(owner.UserID) &&
		len(owner.DeviceID) <= MaxClientReferenceBytes && !strings.ContainsRune(owner.DeviceID, '\x00') && utf8.ValidString(owner.DeviceID)
}

// ValidClientReference reports whether reference is a non-empty, bounded,
// valid UTF-8 identifier free of control characters.
func ValidClientReference(reference string) bool {
	return strings.TrimSpace(reference) != "" && len(reference) <= MaxClientReferenceBytes &&
		utf8.ValidString(reference) && strings.IndexFunc(reference, unicode.IsControl) < 0
}

// IsReservedReference reports whether reference uses the reserved server-minted
// canonical play session prefix.
func IsReservedReference(reference string) bool {
	return strings.HasPrefix(reference, ReservedSessionPrefix)
}

// IsTerminalState reports whether a playback session state is terminal and
// monotonic (Stopped or Expired).
func IsTerminalState(state string) bool {
	return state == StateStopped || state == StateExpired
}

// CanonicalEvent normalizes a case-insensitive playback lifecycle event name.
func CanonicalEvent(event string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(event)) {
	case "started":
		return EventStarted, nil
	case "progress":
		return EventProgress, nil
	case "ping":
		return EventPing, nil
	case "stopped":
		return EventStopped, nil
	default:
		return "", ErrInvalidInput
	}
}

// ResolvePaused applies optional Emby progress event hints ("pause", "unpause",
// "timeupdate") on top of the authoritative paused boolean without changing
// behavior for non-Progress events or unknown hints.
func ResolvePaused(event, hint string, paused bool) bool {
	if event != EventProgress {
		return paused
	}
	switch strings.ToLower(strings.TrimSpace(hint)) {
	case "pause":
		return true
	case "unpause":
		return false
	case "timeupdate":
		return paused
	default:
		return paused
	}
}

// ClampPosition bounds position to at most duration.
func ClampPosition(position, duration int64) int64 {
	if position > duration {
		return duration
	}
	return position
}

// ResumeBucket classifies (position, duration) into Goby's overflow-safe Resume
// buckets matching the PostgreSQL SQL expression:
//   - 0: short media (< 120s), non-positive position, or below 2% minimum
//   - 1: in-progress resumable window [2%, 90%)
//   - 2: at or above 90% completion threshold
func ResumeBucket(position, duration int64) int {
	if duration < MinResumeDurationTicks || position <= 0 {
		return 0
	}
	completion := (duration/100)*90 + ((duration%100)*90+99)/100
	if position >= completion {
		return 2
	}
	minimum := (duration/100)*2 + ((duration%100)*2+99)/100
	if position >= minimum {
		return 1
	}
	return 0
}

// StopPosition implements Goby's completion and resume normalization policy on
// stop: 2% minimum, 90% completion, and 120-second minimum duration, computed
// with overflow-safe ceiling integer arithmetic.
func StopPosition(position, duration int64) (int64, bool) {
	if duration <= 0 || position <= 0 {
		return 0, false
	}
	minimum := duration/100*2 + (duration%100*2+99)/100
	completion := duration/100*90 + (duration%100*90+99)/100
	if position >= completion {
		return 0, true
	}
	if duration < MinResumeDurationTicks || position < minimum {
		return 0, false
	}
	return position, false
}

// PredictTimeUpdateFlush estimates whether a TimeUpdate will flush
// user_item_data (either because position moved by >= 15s or crossed a Resume
// bucket boundary). Nil rawPos or negative inputs conservatively return true.
func PredictTimeUpdateFlush(lastFlushedPos, duration int64, rawPos *int64) bool {
	if rawPos == nil || lastFlushedPos < 0 || duration < 0 {
		return true
	}
	nextPos := ClampPosition(*rawPos, duration)
	delta := nextPos - lastFlushedPos
	if delta < 0 {
		delta = -delta
	}
	if delta >= ProgressUserDataCoalesceTicks {
		return true
	}
	return ResumeBucket(lastFlushedPos, duration) != ResumeBucket(nextPos, duration)
}

// SameOptionalStreamIndex reports whether a reported optional stream index
// leaves the previously stored index unchanged (nil means omitted/unchanged).
func SameOptionalStreamIndex(reported, previous *int) bool {
	if reported == nil {
		return true
	}
	return previous != nil && *reported == *previous
}

// ShouldCoalesceProgressUserData reports whether a Progress/TimeUpdate report
// may skip flushing user_item_data without losing Resume visibility, play
// counting, or audio/subtitle stream preference persistence.
func ShouldCoalesceProgressUserData(
	event, eventName, prevState, nextState string,
	countNow bool,
	reportState *PlayerStateUpdate,
	prevPlayerState PlayerState,
	nextPosition, duration, storedPosition int64,
) bool {
	if event != EventProgress || !strings.EqualFold(eventName, "TimeUpdate") {
		return false
	}
	if countNow || nextState != StatePlaying || prevState != StatePlaying {
		return false
	}
	if reportState != nil && (!SameOptionalStreamIndex(reportState.AudioStreamIndex, prevPlayerState.AudioStreamIndex) ||
		!SameOptionalStreamIndex(reportState.SubtitleStreamIndex, prevPlayerState.SubtitleStreamIndex)) {
		return false
	}
	// Never coalesce across the 2% Resume entry or 90% completion thresholds so
	// an abrupt client disconnect still preserves accurate Resume visibility.
	if ResumeBucket(storedPosition, duration) != ResumeBucket(nextPosition, duration) {
		return false
	}
	delta := nextPosition - storedPosition
	if delta < 0 {
		delta = -delta
	}
	return delta < ProgressUserDataCoalesceTicks
}

// TransitionInput captures the immutable pre-transition state of a live
// playback session and the validated incoming report.
type TransitionInput struct {
	Event                 string
	CurrentState          string
	CurrentPositionTicks  int64
	AlreadyCounted        bool
	IsDynamic             bool
	ItemDurationTicks     int64
	ReportedPositionTicks *int64
	IsPaused              bool
}

// TransitionResult is the deterministic post-transition state for a live
// playback session.
type TransitionResult struct {
	NextState         string
	NextPositionTicks int64
	NextDurationTicks int64
	CountNow          bool
	Counted           bool
}

// ComputeTransition computes the next playback state, bounded position,
// duration, and play-count transition for a live non-terminal session.
func ComputeTransition(in TransitionInput) TransitionResult {
	duration := in.ItemDurationTicks
	position := ClampPosition(in.CurrentPositionTicks, duration)
	if in.IsDynamic {
		duration, position = 0, in.CurrentPositionTicks
	}
	if in.ReportedPositionTicks != nil && in.Event != EventPing {
		position = ClampPosition(*in.ReportedPositionTicks, duration)
		if in.IsDynamic {
			position = *in.ReportedPositionTicks
		}
	}
	countNow := !in.AlreadyCounted && (in.Event == EventStarted || in.Event == EventProgress || (in.Event == EventStopped && position > 0))
	counted := in.AlreadyCounted || countNow
	state := in.CurrentState
	switch in.Event {
	case EventStarted, EventProgress:
		state = StatePlaying
		if in.IsPaused {
			state = StatePaused
		}
	case EventStopped:
		state = StateStopped
	}
	return TransitionResult{
		NextState:         state,
		NextPositionTicks: position,
		NextDurationTicks: duration,
		CountNow:          countNow,
		Counted:           counted,
	}
}

// UserDataProgress holds the mutable playback-progress fields of user_item_data.
type UserDataProgress struct {
	PlaybackPositionTicks int64
	PlayCount             int
	Played                bool
}

// ApplyProgressUserData applies a non-coalesced playback event to a user's item
// progress state, saturating PlayCount at math.MaxInt32 and normalizing
// completion on Stopped events.
func ApplyProgressUserData(current UserDataProgress, event string, countNow bool, nextPosition, itemDuration int64) UserDataProgress {
	next := current
	if countNow && next.PlayCount < math.MaxInt32 {
		next.PlayCount++
	}
	next.PlaybackPositionTicks = nextPosition
	if event == EventStopped {
		var completed bool
		next.PlaybackPositionTicks, completed = StopPosition(nextPosition, itemDuration)
		next.Played = next.Played || completed
	}
	return next
}

// ValidatedStop contains immutable cancellation identity minted after full
// current playback validation. It is not a reusable AUTH, position, revision,
// or media grant.
type ValidatedStop struct {
	owner                    Owner
	playID, itemID, sourceID string
	dynamic                  bool
}

func (stop ValidatedStop) Owner() Owner          { return stop.owner }
func (stop ValidatedStop) PlaySessionID() string { return stop.playID }
func (stop ValidatedStop) ItemID() string        { return stop.itemID }
func (stop ValidatedStop) MediaSourceID() string { return stop.sourceID }
func (stop ValidatedStop) IsDynamic() bool       { return stop.dynamic }

// NewValidatedStop constructs an immutable ValidatedStop when owner and the
// stored play session identity match strictly.
func NewValidatedStop(
	owner Owner,
	playID, playUserID, playAuthSessionID, playDeviceID string,
	playAppKey bool,
	playAppClientID, itemID, sourceID string,
	dynamic bool,
) (ValidatedStop, error) {
	if !ValidOwner(owner) || !ValidClientReference(playID) ||
		playUserID != owner.UserID || playAuthSessionID != owner.SessionID || playDeviceID != owner.DeviceID ||
		playAppKey != owner.ApplicationKey || playAppClientID != owner.ApplicationClientID ||
		itemID == "" || sourceID == "" {
		return ValidatedStop{}, ErrIdentityMismatch
	}
	return ValidatedStop{
		owner:    owner,
		playID:   playID,
		itemID:   itemID,
		sourceID: sourceID,
		dynamic:  dynamic,
	}, nil
}

// ValidTerminalWitnessArgs checks the pure argument invariants required before
// querying PostgreSQL for a negative terminal retention witness.
func ValidTerminalWitnessArgs(owner Owner, canonicalID, itemID, sourceID string) bool {
	return ValidOwner(owner) &&
		ValidClientReference(canonicalID) &&
		itemID != "" && len(itemID) <= MaxClientReferenceBytes &&
		sourceID != "" && len(sourceID) <= MaxClientReferenceBytes
}

// SupportsUserData reports whether a catalog item type participates in
// user_item_data playback and favorite tracking.
func SupportsUserData(itemType string) bool {
	switch itemType {
	case "Movie", "Series", "Season", "Episode", "Video", "Audio", "MusicVideo", "MusicAlbum", "MusicArtist", "Playlist", "BoxSet":
		return true
	default:
		return false
	}
}
