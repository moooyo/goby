package identity

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
)

const (
	// MaxPasskeysPerUser bounds how many Passkeys a single user may register.
	MaxPasskeysPerUser = 32

	defaultPasskeyChallengeTTL       = 5 * time.Minute
	defaultPasskeyLoginChallengeTTL  = 2 * time.Minute
	defaultMaxPasskeyLoginChallenges = 8192
	defaultMaxPasskeyLoginPerIP      = 20
	defaultMaxPasskeyRegChallenges   = 512
	defaultMaxPasskeyRegPerUser      = 8
	maxPasskeyNameRunes              = 64
	passkeyChallengeIDBytes          = 32
	passkeyQuarantineTimeout         = 5 * time.Second
)

// Sentinel errors specific to WebAuthn Passkey ceremonies.
var (
	ErrPasskeyChallengeInvalid = errors.New("identity: invalid or expired passkey challenge")
	ErrPasskeyLimitReached     = errors.New("identity: maximum passkeys per user reached")
	ErrPasskeyOriginInvalid    = errors.New("identity: invalid webauthn rp id or origin")
	ErrSessionRevoked          = errors.New("identity: caller session revoked or superseded")
)

// PasskeyCallerAuth carries the authenticated caller's expected auth_gen and
// session ID so Passkey mutations verify inside the database transaction that
// the caller's session was not revoked concurrently (e.g. by admin recovery or
// password reset). Zero fields skip the respective check for non-session callers.
type PasskeyCallerAuth struct {
	ExpectedAuthGen int64
	SessionID       int64
}

// PasskeyClonedError wraps ErrPasskeyCloned with identifying context for
// security logs and audit trails.
type PasskeyClonedError struct {
	UserID    int64
	Username  string
	PasskeyID int64
	RPID      string
}

func (e *PasskeyClonedError) Error() string { return ErrPasskeyCloned.Error() }
func (e *PasskeyClonedError) Unwrap() error { return ErrPasskeyCloned }

// PasskeyRateLimitError wraps ErrRateLimited with the exact remaining window
// until the oldest active challenge slot expires.
type PasskeyRateLimitError struct {
	RetryAfter time.Duration
}

func (e *PasskeyRateLimitError) Error() string { return ErrRateLimited.Error() }
func (e *PasskeyRateLimitError) Unwrap() error { return ErrRateLimited }

// PasskeyLoginResult captures the atomic outcome of a Passkey login
// transaction, returning either the fresh User + newly created Session on
// success or quarantine + revocation metadata when a credential first
// transitions into clone quarantine.
type PasskeyLoginResult struct {
	User              User
	Session           Session
	NewlyQuarantined  bool
	AuthState         UserAuthState
	RevokedSessionIDs []int64
}

// PasskeyRepository is an optional Repository extension for persisting WebAuthn
// Passkey credentials in PostgreSQL or in-memory test stores.
type PasskeyRepository interface {
	CreatePasskey(ctx context.Context, pk Passkey, caller PasskeyCallerAuth, now time.Time) (Passkey, error)
	ListUserPasskeys(ctx context.Context, userID int64) ([]Passkey, error)
	GetPasskeyByCredentialID(ctx context.Context, credentialID []byte) (Passkey, User, error)
	HasUserPasskeys(ctx context.Context, userID int64) (bool, error)
	CompletePasskeyLogin(
		ctx context.Context,
		userID, passkeyID int64,
		nextSignCount uint32,
		userPresent, userVerified, backupEligible, backupState bool,
		session Session,
		tokenHash []byte,
	) (PasskeyLoginResult, error)
	DeleteUserPasskey(ctx context.Context, userID, passkeyID int64, caller PasskeyCallerAuth, now time.Time) error
	ClearUserPasskeysAtomic(ctx context.Context, userID int64, now time.Time) (int64, UserAuthState, []int64, error)
}

func (s *Service) passkeyRepo() (PasskeyRepository, error) {
	if s == nil || s.repo == nil {
		return nil, errNilRepository
	}
	pkRepo, ok := s.repo.(PasskeyRepository)
	if !ok {
		return nil, ErrPasskeyUnsupported
	}
	return pkRepo, nil
}

// HasUserPasskeys reports whether userID has at least one bound Passkey.
// Repositories that do not implement PasskeyRepository return (false, nil).
func (s *Service) HasUserPasskeys(ctx context.Context, userID int64) (bool, error) {
	if s == nil || s.repo == nil {
		return false, errNilRepository
	}
	if userID <= 0 {
		return false, nil
	}
	pkRepo, ok := s.repo.(PasskeyRepository)
	if !ok {
		return false, nil
	}
	return pkRepo.HasUserPasskeys(ctx, userID)
}

// ListUserPasskeys returns all bound Passkeys for userID (for admin inspection,
// including disabled accounts). It verifies that the target user exists before
// checking PasskeyRepository availability so callers consistently get
// ErrNotFound for unknown user IDs.
func (s *Service) ListUserPasskeys(ctx context.Context, userID int64) ([]Passkey, error) {
	_, passkeys, err := s.listUserPasskeysWithUser(ctx, userID, false, 0)
	return passkeys, err
}

// ListOwnPasskeys returns all bound Passkeys for an active (non-disabled) user
// after verifying callerSessionID liveness (when > 0).
func (s *Service) ListOwnPasskeys(ctx context.Context, userID, callerSessionID int64) ([]Passkey, error) {
	_, passkeys, err := s.listUserPasskeysWithUser(ctx, userID, true, callerSessionID)
	return passkeys, err
}

func (s *Service) listUserPasskeysWithUser(ctx context.Context, userID int64, requireActive bool, callerSessionID int64) (User, []Passkey, error) {
	if s == nil || s.repo == nil {
		return User{}, nil, errNilRepository
	}
	if userID <= 0 {
		if callerSessionID > 0 {
			return User{}, nil, ErrSessionRevoked
		}
		return User{}, nil, ErrNotFound
	}
	user, err := s.repo.GetUser(ctx, userID)
	if err != nil {
		if errors.Is(err, ErrNotFound) && callerSessionID > 0 {
			return User{}, nil, ErrSessionRevoked
		}
		return User{}, nil, err
	}
	if requireActive && user.Disabled {
		return User{}, nil, ErrDisabled
	}
	if callerSessionID > 0 {
		alive, lErr := s.isSessionActive(ctx, userID, callerSessionID, s.now().UTC())
		if lErr != nil {
			return User{}, nil, lErr
		}
		if !alive {
			return User{}, nil, ErrSessionRevoked
		}
	}
	pkRepo, err := s.passkeyRepo()
	if err != nil {
		return User{}, nil, err
	}
	passkeys, err := pkRepo.ListUserPasskeys(ctx, userID)
	if err != nil {
		return User{}, nil, err
	}
	return user, passkeys, nil
}

// CreateUserPasskey persists a verified Passkey for pk.UserID.
// PGRepository atomically locks the user row to verify account status and
// caller auth_gen / active session liveness BEFORE enforcing MaxPasskeysPerUser.
func (s *Service) CreateUserPasskey(ctx context.Context, pk Passkey, caller PasskeyCallerAuth) (Passkey, error) {
	pkRepo, err := s.passkeyRepo()
	if err != nil {
		return Passkey{}, err
	}
	if pk.UserID <= 0 || len(pk.CredentialID) == 0 || len(pk.PublicKey) == 0 {
		return Passkey{}, errors.New("identity: invalid passkey record")
	}
	now := s.now().UTC()
	pk.Name = NormalizePasskeyName(pk.Name)
	if pk.CreatedAt.IsZero() {
		pk.CreatedAt = now
	} else {
		pk.CreatedAt = pk.CreatedAt.UTC()
	}
	return pkRepo.CreatePasskey(ctx, pk, caller, now)
}

// GetPasskeyByCredentialID resolves a Passkey and its owning User by raw
// WebAuthn credential ID.
func (s *Service) GetPasskeyByCredentialID(ctx context.Context, credentialID []byte) (Passkey, User, error) {
	pkRepo, err := s.passkeyRepo()
	if err != nil {
		return Passkey{}, User{}, err
	}
	if len(credentialID) == 0 {
		return Passkey{}, User{}, ErrNotFound
	}
	return pkRepo.GetPasskeyByCredentialID(ctx, credentialID)
}

// DeleteOwnPasskey removes a Passkey owned by userID after verifying caller
// auth_gen / session liveness atomically. Removing the user's last Passkey
// automatically restores password login on the native Web edge.
func (s *Service) DeleteOwnPasskey(ctx context.Context, userID, passkeyID int64, caller PasskeyCallerAuth) error {
	pkRepo, err := s.passkeyRepo()
	if err != nil {
		return err
	}
	if userID <= 0 || passkeyID <= 0 {
		return ErrNotFound
	}
	return pkRepo.DeleteUserPasskey(ctx, userID, passkeyID, caller, s.now().UTC())
}

// ClearUserPasskeys atomically deletes all bound Passkeys for userID, bumps
// auth_gen, and revokes all active sessions/tickets (administrative recovery
// for lost or compromised Passkey devices).
func (s *Service) ClearUserPasskeys(ctx context.Context, userID int64) (int64, error) {
	if s == nil || s.repo == nil {
		return 0, errNilRepository
	}
	if userID <= 0 {
		return 0, ErrNotFound
	}
	if _, err := s.repo.GetUser(ctx, userID); err != nil {
		return 0, err
	}
	pkRepo, err := s.passkeyRepo()
	if err != nil {
		return 0, err
	}
	now := s.now().UTC()
	deleted, st, revokedIDs, err := pkRepo.ClearUserPasskeysAtomic(ctx, userID, now)
	if err != nil {
		return 0, err
	}
	s.emitPasswordResetRevocation(st, revokedIDs, now)
	return deleted, nil
}

// AuthenticatePasskey completes a verified WebAuthn Passkey assertion in a
// single atomic transaction: evaluating monotonic sign_count, clone quarantine
// + session revocation (on first transition, even for disabled accounts),
// disabled account policy, and issuing a standard native auth_sessions token
// and Principal without ever advancing sign_count for a failed login.
func (s *Service) AuthenticatePasskey(
	ctx context.Context,
	userID, passkeyID int64,
	rawSignCount uint32,
	userPresent, userVerified, backupEligible, backupState bool,
	clientName, deviceID string,
	ttl time.Duration,
) (string, Principal, error) {
	return s.AuthenticatePasskeyWithOptions(
		ctx,
		userID,
		passkeyID,
		rawSignCount,
		userPresent,
		userVerified,
		backupEligible,
		backupState,
		clientName,
		deviceID,
		ttl,
		AuthenticateOptions{},
	)
}

// AuthenticatePasskeyWithOptions completes a verified WebAuthn Passkey assertion
// with optional post-verification policy checks (such as RequireAdmin).
func (s *Service) AuthenticatePasskeyWithOptions(
	ctx context.Context,
	userID, passkeyID int64,
	rawSignCount uint32,
	userPresent, userVerified, backupEligible, backupState bool,
	clientName, deviceID string,
	ttl time.Duration,
	opts AuthenticateOptions,
) (string, Principal, error) {
	pkRepo, err := s.passkeyRepo()
	if err != nil {
		return "", Principal{}, err
	}
	rawToken, tokenHash, err := generateSessionToken()
	if err != nil {
		return "", Principal{}, fmt.Errorf("identity: generate token: %w", err)
	}
	if ttl <= 0 {
		ttl = DefaultSessionTTL
	}

	nowUTC := s.now().UTC()
	res, err := pkRepo.CompletePasskeyLogin(
		ctx,
		userID,
		passkeyID,
		rawSignCount,
		userPresent,
		userVerified,
		backupEligible,
		backupState,
		Session{
			UserID:       userID,
			RequireAdmin: opts.RequireAdmin,
			ClientName:   clientName,
			DeviceID:     deviceID,
			Protocol:     DefaultProtocol,
			ExpiresAt:    nowUTC.Add(ttl),
			LastSeenAt:   nowUTC,
			CreatedAt:    nowUTC,
		},
		tokenHash,
	)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return "", Principal{}, ErrUnauthorized
		}
		if errors.Is(err, ErrPasskeyCloned) {
			if res.NewlyQuarantined {
				s.emitPasswordResetRevocation(res.AuthState, res.RevokedSessionIDs, nowUTC)
			}
			return "", Principal{}, &PasskeyClonedError{
				UserID:    res.User.ID,
				Username:  res.User.Username,
				PasskeyID: passkeyID,
			}
		}
		return "", Principal{}, err
	}

	return rawToken, Principal{
		User:       res.User,
		SessionID:  res.Session.ID,
		Protocol:   res.Session.Protocol,
		DeviceID:   res.Session.DeviceID,
		ClientName: res.Session.ClientName,
		ExpiresAt:  res.Session.ExpiresAt,
	}, nil
}

// PasskeyIPBucket normalizes a client IP into a rate-limit/challenge bucket
// key: IPv4 addresses keep /32 precision, IPv6 addresses are masked to /64 so a
// single host cannot cycle /128 addresses to exhaust challenge pools, and empty
// or unparseable values share the "unknown" bucket instead of bypassing caps.
func PasskeyIPBucket(rawIP string) string {
	ip := normalizeClientIP(rawIP)
	if ip == "" {
		return "unknown"
	}
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return "unknown"
	}
	addr = addr.Unmap()
	if addr.Is6() {
		return netip.PrefixFrom(addr, 64).Masked().String()
	}
	return addr.String()
}

// CanonicalizeWebAuthnOrigin validates an http:// or https:// WebAuthn origin
// (rejecting paths, queries, fragments, userinfo, control chars, leading-zero
// ports, and out-of-range ports) and returns its canonical lowercase origin
// (with default :443/:80 stripped) and lowercase hostname.
func CanonicalizeWebAuthnOrigin(rawOrigin string) (canonical, host string, ok bool) {
	// Reject ASCII control characters, spaces, non-ASCII bytes (including
	// Unicode whitespace such as U+00A0), and percent-encoding fail-closed.
	if rawOrigin == "" {
		return "", "", false
	}
	for i := 0; i < len(rawOrigin); i++ {
		c := rawOrigin[i]
		if c <= 0x20 || c >= 0x7f || c == '%' || c == '?' || c == '#' || c == '\\' {
			return "", "", false
		}
	}
	u, err := url.Parse(rawOrigin)
	if err != nil || u.User != nil || u.Path != "" || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return "", "", false
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "https" && scheme != "http" {
		return "", "", false
	}
	if strings.HasSuffix(u.Host, ":") {
		return "", "", false
	}
	bracketed := strings.HasPrefix(u.Host, "[")
	host = strings.ToLower(u.Hostname())
	if host == "" {
		return "", "", false
	}
	for i := 0; i < len(host); i++ {
		c := host[i]
		if c <= 0x20 || c == 0x7f || c == '/' || c == '\\' || c == '@' || c == '?' || c == '#' || c == '[' || c == ']' {
			return "", "", false
		}
	}
	port := u.Port()
	if port != "" {
		if port[0] == '0' {
			return "", "", false
		}
		for i := 0; i < len(port); i++ {
			if port[i] < '0' || port[i] > '9' {
				return "", "", false
			}
		}
		n, perr := strconv.Atoi(port)
		if perr != nil || n <= 0 || n > 65535 {
			return "", "", false
		}
		if (scheme == "https" && n == 443) || (scheme == "http" && n == 80) {
			port = ""
		} else {
			port = strconv.Itoa(n)
		}
	}
	formattedHost := host
	if bracketed || strings.Contains(host, ":") {
		addr, perr := netip.ParseAddr(host)
		if perr != nil || !addr.Is6() || addr.Zone() != "" {
			return "", "", false
		}
		host = addr.String()
		formattedHost = "[" + host + "]"
	}
	if port == "" {
		return scheme + "://" + formattedHost, host, true
	}
	return scheme + "://" + formattedHost + ":" + port, host, true
}

func isAllowedWebAuthnOrigin(canonical, host string) bool {
	return !strings.HasPrefix(canonical, "http://") || host == "localhost" || strings.HasSuffix(host, ".localhost")
}

func originMatchesRPID(rawOrigin, rpID string) (string, bool) {
	rpID = strings.ToLower(strings.TrimSpace(rpID))
	if rpID == "" {
		return "", false
	}
	canonical, host, ok := CanonicalizeWebAuthnOrigin(rawOrigin)
	if !ok || !isAllowedWebAuthnOrigin(canonical, host) || protocol.ValidateRPID(host) != nil {
		return "", false
	}
	if host != rpID && !strings.HasSuffix(host, "."+rpID) {
		return "", false
	}
	return canonical, true
}

func sanitizePasskeyTransports(raw []protocol.AuthenticatorTransport) []string {
	if len(raw) == 0 {
		return []string{}
	}
	out := make([]string, 0, min(len(raw), 6))
	seen := make(map[string]struct{}, 6)
	for _, tr := range raw {
		s := strings.ToLower(strings.TrimSpace(string(tr)))
		switch s {
		case "usb", "nfc", "ble", "smart-card", "hybrid", "internal":
			if _, exists := seen[s]; !exists {
				seen[s] = struct{}{}
				out = append(out, s)
			}
		}
	}
	return out
}

func hasDisallowedRPIDByte(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] <= 0x20 || s[i] >= 0x7f {
			return true
		}
	}
	return false
}

// ValidateWebAuthnConfig validates optional explicit GOBY_WEBAUTHN_RP_ID and
// GOBY_WEBAUTHN_RP_ORIGINS values at startup using the exact go-webauthn
// validation rules enforced during ceremonies and verifying that configured
// origins belong to the configured RP ID domain (or share a single hostname
// when GOBY_WEBAUTHN_RP_ID is unset).
func ValidateWebAuthnConfig(rpID string, rpOrigins []string) error {
	if hasDisallowedRPIDByte(rpID) {
		return fmt.Errorf("invalid RP ID %q: contains whitespace, control, or non-ASCII characters", rpID)
	}
	rpID = strings.ToLower(rpID)
	if rpID == "" && len(rpOrigins) == 0 {
		return nil
	}
	canonicalOrigins := make([]string, 0, len(rpOrigins))
	firstOriginHost := ""
	for _, orig := range rpOrigins {
		canonical, host, ok := CanonicalizeWebAuthnOrigin(orig)
		if !ok {
			return fmt.Errorf("invalid origin %q", orig)
		}
		if !isAllowedWebAuthnOrigin(canonical, host) {
			return fmt.Errorf("origin %q must use https:// for non-localhost domains", orig)
		}
		if err := protocol.ValidateRPID(host); err != nil {
			return fmt.Errorf("origin %q hostname is not a valid WebAuthn domain: %w", orig, err)
		}
		if rpID != "" {
			if _, matched := originMatchesRPID(canonical, rpID); !matched {
				return fmt.Errorf("origin %q does not match GOBY_WEBAUTHN_RP_ID %q", orig, rpID)
			}
		} else {
			if firstOriginHost == "" {
				firstOriginHost = host
			} else if host != firstOriginHost {
				return fmt.Errorf("GOBY_WEBAUTHN_RP_ID is required when GOBY_WEBAUTHN_RP_ORIGINS spans multiple hostnames (%q and %q)", firstOriginHost, host)
			}
		}
		canonicalOrigins = append(canonicalOrigins, canonical)
	}
	probeRPID := rpID
	if probeRPID == "" {
		probeRPID = firstOriginHost
	}
	probeOrigins := canonicalOrigins
	if len(probeOrigins) == 0 {
		probeOrigins = []string{"https://" + probeRPID}
	}
	_, err := webauthn.New(&webauthn.Config{
		RPID:          probeRPID,
		RPDisplayName: "Goby",
		RPOrigins:     probeOrigins,
	})
	return err
}

// NormalizePasskeyName cleans and bounds a user-supplied Passkey label.
func NormalizePasskeyName(raw string) string {
	var b strings.Builder
	count := 0
	for _, r := range strings.TrimSpace(raw) {
		if r < 0x20 || r == 0x7f {
			continue
		}
		if count >= maxPasskeyNameRunes {
			break
		}
		b.WriteRune(r)
		count++
	}
	name := strings.TrimSpace(b.String())
	if name == "" {
		return "Passkey"
	}
	return name
}

// WebAuthnConfig configures the in-process WebAuthn Passkey ceremony manager.
type WebAuthnConfig struct {
	Identity              *Service
	RPDisplayName         string
	RPID                  string
	RPOrigins             []string
	ChallengeTTL          time.Duration
	MaxLoginChallenges    int
	MaxRegisterChallenges int
	Now                   func() time.Time
}

type passkeyChallengeKind string

const (
	passkeyChallengeRegister passkeyChallengeKind = "register"
	passkeyChallengeLogin    passkeyChallengeKind = "login"
)

type passkeyChallengeEntry struct {
	kind        passkeyChallengeKind
	userID      int64
	ownerKey    string
	rpID        string
	origins     []string
	sessionData webauthn.SessionData
	expiresAt   time.Time
}

type passkeyChallengePool struct {
	mu              sync.Mutex
	maxCap          int
	maxPerOwner     int
	evictOnOwnerCap bool
	ttl             time.Duration
	now             func() time.Time
	entries         map[string]passkeyChallengeEntry
	order           []string
	orderHead       int
	byOwner         map[string][]string
}

func newPasskeyChallengePool(maxCap, maxPerOwner int, evictOnOwnerCap bool, ttl time.Duration, nowFn func() time.Time) *passkeyChallengePool {
	if maxCap > 0 && maxPerOwner > maxCap {
		maxPerOwner = maxCap
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	return &passkeyChallengePool{
		maxCap:          maxCap,
		maxPerOwner:     maxPerOwner,
		evictOnOwnerCap: evictOnOwnerCap,
		ttl:             ttl,
		now:             nowFn,
		entries:         make(map[string]passkeyChallengeEntry),
		byOwner:         make(map[string][]string),
	}
}

func (p *passkeyChallengePool) deleteEntryLocked(id, ownerKey string) {
	delete(p.entries, id)
	list := p.byOwner[ownerKey]
	for i, existingID := range list {
		if existingID == id {
			copy(list[i:], list[i+1:])
			list[len(list)-1] = ""
			list = list[:len(list)-1]
			break
		}
	}
	if len(list) == 0 {
		delete(p.byOwner, ownerKey)
	} else {
		p.byOwner[ownerKey] = list
	}
}

func (p *passkeyChallengePool) pruneExpiredLocked(now time.Time) {
	for p.orderHead < len(p.order) {
		id := p.order[p.orderHead]
		ent, exists := p.entries[id]
		if !exists {
			p.order[p.orderHead] = ""
			p.orderHead++
			continue
		}
		if !now.Before(ent.expiresAt) {
			p.deleteEntryLocked(id, ent.ownerKey)
			p.order[p.orderHead] = ""
			p.orderHead++
			continue
		}
		break
	}
	if p.orderHead >= len(p.order) {
		p.order = p.order[:0]
		p.orderHead = 0
		return
	}
	if p.orderHead >= 64 && p.orderHead*2 >= len(p.order) {
		n := copy(p.order, p.order[p.orderHead:])
		clear(p.order[n:])
		p.order = p.order[:n]
		p.orderHead = 0
	}
	// Bound tombstone accumulation if one long-lived entry sits at orderHead while
	// many newer challenges are created and immediately consumed.
	if len(p.order)-p.orderHead > p.maxCap*2 {
		live := p.order[:0]
		for _, id := range p.order[p.orderHead:] {
			if _, exists := p.entries[id]; exists {
				live = append(live, id)
			}
		}
		clear(p.order[len(live):])
		p.order = live
		p.orderHead = 0
	}
}

func (p *passkeyChallengePool) retryAfterForGlobalLocked(now time.Time) time.Duration {
	if p.orderHead < len(p.order) {
		if ent, ok := p.entries[p.order[p.orderHead]]; ok {
			if d := ent.expiresAt.Sub(now); d > time.Second {
				return d
			}
			return time.Second
		}
	}
	return time.Second
}

func (p *passkeyChallengePool) retryAfterForOwnerLocked(ownerKey string, now time.Time) time.Duration {
	if list := p.byOwner[ownerKey]; len(list) > 0 {
		if ent, ok := p.entries[list[0]]; ok {
			if d := ent.expiresAt.Sub(now); d > time.Second {
				return d
			}
			return time.Second
		}
	}
	return p.retryAfterForGlobalLocked(now)
}

func (p *passkeyChallengePool) isFullForOwner(ownerKey string) (bool, time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	p.pruneExpiredLocked(now)
	if !p.evictOnOwnerCap && len(p.byOwner[ownerKey]) >= p.maxPerOwner {
		return true, p.retryAfterForOwnerLocked(ownerKey, now)
	}
	// When evictOnOwnerCap is true and the owner is already at cap, put() will
	// replace one of the owner's own slots rather than increasing len(p.entries).
	if len(p.entries) >= p.maxCap && (!p.evictOnOwnerCap || len(p.byOwner[ownerKey]) < p.maxPerOwner) {
		return true, p.retryAfterForGlobalLocked(now)
	}
	return false, 0
}

func (p *passkeyChallengePool) put(id string, entry passkeyChallengeEntry) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now()
	p.pruneExpiredLocked(now)
	if len(p.byOwner[entry.ownerKey]) >= p.maxPerOwner {
		if !p.evictOnOwnerCap {
			return &PasskeyRateLimitError{RetryAfter: p.retryAfterForOwnerLocked(entry.ownerKey, now)}
		}
		for len(p.byOwner[entry.ownerKey]) >= p.maxPerOwner {
			oldestID := p.byOwner[entry.ownerKey][0]
			p.deleteEntryLocked(oldestID, entry.ownerKey)
		}
	}
	// Refuse new challenges when the pool is full of active unexpired ceremonies
	// rather than evicting other users' legitimate in-flight challenges.
	if len(p.entries) >= p.maxCap {
		return &PasskeyRateLimitError{RetryAfter: p.retryAfterForGlobalLocked(now)}
	}
	entry.expiresAt = now.Add(p.ttl)
	p.entries[id] = entry
	p.order = append(p.order, id)
	p.byOwner[entry.ownerKey] = append(p.byOwner[entry.ownerKey], id)
	return nil
}

func (p *passkeyChallengePool) take(id string, expectedKind passkeyChallengeKind) (passkeyChallengeEntry, error) {
	p.mu.Lock()
	now := p.now()
	entry, ok := p.entries[id]
	if ok {
		p.deleteEntryLocked(id, entry.ownerKey)
	}
	p.mu.Unlock()

	if !ok || entry.kind != expectedKind || !now.Before(entry.expiresAt) {
		return passkeyChallengeEntry{}, ErrPasskeyChallengeInvalid
	}
	return entry, nil
}

func (p *passkeyChallengePool) activeLen() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.entries)
}

type canonicalOrigin struct {
	origin string
	host   string
}

// WebAuthnManager orchestrates WebAuthn Passkey registration and discoverable
// passwordless login ceremonies with isolated, lock-separated, O(1)-indexed
// single-use in-memory challenge pools.
type WebAuthnManager struct {
	identity             *Service
	rpDisplayName        string
	rpID                 string
	rpOrigins            []canonicalOrigin
	configuredOrigins    bool
	invalidConfig        bool
	loginChallengeTTL    time.Duration
	registerChallengeTTL time.Duration
	now                  func() time.Time

	loginPool    *passkeyChallengePool
	registerPool *passkeyChallengePool
}

// NewWebAuthnManager constructs a WebAuthnManager with safe defaults.
// Any malformed explicit RPID or RPOrigins marks the manager fail-closed so
// ceremonies never silently fall through to untrusted Host-derived origins.
func NewWebAuthnManager(cfg WebAuthnConfig) *WebAuthnManager {
	displayName := strings.TrimSpace(cfg.RPDisplayName)
	if displayName == "" {
		displayName = "Goby"
	}
	loginTTL := cfg.ChallengeTTL
	registerTTL := cfg.ChallengeTTL
	if loginTTL <= 0 {
		loginTTL = defaultPasskeyLoginChallengeTTL
	}
	if registerTTL <= 0 {
		registerTTL = defaultPasskeyChallengeTTL
	}
	maxLogin := cfg.MaxLoginChallenges
	if maxLogin <= 0 {
		maxLogin = defaultMaxPasskeyLoginChallenges
	}
	maxReg := cfg.MaxRegisterChallenges
	if maxReg <= 0 {
		maxReg = defaultMaxPasskeyRegChallenges
	}
	nowFn := cfg.Now
	if nowFn == nil {
		if cfg.Identity != nil && cfg.Identity.now != nil {
			nowFn = cfg.Identity.now
		} else {
			nowFn = time.Now
		}
	}
	rpID := strings.ToLower(cfg.RPID)
	origins := make([]canonicalOrigin, 0, len(cfg.RPOrigins))
	configuredOrigins := len(cfg.RPOrigins) > 0
	invalidConfig := ValidateWebAuthnConfig(cfg.RPID, cfg.RPOrigins) != nil
	if !invalidConfig {
		for _, o := range cfg.RPOrigins {
			canonical, host, ok := CanonicalizeWebAuthnOrigin(o)
			if !ok {
				invalidConfig = true
				break
			}
			origins = append(origins, canonicalOrigin{origin: canonical, host: host})
		}
	}
	return &WebAuthnManager{
		identity:             cfg.Identity,
		rpDisplayName:        displayName,
		rpID:                 rpID,
		rpOrigins:            origins,
		configuredOrigins:    configuredOrigins,
		invalidConfig:        invalidConfig,
		loginChallengeTTL:    loginTTL,
		registerChallengeTTL: registerTTL,
		now:                  nowFn,
		loginPool:            newPasskeyChallengePool(maxLogin, defaultMaxPasskeyLoginPerIP, false, loginTTL, nowFn),
		registerPool:         newPasskeyChallengePool(maxReg, defaultMaxPasskeyRegPerUser, true, registerTTL, nowFn),
	}
}

func (m *WebAuthnManager) effectiveRP(reqRPID, reqOrigin string) (string, []string, error) {
	if m.invalidConfig {
		return "", nil, ErrPasskeyOriginInvalid
	}
	rpID := m.rpID
	if rpID == "" && m.configuredOrigins && len(m.rpOrigins) > 0 {
		// ValidateWebAuthnConfig enforces that all explicit RPOrigins share a
		// single hostname when RPID is unset; pin directly to it so proxies
		// forwarding internal upstream Host headers work cleanly without widening.
		rpID = m.rpOrigins[0].host
	}
	if rpID == "" {
		if hasDisallowedRPIDByte(reqRPID) {
			return "", nil, ErrPasskeyOriginInvalid
		}
		rpID = strings.ToLower(reqRPID)
	}
	if rpID == "" || strings.ContainsAny(rpID, "/:@") || protocol.ValidateRPID(rpID) != nil {
		return "", nil, ErrPasskeyOriginInvalid
	}

	var origins []string
	if m.configuredOrigins {
		origins = make([]string, 0, len(m.rpOrigins))
		for _, o := range m.rpOrigins {
			// When RPID was not explicitly configured, require an exact hostname
			// match against configured origins so a request Host cannot widen
			// the RP ID to a parent domain.
			if m.rpID == "" {
				if o.host == rpID {
					origins = append(origins, o.origin)
				}
			} else if o.host == rpID || strings.HasSuffix(o.host, "."+rpID) {
				origins = append(origins, o.origin)
			}
		}
		if len(origins) == 0 {
			return "", nil, ErrPasskeyOriginInvalid
		}
	} else {
		canonical, ok := originMatchesRPID(reqOrigin, rpID)
		if !ok {
			return "", nil, ErrPasskeyOriginInvalid
		}
		origins = []string{canonical}
	}
	return rpID, origins, nil
}

func (m *WebAuthnManager) newWebAuthn(rpID string, origins []string) (*webauthn.WebAuthn, error) {
	requireRK := true
	return webauthn.New(&webauthn.Config{
		RPID:                              rpID,
		RPDisplayName:                     m.rpDisplayName,
		RPOrigins:                         origins,
		AttestationPreference:             protocol.PreferNoAttestation,
		ExtensionsUnsolicitedOutputPolicy: protocol.UnsolicitedOutputPolicyIgnore,
		Timeouts: webauthn.TimeoutsConfig{
			Login: webauthn.TimeoutConfig{
				Enforce:    false,
				Timeout:    m.loginChallengeTTL,
				TimeoutUVD: m.loginChallengeTTL,
			},
			Registration: webauthn.TimeoutConfig{
				Enforce:    false,
				Timeout:    m.registerChallengeTTL,
				TimeoutUVD: m.registerChallengeTTL,
			},
		},
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			RequireResidentKey: &requireRK,
			ResidentKey:        protocol.ResidentKeyRequirementRequired,
			UserVerification:   protocol.VerificationRequired,
		},
	})
}

func (m *WebAuthnManager) putChallenge(entry passkeyChallengeEntry) (string, error) {
	var raw [passkeyChallengeIDBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("identity: generate passkey challenge id: %w", err)
	}
	id := base64.RawURLEncoding.EncodeToString(raw[:])
	if entry.kind == passkeyChallengeRegister {
		entry.ownerKey = "u:" + strconv.FormatInt(entry.userID, 10)
		if err := m.registerPool.put(id, entry); err != nil {
			return "", err
		}
		return id, nil
	}
	entry.ownerKey = PasskeyIPBucket(entry.ownerKey)
	if err := m.loginPool.put(id, entry); err != nil {
		return "", err
	}
	return id, nil
}

func (m *WebAuthnManager) takeChallenge(id string, expectedKind passkeyChallengeKind) (passkeyChallengeEntry, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return passkeyChallengeEntry{}, ErrPasskeyChallengeInvalid
	}
	if expectedKind == passkeyChallengeRegister {
		return m.registerPool.take(id, expectedKind)
	}
	return m.loginPool.take(id, expectedKind)
}

// BeginRegistration starts a Passkey registration ceremony for user and returns
// a single-use challenge ID and WebAuthn creation options JSON.
func (m *WebAuthnManager) BeginRegistration(
	ctx context.Context,
	user User,
	callerSessionID int64,
	reqRPID, reqOrigin string,
) (string, json.RawMessage, error) {
	if m == nil || m.identity == nil {
		return "", nil, errNilRepository
	}
	if user.Disabled {
		return "", nil, ErrDisabled
	}
	freshUser, existing, err := m.identity.listUserPasskeysWithUser(ctx, user.ID, true, callerSessionID)
	if err != nil {
		return "", nil, err
	}
	if len(existing) >= MaxPasskeysPerUser {
		return "", nil, ErrPasskeyLimitReached
	}

	rpID, origins, err := m.effectiveRP(reqRPID, reqOrigin)
	if err != nil {
		return "", nil, err
	}
	wa, err := m.newWebAuthn(rpID, origins)
	if err != nil {
		return "", nil, fmt.Errorf("%w: %v", ErrPasskeyOriginInvalid, err)
	}

	waUser := newWebAuthnUser(freshUser, existing)
	exclusions := make([]protocol.CredentialDescriptor, 0, len(existing))
	for _, pk := range existing {
		cred := pk.toWebAuthnCredential()
		exclusions = append(exclusions, cred.Descriptor())
	}

	opts := []webauthn.RegistrationOption{}
	if len(exclusions) > 0 {
		opts = append(opts, webauthn.WithExclusions(exclusions))
	}
	creation, sessData, err := wa.BeginRegistration(waUser, opts...)
	if err != nil {
		return "", nil, fmt.Errorf("identity: begin passkey registration: %w", err)
	}

	optionsBytes, err := json.Marshal(creation)
	if err != nil {
		return "", nil, fmt.Errorf("identity: marshal passkey registration options: %w", err)
	}
	challengeID, err := m.putChallenge(passkeyChallengeEntry{
		kind:        passkeyChallengeRegister,
		userID:      user.ID,
		rpID:        rpID,
		origins:     origins,
		sessionData: *sessData,
	})
	if err != nil {
		return "", nil, err
	}
	return challengeID, json.RawMessage(optionsBytes), nil
}

// FinishRegistration verifies a client's attestation response and persists the
// new Passkey for user after checking caller auth_gen / session liveness.
func (m *WebAuthnManager) FinishRegistration(
	ctx context.Context,
	user User,
	caller PasskeyCallerAuth,
	challengeID, name string,
	rawCredential json.RawMessage,
	reqRPID, reqOrigin string,
) (Passkey, error) {
	if m == nil || m.identity == nil {
		return Passkey{}, errNilRepository
	}
	if user.Disabled {
		return Passkey{}, ErrDisabled
	}
	freshUser, err := m.identity.GetUser(ctx, user.ID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return Passkey{}, ErrSessionRevoked
		}
		return Passkey{}, err
	}
	if freshUser.Disabled {
		return Passkey{}, ErrDisabled
	}
	if caller.SessionID > 0 {
		livenessNow := m.now().UTC()
		if m.identity.now != nil {
			livenessNow = m.identity.now().UTC()
		}
		alive, lErr := m.identity.isSessionActive(ctx, user.ID, caller.SessionID, livenessNow)
		if lErr != nil {
			return Passkey{}, lErr
		}
		if !alive {
			return Passkey{}, ErrSessionRevoked
		}
	} else if caller.ExpectedAuthGen > 0 && freshUser.AuthGen != caller.ExpectedAuthGen {
		return Passkey{}, ErrSessionRevoked
	}
	rpID, origins, err := m.effectiveRP(reqRPID, reqOrigin)
	if err != nil {
		return Passkey{}, err
	}
	trimmedChallengeID := strings.TrimSpace(challengeID)
	if trimmedChallengeID == "" {
		return Passkey{}, ErrPasskeyChallengeInvalid
	}
	entry, err := m.takeChallenge(trimmedChallengeID, passkeyChallengeRegister)
	if err != nil {
		return Passkey{}, err
	}
	if entry.userID != user.ID || rpID != entry.rpID || !slices.Equal(origins, entry.origins) {
		return Passkey{}, ErrPasskeyChallengeInvalid
	}

	wa, err := m.newWebAuthn(entry.rpID, entry.origins)
	if err != nil {
		return Passkey{}, fmt.Errorf("%w: %v", ErrPasskeyOriginInvalid, err)
	}
	parsed, err := protocol.ParseCredentialCreationResponseBytes(rawCredential)
	if err != nil {
		return Passkey{}, fmt.Errorf("%w: %v", ErrUnauthorized, err)
	}
	// CreateCredential verifies attestation cryptographically and does not need
	// existing credentials; CreateUserPasskey enforces caller auth + cap atomically.
	waUser := newWebAuthnUser(user, nil)
	cred, err := wa.CreateCredential(waUser, entry.sessionData, parsed)
	if err != nil {
		return Passkey{}, fmt.Errorf("%w: %v", ErrUnauthorized, err)
	}

	transports := sanitizePasskeyTransports(cred.Transport)

	return m.identity.CreateUserPasskey(ctx, Passkey{
		UserID:            user.ID,
		Name:              NormalizePasskeyName(name),
		CredentialID:      slices.Clone(cred.ID),
		PublicKey:         slices.Clone(cred.PublicKey),
		AttestationType:   cred.AttestationType,
		AttestationFormat: cred.AttestationFormat,
		AAGUID:            slices.Clone(cred.Authenticator.AAGUID),
		SignCount:         cred.Authenticator.SignCount,
		CloneWarning:      cred.Authenticator.CloneWarning,
		UserPresent:       cred.Flags.UserPresent,
		UserVerified:      cred.Flags.UserVerified,
		BackupEligible:    cred.Flags.BackupEligible,
		BackupState:       cred.Flags.BackupState,
		Transports:        transports,
		CreatedAt:         m.now().UTC(),
	}, caller)
}

// RegisterPoolFullForUser performs a read-only check of whether the global
// Passkey registration challenge pool is currently full for userID and returns
// the exact remaining TTL before the oldest active slot expires.
func (m *WebAuthnManager) RegisterPoolFullForUser(userID int64) (bool, time.Duration) {
	if m == nil || m.registerPool == nil {
		return false, 0
	}
	return m.registerPool.isFullForOwner("u:" + strconv.FormatInt(userID, 10))
}

// LoginPoolFullForIP performs a read-only check of whether clientIP's login
// challenge quota (or the global login challenge pool) is currently full and
// returns the exact remaining TTL before the next slot frees up.
func (m *WebAuthnManager) LoginPoolFullForIP(clientIP string) (bool, time.Duration) {
	if m == nil || m.loginPool == nil {
		return false, 0
	}
	return m.loginPool.isFullForOwner(PasskeyIPBucket(clientIP))
}

// BeginLogin starts a passwordless discoverable Passkey assertion ceremony,
// bounding concurrent unauthenticated challenges per client IP bucket.
func (m *WebAuthnManager) BeginLogin(reqRPID, reqOrigin, clientIP string) (string, json.RawMessage, error) {
	if m == nil || m.identity == nil {
		return "", nil, errNilRepository
	}
	if _, err := m.identity.passkeyRepo(); err != nil {
		return "", nil, err
	}
	rpID, origins, err := m.effectiveRP(reqRPID, reqOrigin)
	if err != nil {
		return "", nil, err
	}
	wa, err := m.newWebAuthn(rpID, origins)
	if err != nil {
		return "", nil, fmt.Errorf("%w: %v", ErrPasskeyOriginInvalid, err)
	}

	assertion, sessData, err := wa.BeginDiscoverableLogin(
		webauthn.WithUserVerification(protocol.VerificationRequired),
	)
	if err != nil {
		return "", nil, fmt.Errorf("identity: begin passkey login: %w", err)
	}
	optionsBytes, err := json.Marshal(assertion)
	if err != nil {
		return "", nil, fmt.Errorf("identity: marshal passkey login options: %w", err)
	}
	challengeID, err := m.putChallenge(passkeyChallengeEntry{
		kind:        passkeyChallengeLogin,
		ownerKey:    clientIP,
		rpID:        rpID,
		origins:     origins,
		sessionData: *sessData,
	})
	if err != nil {
		return "", nil, err
	}
	return challengeID, json.RawMessage(optionsBytes), nil
}

// FinishLogin verifies a discoverable Passkey assertion and issues a native session.
func (m *WebAuthnManager) FinishLogin(
	ctx context.Context,
	challengeID string,
	rawCredential json.RawMessage,
	reqRPID, reqOrigin, clientName, deviceID string,
	ttl time.Duration,
) (string, Principal, error) {
	return m.FinishLoginWithOptions(
		ctx,
		challengeID,
		rawCredential,
		reqRPID,
		reqOrigin,
		clientName,
		deviceID,
		ttl,
		AuthenticateOptions{},
	)
}

// FinishLoginWithOptions verifies a discoverable Passkey assertion and applies
// optional post-verification policy checks (such as RequireAdmin) before issuing
// a native session.
func (m *WebAuthnManager) FinishLoginWithOptions(
	ctx context.Context,
	challengeID string,
	rawCredential json.RawMessage,
	reqRPID, reqOrigin, clientName, deviceID string,
	ttl time.Duration,
	opts AuthenticateOptions,
) (string, Principal, error) {
	if m == nil || m.identity == nil {
		return "", Principal{}, errNilRepository
	}
	rpID, origins, err := m.effectiveRP(reqRPID, reqOrigin)
	if err != nil {
		return "", Principal{}, err
	}
	entry, err := m.takeChallenge(challengeID, passkeyChallengeLogin)
	if err != nil {
		return "", Principal{}, err
	}
	if rpID != entry.rpID || !slices.Equal(origins, entry.origins) {
		return "", Principal{}, ErrPasskeyChallengeInvalid
	}

	wa, err := m.newWebAuthn(entry.rpID, entry.origins)
	if err != nil {
		return "", Principal{}, fmt.Errorf("%w: %v", ErrPasskeyOriginInvalid, err)
	}
	parsed, err := protocol.ParseCredentialRequestResponseBytes(rawCredential)
	if err != nil {
		return "", Principal{}, fmt.Errorf("%w: %v", ErrUnauthorized, err)
	}

	var (
		matchedPasskey Passkey
		matchedUser    User
		lookupInfraErr error
	)
	handler := func(rawID, userHandle []byte) (webauthn.User, error) {
		// Decouple credential lookup from caller cancellation so dropping TCP
		// mid-flight on a cloned assertion cannot abort clone detection/quarantine;
		// CompletePasskeyLogin still honors ctx.Err() before committing legitimate logins.
		lookupCtx, cancelLookup := context.WithTimeout(context.WithoutCancel(ctx), passkeyQuarantineTimeout)
		defer cancelLookup()
		pk, u, lookupErr := m.identity.GetPasskeyByCredentialID(lookupCtx, rawID)
		if lookupErr != nil {
			if errors.Is(lookupErr, ErrNotFound) {
				return nil, ErrUnauthorized
			}
			lookupInfraErr = lookupErr
			return nil, lookupErr
		}
		if len(userHandle) > 0 {
			uid, ok := decodeWebAuthnUserID(userHandle)
			if !ok || uid != pk.UserID {
				return nil, ErrUnauthorized
			}
		}
		matchedPasskey = pk
		matchedUser = u
		return newWebAuthnUser(u, []Passkey{pk}), nil
	}

	_, cred, err := wa.ValidatePasskeyLogin(handler, entry.sessionData, parsed)
	if err != nil {
		if lookupInfraErr != nil {
			return "", Principal{}, lookupInfraErr
		}
		return "", Principal{}, fmt.Errorf("%w: %v", ErrUnauthorized, err)
	}
	if matchedPasskey.ID <= 0 || matchedUser.ID <= 0 {
		return "", Principal{}, ErrUnauthorized
	}

	rawToken, principal, authErr := m.identity.AuthenticatePasskeyWithOptions(
		ctx,
		matchedUser.ID,
		matchedPasskey.ID,
		parsed.Response.AuthenticatorData.Counter,
		cred.Flags.UserPresent,
		cred.Flags.UserVerified,
		cred.Flags.BackupEligible,
		cred.Flags.BackupState,
		clientName,
		deviceID,
		ttl,
		opts,
	)
	if authErr != nil {
		var cloneErr *PasskeyClonedError
		if errors.As(authErr, &cloneErr) {
			cloneErr.RPID = entry.rpID
		}
		return "", Principal{}, authErr
	}
	return rawToken, principal, nil
}

func encodeWebAuthnUserID(userID int64) []byte {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(userID))
	return buf[:]
}

func decodeWebAuthnUserID(raw []byte) (int64, bool) {
	if len(raw) != 8 {
		return 0, false
	}
	v := binary.BigEndian.Uint64(raw)
	if v == 0 || v > uint64(1<<63-1) {
		return 0, false
	}
	return int64(v), true
}

type webauthnUser struct {
	user  User
	creds []webauthn.Credential
}

func newWebAuthnUser(u User, passkeys []Passkey) webauthnUser {
	creds := make([]webauthn.Credential, 0, len(passkeys))
	for _, pk := range passkeys {
		creds = append(creds, pk.toWebAuthnCredential())
	}
	return webauthnUser{user: u, creds: creds}
}

func (u webauthnUser) WebAuthnID() []byte                         { return encodeWebAuthnUserID(u.user.ID) }
func (u webauthnUser) WebAuthnName() string                       { return u.user.Username }
func (u webauthnUser) WebAuthnDisplayName() string                { return u.user.Username }
func (u webauthnUser) WebAuthnCredentials() []webauthn.Credential { return u.creds }

func (p Passkey) toWebAuthnCredential() webauthn.Credential {
	transports := make([]protocol.AuthenticatorTransport, 0, len(p.Transports))
	for _, tr := range p.Transports {
		if tr != "" {
			transports = append(transports, protocol.AuthenticatorTransport(tr))
		}
	}
	return webauthn.Credential{
		ID:                slices.Clone(p.CredentialID),
		PublicKey:         slices.Clone(p.PublicKey),
		AttestationType:   p.AttestationType,
		AttestationFormat: p.AttestationFormat,
		Transport:         transports,
		Flags: webauthn.CredentialFlags{
			UserPresent:    p.UserPresent,
			UserVerified:   p.UserVerified,
			BackupEligible: p.BackupEligible,
			BackupState:    p.BackupState,
		},
		Authenticator: webauthn.Authenticator{
			AAGUID:       slices.Clone(p.AAGUID),
			SignCount:    p.SignCount,
			CloneWarning: p.CloneWarning,
		},
	}
}
