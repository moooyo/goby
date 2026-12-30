package identity

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
)

const (
	defaultPasskeyChallengeTTL         = 5 * time.Minute
	defaultMaxPasskeyLoginChallenges   = 1024
	defaultMaxPasskeyRegChallenges     = 512
	defaultMaxPasskeyRegPerUser        = 8
	maxPasskeysPerUser                 = 32
	maxPasskeyNameRunes                = 64
	passkeyChallengeIDBytes            = 32
)

// Sentinel errors specific to WebAuthn Passkey ceremonies.
var (
	ErrPasskeyChallengeInvalid = errors.New("identity: invalid or expired passkey challenge")
	ErrPasskeyLimitReached     = errors.New("identity: maximum passkeys per user reached")
	ErrPasskeyOriginInvalid    = errors.New("identity: invalid webauthn rp id or origin")
)

// PasskeyRepository is an optional Repository extension for persisting WebAuthn
// Passkey credentials in PostgreSQL or in-memory test stores.
type PasskeyRepository interface {
	CreatePasskey(ctx context.Context, pk Passkey) (Passkey, error)
	ListUserPasskeys(ctx context.Context, userID int64) ([]Passkey, error)
	GetPasskeyByCredentialID(ctx context.Context, credentialID []byte) (Passkey, User, error)
	HasUserPasskeys(ctx context.Context, userID int64) (bool, error)
	UpdatePasskeyAfterLogin(
		ctx context.Context,
		passkeyID int64,
		expectedSignCount, nextSignCount uint32,
		cloneWarning, userPresent, userVerified, backupEligible, backupState bool,
		usedAt time.Time,
	) error
	DeleteUserPasskey(ctx context.Context, userID, passkeyID int64) error
	DeleteAllUserPasskeys(ctx context.Context, userID int64) (int64, error)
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
// target user exists so callers get ErrNotFound for unknown user IDs.
func (s *Service) ListUserPasskeys(ctx context.Context, userID int64) ([]Passkey, error) {
	pkRepo, err := s.passkeyRepo()
	if err != nil {
		return nil, err
	}
	if userID <= 0 {
		return nil, ErrNotFound
	}
	if _, err := s.repo.GetUser(ctx, userID); err != nil {
		return nil, err
	}
	return pkRepo.ListUserPasskeys(ctx, userID)
}

// CreateUserPasskey persists a verified Passkey for pk.UserID.
func (s *Service) CreateUserPasskey(ctx context.Context, pk Passkey) (Passkey, error) {
	pkRepo, err := s.passkeyRepo()
	if err != nil {
		return Passkey{}, err
	}
	if pk.UserID <= 0 || len(pk.CredentialID) == 0 || len(pk.PublicKey) == 0 {
		return Passkey{}, errors.New("identity: invalid passkey record")
	}
	existing, err := pkRepo.ListUserPasskeys(ctx, pk.UserID)
	if err != nil {
		return Passkey{}, err
	}
	if len(existing) >= maxPasskeysPerUser {
		return Passkey{}, ErrPasskeyLimitReached
	}
	pk.Name = NormalizePasskeyName(pk.Name)
	if pk.CreatedAt.IsZero() {
		pk.CreatedAt = s.now().UTC()
	} else {
		pk.CreatedAt = pk.CreatedAt.UTC()
	}
	return pkRepo.CreatePasskey(ctx, pk)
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

// ClearUserPasskeys deletes all bound Passkeys for userID (administrative
// recovery for lost Passkey devices).
func (s *Service) ClearUserPasskeys(ctx context.Context, userID int64) (int64, error) {
	pkRepo, err := s.passkeyRepo()
	if err != nil {
		return 0, err
	}
	if userID <= 0 {
		return 0, ErrNotFound
	}
	if _, err := s.repo.GetUser(ctx, userID); err != nil {
		return 0, err
	}
	return pkRepo.DeleteAllUserPasskeys(ctx, userID)
}

// AuthenticatePasskey completes a verified WebAuthn Passkey assertion,
// enforcing disabled account policy, atomic monotonic sign_count/clone checks,
// and issuing a standard native auth_sessions token and Principal.
func (s *Service) AuthenticatePasskey(
	ctx context.Context,
	userID, passkeyID int64,
	expectedSignCount, nextSignCount uint32,
	cloneWarning, userPresent, userVerified, backupEligible, backupState bool,
	clientName, deviceID string,
	ttl time.Duration,
) (string, Principal, error) {
	pkRepo, err := s.passkeyRepo()
	if err != nil {
		return "", Principal{}, err
	}
	user, err := s.repo.GetUser(ctx, userID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return "", Principal{}, ErrUnauthorized
		}
		return "", Principal{}, err
	}
	if user.Disabled {
		return "", Principal{}, ErrDisabled
	}

	now := s.now().UTC()
	if cloneWarning {
		_ = pkRepo.UpdatePasskeyAfterLogin(
			ctx,
			passkeyID,
			expectedSignCount,
			nextSignCount,
			true,
			userPresent,
			userVerified,
			backupEligible,
			backupState,
			now,
		)
		return "", Principal{}, ErrPasskeyCloned
	}

	if err := pkRepo.UpdatePasskeyAfterLogin(
		ctx,
		passkeyID,
		expectedSignCount,
		nextSignCount,
		false,
		userPresent,
		userVerified,
		backupEligible,
		backupState,
		now,
	); err != nil {
		return "", Principal{}, err
	}

	rawToken, tokenHash, err := generateSessionToken()
	if err != nil {
		return "", Principal{}, fmt.Errorf("identity: generate token: %w", err)
	}
	if ttl <= 0 {
		ttl = DefaultSessionTTL
	}

	sess, err := s.repo.CreateSession(ctx, Session{
		UserID:          user.ID,
		ExpectedAuthGen: user.AuthGen,
		ClientName:      clientName,
		DeviceID:        deviceID,
		Protocol:        DefaultProtocol,
		ExpiresAt:       now.Add(ttl),
		LastSeenAt:      now,
		CreatedAt:       now,
	}, tokenHash)
	if err != nil {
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
	rpID        string
	origins     []string
	sessionData webauthn.SessionData
	expiresAt   time.Time
}

// WebAuthnManager orchestrates WebAuthn Passkey registration and discoverable
// passwordless login ceremonies with isolated, bounded, single-use in-memory
// challenge pools.
type WebAuthnManager struct {
	identity              *Service
	rpDisplayName         string
	rpID                  string
	rpOrigins             []string
	challengeTTL          time.Duration
	maxLoginChallenges    int
	maxRegisterChallenges int
	now                   func() time.Time

	mu                 sync.Mutex
	loginChallenges    map[string]passkeyChallengeEntry
	registerChallenges map[string]passkeyChallengeEntry
}

// NewWebAuthnManager constructs a WebAuthnManager with safe defaults.
func NewWebAuthnManager(cfg WebAuthnConfig) *WebAuthnManager {
	displayName := strings.TrimSpace(cfg.RPDisplayName)
	if displayName == "" {
		displayName = "Goby"
	}
	ttl := cfg.ChallengeTTL
	if ttl <= 0 {
		ttl = defaultPasskeyChallengeTTL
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
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	origins := make([]string, 0, len(cfg.RPOrigins))
	for _, o := range cfg.RPOrigins {
		if trimmed := strings.TrimSpace(o); trimmed != "" {
			origins = append(origins, trimmed)
		}
	}
	return &WebAuthnManager{
		identity:              cfg.Identity,
		rpDisplayName:         displayName,
		rpID:                  strings.ToLower(strings.TrimSpace(cfg.RPID)),
		rpOrigins:             origins,
		challengeTTL:          ttl,
		maxLoginChallenges:    maxLogin,
		maxRegisterChallenges: maxReg,
		now:                   nowFn,
		loginChallenges:       make(map[string]passkeyChallengeEntry),
		registerChallenges:    make(map[string]passkeyChallengeEntry),
	}
}

func (m *WebAuthnManager) effectiveRP(reqRPID, reqOrigin string) (string, []string, error) {
	rpID := m.rpID
	if rpID == "" {
		rpID = strings.ToLower(strings.TrimSpace(reqRPID))
	}
	if rpID == "" || strings.ContainsAny(rpID, " \t\r\n/:@") {
		return "", nil, ErrPasskeyOriginInvalid
	}

	var origins []string
	if len(m.rpOrigins) > 0 {
		origins = slices.Clone(m.rpOrigins)
	} else {
		o := strings.TrimSpace(reqOrigin)
		if o == "" || (!strings.HasPrefix(o, "https://") && !strings.HasPrefix(o, "http://")) {
			return "", nil, ErrPasskeyOriginInvalid
		}
		origins = []string{o}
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
	now := m.now().UTC()
	entry.expiresAt = now.Add(m.challengeTTL)

	m.mu.Lock()
	defer m.mu.Unlock()

	pool := m.loginChallenges
	maxCap := m.maxLoginChallenges
	if entry.kind == passkeyChallengeRegister {
		pool = m.registerChallenges
		maxCap = m.maxRegisterChallenges
	}

	for k, v := range pool {
		if !now.Before(v.expiresAt) {
			delete(pool, k)
		}
	}

	if entry.kind == passkeyChallengeRegister {
		userCount := 0
		var oldestUserKey string
		var oldestUserExp time.Time
		for k, v := range pool {
			if v.userID == entry.userID {
				userCount++
				if oldestUserKey == "" || v.expiresAt.Before(oldestUserExp) {
					oldestUserKey = k
					oldestUserExp = v.expiresAt
				}
			}
		}
		if userCount >= defaultMaxPasskeyRegPerUser && oldestUserKey != "" {
			delete(pool, oldestUserKey)
		}
	}

	// Refuse new challenges when the pool is full of active unexpired ceremonies
	// rather than evicting legitimate in-flight challenges.
	if len(pool) >= maxCap {
		return "", ErrRateLimited
	}
	pool[id] = entry
	return id, nil
}

func (m *WebAuthnManager) takeChallenge(id string, expectedKind passkeyChallengeKind) (passkeyChallengeEntry, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return passkeyChallengeEntry{}, ErrPasskeyChallengeInvalid
	}
	now := m.now().UTC()

	m.mu.Lock()
	pool := m.loginChallenges
	if expectedKind == passkeyChallengeRegister {
		pool = m.registerChallenges
	}
	entry, ok := pool[id]
	if ok {
		delete(pool, id)
	}
	m.mu.Unlock()

	if !ok || entry.kind != expectedKind || !now.Before(entry.expiresAt) {
		return passkeyChallengeEntry{}, ErrPasskeyChallengeInvalid
	}
	return entry, nil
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
	existing, err := m.identity.ListUserPasskeys(ctx, user.ID)
	if err != nil {
		return "", nil, err
	}
	if len(existing) >= maxPasskeysPerUser {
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

	waUser := newWebAuthnUser(user, existing)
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
	entry, err := m.takeChallenge(challengeID, passkeyChallengeRegister)
	if err != nil {
		return Passkey{}, err
	}
	if entry.userID != user.ID {
		return Passkey{}, ErrPasskeyChallengeInvalid
	}
	rpID, origins, err := m.effectiveRP(reqRPID, reqOrigin)
	if err != nil {
		return Passkey{}, err
	}
	if rpID != entry.rpID || !slices.Equal(origins, entry.origins) {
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
	existing, err := m.identity.ListUserPasskeys(ctx, user.ID)
	if err != nil {
		return Passkey{}, err
	}
	waUser := newWebAuthnUser(user, existing)
	cred, err := wa.CreateCredential(waUser, entry.sessionData, parsed)
	if err != nil {
		return Passkey{}, fmt.Errorf("%w: %v", ErrUnauthorized, err)
	}

	transports := make([]string, 0, len(cred.Transport))
	for _, tr := range cred.Transport {
		if s := strings.TrimSpace(string(tr)); s != "" {
			transports = append(transports, s)
		}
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
		Transports:        transports,
		CreatedAt:         m.now().UTC(),
	})
}

// BeginLogin starts a passwordless discoverable Passkey assertion ceremony.
func (m *WebAuthnManager) BeginLogin(reqRPID, reqOrigin string) (string, json.RawMessage, error) {
	if m == nil || m.identity == nil {
		return "", nil, errNilRepository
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
	if m == nil || m.identity == nil {
		return "", Principal{}, errNilRepository
	}
	entry, err := m.takeChallenge(challengeID, passkeyChallengeLogin)
	if err != nil {
		return "", Principal{}, err
	}
	rpID, origins, err := m.effectiveRP(reqRPID, reqOrigin)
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

	cloneDetected := matchedPasskey.CloneWarning || cred.Authenticator.CloneWarning
	return m.identity.AuthenticatePasskey(
		ctx,
		matchedUser.ID,
		matchedPasskey.ID,
		matchedPasskey.SignCount,
		cred.Authenticator.SignCount,
		cloneDetected,
		cred.Flags.UserPresent,
		cred.Flags.UserVerified,
		cred.Flags.BackupEligible,
		cred.Flags.BackupState,
		clientName,
		deviceID,
		ttl,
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
