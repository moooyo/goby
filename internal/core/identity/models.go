package identity

import (
	"errors"
	"slices"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
)

// Sentinel errors returned by identity services and repositories.
var (
	ErrUnauthorized       = errors.New("identity: unauthorized")
	ErrForbidden          = errors.New("identity: forbidden")
	ErrAdminRequired      = errors.New("identity: administrator privileges required")
	ErrNotFound           = errors.New("identity: not found")
	ErrConflict           = errors.New("identity: conflict")
	ErrDisabled           = errors.New("identity: user disabled")
	ErrRateLimited        = errors.New("identity: rate limited")
	ErrPasskeyRequired    = errors.New("identity: passkey required")
	ErrPasskeyUnsupported = errors.New("identity: passkeys not supported by repository")
	ErrPasskeyCloned      = errors.New("identity: passkey clone detected")
)

// Role defines the normalized RBAC role for a user.
type Role string

const (
	RoleAdmin Role = "admin"
	RoleUser  Role = "user"
)

// Valid reports whether r is a supported role.
func (r Role) Valid() bool {
	return r == RoleAdmin || r == RoleUser
}

// User represents a protocol-neutral identity and normalized RBAC policy record
// matching the RFC v1.2 users and user_library_grants tables.
type User struct {
	ID                int64          `json:"id"`
	Username          string         `json:"username"`
	PasswordHash      string         `json:"-"`
	Role              Role           `json:"role"`
	Disabled          bool           `json:"disabled"`
	MaxParentalRating *int16         `json:"max_parental_rating,omitempty"`
	BlockedTags       []string       `json:"blocked_tags,omitempty"`
	MaxBitrateBPS     int64          `json:"max_bitrate_bps"`
	MaxActiveSessions int            `json:"max_active_sessions"`
	AllowTranscode    bool           `json:"allow_transcode"`
	AllowDownload     bool           `json:"allow_download"`
	UIPrefs           map[string]any `json:"ui_prefs,omitempty"`
	PolicyVersion     int32          `json:"policy_version"`
	AuthGen           int64          `json:"auth_gen"`
	AllowedLibraries  []int64        `json:"allowed_libraries,omitempty"`
	CreatedAt         time.Time      `json:"created_at"`
	UpdatedAt         time.Time      `json:"updated_at"`
}

// AuthState returns the compact monotonic UserAuthState snapshot for u.
func (u User) AuthState() UserAuthState {
	gen := u.AuthGen
	if gen <= 0 {
		gen = 1
	}
	return UserAuthState{
		UserID:        u.ID,
		AuthGen:       gen,
		Disabled:      u.Disabled,
		PolicyVersion: u.PolicyVersion,
	}
}

// UserAuthState is the compact, monotonic authorization snapshot for one user
// backed by users.(auth_gen, disabled, policy_version). It replaces TTL-bound
// user/policy revocation blacklists so disables, re-enables, password resets,
// policy updates, and library grant changes converge identically across all
// nodes and restarts with zero TTL blind spots.
type UserAuthState struct {
	UserID        int64 `json:"user_id"`
	AuthGen       int64 `json:"auth_gen"`
	Disabled      bool  `json:"disabled"`
	PolicyVersion int32 `json:"policy_version"`
}

// IsAdmin reports whether the user holds the admin role.
func (u User) IsAdmin() bool {
	return u.Role == RoleAdmin
}

// CatalogAccess derives the protocol-neutral catalog.UserAccess scope for u.
func (u User) CatalogAccess() catalog.UserAccess {
	access := catalog.UserAccess{
		UserID:            u.ID,
		AllLibraries:      u.IsAdmin(),
		MaxParentalRating: u.MaxParentalRating,
		BlockedTags:       u.BlockedTags,
	}
	if !access.AllLibraries {
		allowed := make(map[int64]struct{}, len(u.AllowedLibraries))
		for _, id := range u.AllowedLibraries {
			allowed[id] = struct{}{}
		}
		access.AllowedLibraries = allowed
	}
	return access
}

// CanAccessLibrary reports whether the user is permitted to access libraryID.
// Admins have unrestricted library access; regular users require an explicit grant.
func (u User) CanAccessLibrary(libraryID int64) bool {
	if u.Disabled {
		return false
	}
	if u.Role == RoleAdmin {
		return true
	}
	return slices.Contains(u.AllowedLibraries, libraryID)
}

// Clone returns a deep copy of u so callers cannot mutate internal repository state.
func (u User) Clone() User {
	out := u
	if u.MaxParentalRating != nil {
		v := *u.MaxParentalRating
		out.MaxParentalRating = &v
	}
	if u.BlockedTags != nil {
		out.BlockedTags = slices.Clone(u.BlockedTags)
	}
	if u.AllowedLibraries != nil {
		out.AllowedLibraries = slices.Clone(u.AllowedLibraries)
	}
	if u.UIPrefs != nil {
		out.UIPrefs = cloneMap(u.UIPrefs)
	}
	return out
}

// Session represents an authenticated client session backed by auth_sessions.
type Session struct {
	ID                int64      `json:"id"`
	UserID            int64      `json:"user_id"`
	ExpectedAuthGen   int64      `json:"-"`
	RequireNoPasskeys bool       `json:"-"`
	RequireAdmin      bool       `json:"-"`
	ClientName        string     `json:"client_name"`
	DeviceID        string     `json:"device_id"`
	Protocol        string     `json:"protocol"`
	ExpiresAt       time.Time  `json:"expires_at"`
	RevokedAt       *time.Time `json:"revoked_at,omitempty"`
	LastSeenAt      time.Time  `json:"last_seen_at"`
	CreatedAt       time.Time  `json:"created_at,omitempty"`
}

// Clone returns a deep copy of s.
func (s Session) Clone() Session {
	out := s
	if s.RevokedAt != nil {
		t := *s.RevokedAt
		out.RevokedAt = &t
	}
	return out
}

// Principal is the unified authenticated identity returned by all protocol adapters.
type Principal struct {
	User       User      `json:"user"`
	SessionID  int64     `json:"session_id"`
	Protocol   string    `json:"protocol"`
	DeviceID   string    `json:"device_id"`
	ClientName string    `json:"client_name"`
	ExpiresAt  time.Time `json:"-"`
}

// Passkey stores a persisted WebAuthn discoverable credential bound to a user.
type Passkey struct {
	ID                int64      `json:"id"`
	UserID            int64      `json:"user_id"`
	Name              string     `json:"name"`
	CredentialID      []byte     `json:"-"`
	PublicKey         []byte     `json:"-"`
	AttestationType   string     `json:"-"`
	AttestationFormat string     `json:"-"`
	AAGUID            []byte     `json:"-"`
	SignCount         uint32     `json:"-"`
	CloneWarning      bool       `json:"-"`
	UserPresent       bool       `json:"-"`
	UserVerified      bool       `json:"-"`
	BackupEligible    bool       `json:"backup_eligible"`
	BackupState       bool       `json:"backup_state"`
	Transports        []string   `json:"transports,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
	LastUsedAt        *time.Time `json:"last_used_at,omitempty"`
}

// Clone returns a deep copy of p.
func (p Passkey) Clone() Passkey {
	out := p
	if p.CredentialID != nil {
		out.CredentialID = slices.Clone(p.CredentialID)
	}
	if p.PublicKey != nil {
		out.PublicKey = slices.Clone(p.PublicKey)
	}
	if p.AAGUID != nil {
		out.AAGUID = slices.Clone(p.AAGUID)
	}
	if p.Transports != nil {
		out.Transports = slices.Clone(p.Transports)
	}
	if p.LastUsedAt != nil {
		t := *p.LastUsedAt
		out.LastUsedAt = &t
	}
	return out
}

// PasskeySummary is the redacted API representation of one bound Passkey.
type PasskeySummary struct {
	ID             int64      `json:"id"`
	Name           string     `json:"name"`
	Transports     []string   `json:"transports,omitempty"`
	CloneWarning   bool       `json:"clone_warning,omitempty"`
	BackupEligible bool       `json:"backup_eligible"`
	BackupState    bool       `json:"backup_state"`
	CreatedAt      time.Time  `json:"created_at"`
	LastUsedAt     *time.Time `json:"last_used_at,omitempty"`
}

// Summary converts p to a JSON-safe PasskeySummary without key material.
func (p Passkey) Summary() PasskeySummary {
	var transports []string
	if len(p.Transports) > 0 {
		transports = slices.Clone(p.Transports)
	}
	var lastUsed *time.Time
	if p.LastUsedAt != nil {
		t := p.LastUsedAt.UTC()
		lastUsed = &t
	}
	return PasskeySummary{
		ID:             p.ID,
		Name:           p.Name,
		Transports:     transports,
		CloneWarning:   p.CloneWarning,
		BackupEligible: p.BackupEligible,
		BackupState:    p.BackupState,
		CreatedAt:      p.CreatedAt.UTC(),
		LastUsedAt:     lastUsed,
	}
}

// RevocationScope identifies what class of credentials a revocation entry invalidates.
type RevocationScope string

const (
	RevocationUser    RevocationScope = "user"
	RevocationSession RevocationScope = "session"
	RevocationPolicy  RevocationScope = "policy"
)

// Valid reports whether s is a supported revocation scope.
func (s RevocationScope) Valid() bool {
	return s == RevocationUser || s == RevocationSession || s == RevocationPolicy
}

// RevocationEntry is an in-process revocation or auth-state mutation event.
// When AuthState is non-nil, listeners apply the monotonic UserAuthState
// snapshot directly; when Clear is true, explicit user-scoped revocation entries
// are removed; when RefreshTokenOnly is true, cached session views for TargetID
// are evicted without mutating auth_gen, policy_version, media tickets, or SSE connections.
type RevocationEntry struct {
	Scope             RevocationScope `json:"scope"`
	TargetID          int64           `json:"target_id"`
	UserID            int64           `json:"user_id,omitempty"`
	MinEpoch          int32           `json:"min_epoch,omitempty"`
	ExpiresAt         time.Time       `json:"expires_at,omitempty"`
	Clear             bool            `json:"clear,omitempty"`
	RefreshTokenOnly  bool            `json:"refresh_token_only,omitempty"`
	AuthState         *UserAuthState  `json:"auth_state,omitempty"`
	RevokedSessionIDs []int64         `json:"revoked_session_ids,omitempty"`
}

// CreateUserInput defines parameters for creating a new user.
type CreateUserInput struct {
	Username          string
	Password          string
	Role              Role
	Disabled          bool
	MaxParentalRating *int16
	BlockedTags       []string
	MaxBitrateBPS     int64
	MaxActiveSessions int
	AllowTranscode    *bool
	AllowDownload     bool
	UIPrefs           map[string]any
	AllowedLibraries  []int64
}

// PolicyUpdate specifies normalized RBAC and playback policy fields to modify.
// Nil pointer fields leave the corresponding attribute unchanged.
type PolicyUpdate struct {
	Role              *Role
	MaxParentalRating *int16
	ClearMaxParental  bool
	BlockedTags       *[]string
	MaxBitrateBPS     *int64
	MaxActiveSessions *int
	AllowTranscode    *bool
	AllowDownload     *bool
	UIPrefs           map[string]any
	AllowedLibraries  *[]int64
}

func cloneMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = cloneValue(v)
	}
	return dst
}

func cloneValue(v any) any {
	switch tv := v.(type) {
	case map[string]any:
		return cloneMap(tv)
	case []any:
		cp := make([]any, len(tv))
		for i := range tv {
			cp[i] = cloneValue(tv[i])
		}
		return cp
	case []string:
		return slices.Clone(tv)
	case []int64:
		return slices.Clone(tv)
	default:
		return v
	}
}
