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
)

// Sentinel errors specific to WebAuthn Passkey ceremonies.
var (
	ErrPasskeyChallengeInvalid = errors.New("identity: invalid or expired passkey challenge")
	ErrPasskeyLimitReached     = errors.New("identity: maximum passkeys per user reached")
	ErrPasskeyOriginInvalid    = errors.New("identity: invalid webauthn rp id or origin")
	ErrSessionRevoked          = errors.New("identity: caller session revoked or superseded")
)

// PasskeyRateLimitError wraps ErrRateLimited with a retry-after window.
type PasskeyRateLimitError struct {
	RetryAfter time.Duration
}

func (e *PasskeyRateLimitError) Error() string { return ErrRateLimited.Error() }
func (e *PasskeyRateLimitError) Unwrap() error { return ErrRateLimited }

// PasskeyRepository is an optional Repository extension for persisting WebAuthn
// Passkey credentials in PostgreSQL or in-memory test stores.
type PasskeyRepository interface {
	CreatePasskey(ctx context.Context, pk Passkey, now time.Time) (Passkey, error)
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
	) (User, Session, error)
	DeleteUserPasskey(ctx context.Context, userID, passkeyID int64) error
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

// ListUserPasskeys returns all bound Passkeys for userID. It verifies that the
// target user exists before checking PasskeyRepository availability so callers
// consistently receive ErrNotFound for unknown user IDs.
func (s *Service) ListUserPasskeys(ctx context.Context, userID int64) ([]Passkey, error) {
	if s == nil || s.repo == nil {
		return nil, errNilRepository
	}
	if userID <= 0 {
		return nil, ErrNotFound
	}
	if _, err := s.repo.GetUser(ctx, userID); err != nil {
		return nil, err
	}
	pkRepo, err := s.passkeyRepo()
	if err != nil {
		return nil, err
	}
	return pkRepo.ListUserPasskeys(ctx, userID)
}

// CreateUserPasskey persists a verified Passkey for pk.UserID, enforcing
// account active state and MaxPasskeysPerUser atomically.
func (s *Service) CreateUserPasskey(ctx context.Context, pk Passkey) (Passkey, error) {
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
	return pkRepo.CreatePasskey(ctx, pk, now)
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

// DeleteOwnPasskey removes a Passkey owned by userID. Removing the user's last
// Passkey automatically restores password login on the native Web edge.
func (s *Service) DeleteOwnPasskey(ctx context.Context, userID, passkeyID int64) error {
	pkRepo, err := s.passkeyRepo()
	if err != nil {
		return err
	}
	if userID <= 0 || passkeyID <= 0 {
		return ErrNotFound
	}
	return pkRepo.DeleteUserPasskey(ctx, userID, passkeyID)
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
// single atomic transaction and issues a standard native auth_sessions token.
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
	user, sess, err := pkRepo.CompletePasskeyLogin(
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
		return "", Principal{}, err
	}

	return rawToken, Principal{
		User:       user,
		SessionID:  sess.ID,
		Protocol:   sess.Protocol,
		DeviceID:   sess.DeviceID,
		ClientName: sess.ClientName,
		ExpiresAt:  sess.ExpiresAt,
	}, nil
}

// PasskeyIPBucket normalizes a client IP into a rate-limit/challenge bucket
// key: IPv4 addresses keep /32 precision, IPv6 addresses are masked to /64, and
// empty or unparseable values share the "unknown" bucket.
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
// (rejecting paths, queries, fragments, userinfo, percent-encoding, and invalid
// ports) and returns its canonical lowercase origin and hostname.
func CanonicalizeWebAuthnOrigin(rawOrigin string) (canonical, host string, ok bool) {
	if rawOrigin == "" || strings.TrimSpace(rawOrigin) != rawOrigin || strings.ContainsAny(rawOrigin, " \t\r\n%?#\\") {
		return "", "", false
	}
	u, err := url.Parse(rawOrigin)
	if err != nil || u.User != nil || u.Path != "" || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return "", "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "https" && scheme != "http") || strings.HasSuffix(u.Host, ":") {
		return "", "", false
	}
	host = strings.ToLower(u.Hostname())
	if host == "" {
		return "", "", false
	}
	formattedHost := host
	if strings.HasPrefix(u.Host, "[") || strings.Contains(host, ":") {
		addr, perr := netip.ParseAddr(host)
		if perr != nil || !addr.Is6() || addr.Zone() != "" {
			return "", "", false
		}
		host = addr.String()
		formattedHost = "[" + host + "]"
	}
	port := u.Port()
	if port != "" {
		n, perr := strconv.Atoi(port)
		if port[0] == '0' || perr != nil || n <= 0 || n > 65535 {
			return "", "", false
		}
		if (scheme == "https" && n == 443) || (scheme == "http" && n == 80) {
			port = ""
		} else {
			port = strconv.Itoa(n)
		}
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

// ValidateWebAuthnConfig validates optional explicit GOBY_WEBAUTHN_RP_ID and
// GOBY_WEBAUTHN_RP_ORIGINS values at startup via go-webauthn and verifies that
// configured origins belong to the configured RP ID domain.
func ValidateWebAuthnConfig(rpID string, rpOrigins []string) error {
	if strings.TrimSpace(rpID) != rpID {
		return fmt.Errorf("invalid RP ID %q: contains surrounding whitespace", rpID)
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
		} else if firstOriginHost == "" {
			firstOriginHost = host
		} else if host != firstOriginHost {
			return fmt.Errorf("GOBY_WEBAUTHN_RP_ID is required when GOBY_WEBAUTHN_RP_ORIGINS spans multiple hostnames (%q and %q)", firstOriginHost, host)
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
	}
}

func (p *passkeyChallengePool) put(id string, entry passkeyChallengeEntry) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now()
	var (
		ownerCount   int
		oldestOwner  string
		oldestOwnerT time.Time
		oldestAllT   time.Time
	)
	for existingID, ent := range p.entries {
		if !now.Before(ent.expiresAt) {
			delete(p.entries, existingID)
			continue
		}
		if oldestAllT.IsZero() || ent.expiresAt.Before(oldestAllT) {
			oldestAllT = ent.expiresAt
		}
		if ent.ownerKey == entry.ownerKey {
			ownerCount++
			if oldestOwner == "" || ent.expiresAt.Before(oldestOwnerT) {
				oldestOwner = existingID
				oldestOwnerT = ent.expiresAt
			}
		}
	}

	if ownerCount >= p.maxPerOwner {
		if !p.evictOnOwnerCap {
			return &PasskeyRateLimitError{RetryAfter: max(oldestOwnerT.Sub(now), time.Second)}
		}
		delete(p.entries, oldestOwner)
	}
	if len(p.entries) >= p.maxCap {
		return &PasskeyRateLimitError{RetryAfter: max(oldestAllT.Sub(now), time.Second)}
	}
	entry.expiresAt = now.Add(p.ttl)
	p.entries[id] = entry
	return nil
}

func (p *passkeyChallengePool) take(id string, expectedKind passkeyChallengeKind) (passkeyChallengeEntry, error) {
	p.mu.Lock()
	now := p.now()
	entry, ok := p.entries[id]
	if ok {
		delete(p.entries, id)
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
// passwordless login ceremonies with single-use in-memory challenge pools.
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
// Any malformed explicit RPID or RPOrigins marks the manager fail-closed.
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
		rpID = m.rpOrigins[0].host
	}
	if rpID == "" {
		if strings.TrimSpace(reqRPID) != reqRPID {
			return "", nil, ErrPasskeyOriginInvalid
		}
		rpID = strings.ToLower(reqRPID)
	}
	if rpID == "" || protocol.ValidateRPID(rpID) != nil {
		return "", nil, ErrPasskeyOriginInvalid
	}

	if m.configuredOrigins {
		origins := make([]string, 0, len(m.rpOrigins))
		for _, o := range m.rpOrigins {
			if o.host == rpID || (m.rpID != "" && strings.HasSuffix(o.host, "."+rpID)) {
				origins = append(origins, o.origin)
			}
		}
		if len(origins) == 0 {
			return "", nil, ErrPasskeyOriginInvalid
		}
		return rpID, origins, nil
	}
	canonical, ok := originMatchesRPID(reqOrigin, rpID)
	if !ok {
		return "", nil, ErrPasskeyOriginInvalid
	}
	return rpID, []string{canonical}, nil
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
	reqRPID, reqOrigin string,
) (string, json.RawMessage, error) {
	if m == nil || m.identity == nil {
		return "", nil, errNilRepository
	}
	if user.Disabled {
		return "", nil, ErrDisabled
	}
	freshUser, err := m.identity.GetUser(ctx, user.ID)
	if err != nil {
		return "", nil, err
	}
	if freshUser.Disabled {
		return "", nil, ErrDisabled
	}
	existing, err := m.identity.ListUserPasskeys(ctx, user.ID)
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

	var opts []webauthn.RegistrationOption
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
// new Passkey for user.
func (m *WebAuthnManager) FinishRegistration(
	ctx context.Context,
	user User,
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
	rpID, origins, err := m.effectiveRP(reqRPID, reqOrigin)
	if err != nil {
		return Passkey{}, err
	}
	entry, err := m.takeChallenge(challengeID, passkeyChallengeRegister)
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
	waUser := newWebAuthnUser(user, nil)
	cred, err := wa.CreateCredential(waUser, entry.sessionData, parsed)
	if err != nil {
		return Passkey{}, fmt.Errorf("%w: %v", ErrUnauthorized, err)
	}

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
		Transports:        sanitizePasskeyTransports(cred.Transport),
		CreatedAt:         m.now().UTC(),
	})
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
		pk, u, lookupErr := m.identity.GetPasskeyByCredentialID(ctx, rawID)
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

	return m.identity.AuthenticatePasskeyWithOptions(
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
	if v == 0 || v > (1<<63-1) {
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
