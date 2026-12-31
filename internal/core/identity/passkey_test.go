package identity

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"
	"github.com/go-webauthn/webauthn/protocol"
	"golang.org/x/crypto/bcrypt"

	"github.com/moooyo/goby/internal/platform/pg/pgtest"
)

// softWebAuthnAuthenticator simulates a real FIDO2 P-256 Passkey authenticator
// producing spec-compliant CBOR attestation objects and ECDSA assertions.
type softWebAuthnAuthenticator struct {
	key        *ecdsa.PrivateKey
	credID     []byte
	userHandle []byte
	rpID       string
	signCount  uint32
}

func newSoftWebAuthnAuthenticator(t *testing.T, rpID string) *softWebAuthnAuthenticator {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	credID := make([]byte, 32)
	if _, err := rand.Read(credID); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	return &softWebAuthnAuthenticator{
		key:    key,
		credID: credID,
		rpID:   rpID,
	}
}

func (a *softWebAuthnAuthenticator) createCredential(t *testing.T, origin string, creationOptions json.RawMessage) json.RawMessage {
	t.Helper()
	var parsed struct {
		PublicKey struct {
			Challenge string `json:"challenge"`
			RP        struct {
				ID string `json:"id"`
			} `json:"rp"`
			User struct {
				ID string `json:"id"`
			} `json:"user"`
		} `json:"publicKey"`
	}
	if err := json.Unmarshal(creationOptions, &parsed); err != nil {
		t.Fatalf("unmarshal creation options: %v", err)
	}
	userHandle, err := base64.RawURLEncoding.DecodeString(parsed.PublicKey.User.ID)
	if err != nil {
		t.Fatalf("decode user.id: %v", err)
	}
	a.userHandle = userHandle

	rpID := parsed.PublicKey.RP.ID
	if rpID == "" {
		rpID = a.rpID
	}
	rpHash := sha256.Sum256([]byte(rpID))

	// COSE_Key EC2 P-256 (-7 = ES256, kty=2, crv=1)
	xBytes := make([]byte, 32)
	yBytes := make([]byte, 32)
	a.key.X.FillBytes(xBytes)
	a.key.Y.FillBytes(yBytes)
	coseKey, err := cbor.Marshal(map[int]any{
		1:  2,      // kty: EC2
		3:  -7,     // alg: ES256
		-1: 1,      // crv: P-256
		-2: xBytes, // x
		-3: yBytes, // y
	})
	if err != nil {
		t.Fatalf("marshal cose key: %v", err)
	}

	// authData = rpIdHash(32) || flags(1) || signCount(4) || aaguid(16) || credIdLen(2) || credId || coseKey
	// Flags: UP(0x01) | UV(0x04) | BE(0x08) | BS(0x10) | AT(0x40) = 0x5d
	var authData bytes.Buffer
	authData.Write(rpHash[:])
	authData.WriteByte(0x01 | 0x04 | 0x08 | 0x10 | 0x40)
	_ = binary.Write(&authData, binary.BigEndian, a.signCount)
	authData.Write(make([]byte, 16))
	_ = binary.Write(&authData, binary.BigEndian, uint16(len(a.credID)))
	authData.Write(a.credID)
	authData.Write(coseKey)

	attObj, err := cbor.Marshal(map[string]any{
		"fmt":      "none",
		"attStmt":  map[string]any{},
		"authData": authData.Bytes(),
	})
	if err != nil {
		t.Fatalf("marshal attestationObject: %v", err)
	}

	clientData, err := json.Marshal(map[string]any{
		"type":      "webauthn.create",
		"challenge": parsed.PublicKey.Challenge,
		"origin":    origin,
	})
	if err != nil {
		t.Fatalf("marshal clientDataJSON: %v", err)
	}

	credIDB64 := base64.RawURLEncoding.EncodeToString(a.credID)
	resp, err := json.Marshal(map[string]any{
		"id":    credIDB64,
		"rawId": credIDB64,
		"type":  "public-key",
		"response": map[string]any{
			"clientDataJSON":    base64.RawURLEncoding.EncodeToString(clientData),
			"attestationObject": base64.RawURLEncoding.EncodeToString(attObj),
			"transports":        []string{"internal"},
		},
	})
	if err != nil {
		t.Fatalf("marshal creation response: %v", err)
	}
	return resp
}

func (a *softWebAuthnAuthenticator) assertLoginWithOptions(t *testing.T, origin string, assertionOptions json.RawMessage, userVerified bool, overrideSignCount *uint32) json.RawMessage {
	t.Helper()
	var parsed struct {
		PublicKey struct {
			Challenge string `json:"challenge"`
			RPID      string `json:"rpId"`
		} `json:"publicKey"`
	}
	if err := json.Unmarshal(assertionOptions, &parsed); err != nil {
		t.Fatalf("unmarshal assertion options: %v", err)
	}
	rpID := parsed.PublicKey.RPID
	if rpID == "" {
		rpID = a.rpID
	}
	rpHash := sha256.Sum256([]byte(rpID))
	sc := a.signCount + 1
	if overrideSignCount != nil {
		sc = *overrideSignCount
	} else {
		a.signCount = sc
	}

	var flags byte = 0x01 | 0x08 | 0x10 // UP | BE | BS
	if userVerified {
		flags |= 0x04 // UV
	}

	var authData bytes.Buffer
	authData.Write(rpHash[:])
	authData.WriteByte(flags)
	_ = binary.Write(&authData, binary.BigEndian, sc)

	clientData, err := json.Marshal(map[string]any{
		"type":      "webauthn.get",
		"challenge": parsed.PublicKey.Challenge,
		"origin":    origin,
	})
	if err != nil {
		t.Fatalf("marshal clientDataJSON: %v", err)
	}
	clientDataHash := sha256.Sum256(clientData)

	signedPayload := append(slices.Clone(authData.Bytes()), clientDataHash[:]...)
	digest := sha256.Sum256(signedPayload)
	sig, err := ecdsa.SignASN1(rand.Reader, a.key, digest[:])
	if err != nil {
		t.Fatalf("SignASN1: %v", err)
	}

	credIDB64 := base64.RawURLEncoding.EncodeToString(a.credID)
	resp, err := json.Marshal(map[string]any{
		"id":    credIDB64,
		"rawId": credIDB64,
		"type":  "public-key",
		"response": map[string]any{
			"clientDataJSON":    base64.RawURLEncoding.EncodeToString(clientData),
			"authenticatorData": base64.RawURLEncoding.EncodeToString(authData.Bytes()),
			"signature":         base64.RawURLEncoding.EncodeToString(sig),
			"userHandle":        base64.RawURLEncoding.EncodeToString(a.userHandle),
		},
	})
	if err != nil {
		t.Fatalf("marshal assertion response: %v", err)
	}
	return resp
}

func (a *softWebAuthnAuthenticator) assertLogin(t *testing.T, origin string, assertionOptions json.RawMessage) json.RawMessage {
	t.Helper()
	return a.assertLoginWithOptions(t, origin, assertionOptions, true, nil)
}

type memPasskeyRepo struct {
	Repository
	mu         sync.Mutex
	nextUserID int64
	nextSessID int64
	nextPKID   int64
	users      map[int64]User
	sessions   map[string]Session
	passkeys   map[int64]Passkey
	lookupErr  error
	updateErr  error
}

func newMemPasskeyRepo() *memPasskeyRepo {
	return &memPasskeyRepo{
		users:    make(map[int64]User),
		sessions: make(map[string]Session),
		passkeys: make(map[int64]Passkey),
	}
}

func (r *memPasskeyRepo) CreateUser(_ context.Context, u User) (User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextUserID++
	u.ID = r.nextUserID
	if u.AuthGen <= 0 {
		u.AuthGen = 1
	}
	if u.PolicyVersion <= 0 {
		u.PolicyVersion = 1
	}
	r.users[u.ID] = u.Clone()
	return u.Clone(), nil
}

func (r *memPasskeyRepo) GetUser(_ context.Context, id int64) (User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.users[id]
	if !ok {
		return User{}, ErrNotFound
	}
	return u.Clone(), nil
}

func (r *memPasskeyRepo) GetUserByUsername(_ context.Context, username string) (User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, u := range r.users {
		if u.Username == username {
			return u.Clone(), nil
		}
	}
	return User{}, ErrNotFound
}

func (r *memPasskeyRepo) SetUserDisabled(_ context.Context, userID int64, disabled bool, now time.Time) (UserAuthState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.users[userID]
	if !ok {
		return UserAuthState{}, ErrNotFound
	}
	u.Disabled = disabled
	u.AuthGen++
	u.UpdatedAt = now
	r.users[userID] = u
	return u.AuthState(), nil
}

func (r *memPasskeyRepo) CreateSession(_ context.Context, s Session, tokenHash []byte) (Session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s.RequireAdmin {
		u, ok := r.users[s.UserID]
		if !ok {
			return Session{}, ErrUnauthorized
		}
		if !u.IsAdmin() {
			return Session{}, ErrAdminRequired
		}
	}
	if s.RequireNoPasskeys {
		for _, pk := range r.passkeys {
			if pk.UserID == s.UserID {
				return Session{}, ErrPasskeyRequired
			}
		}
	}
	r.nextSessID++
	s.ID = r.nextSessID
	r.sessions[string(tokenHash)] = s.Clone()
	return s.Clone(), nil
}

func (r *memPasskeyRepo) GetSessionByTokenHash(_ context.Context, tokenHash []byte) (Session, User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.sessions[string(tokenHash)]
	if !ok {
		return Session{}, User{}, ErrNotFound
	}
	u, ok := r.users[s.UserID]
	if !ok {
		return Session{}, User{}, ErrNotFound
	}
	return s.Clone(), u.Clone(), nil
}

func (r *memPasskeyRepo) checkCallerLocked(userID int64, caller PasskeyCallerAuth, now time.Time) error {
	u, ok := r.users[userID]
	if !ok {
		if caller.ExpectedAuthGen > 0 || caller.SessionID > 0 {
			return ErrSessionRevoked
		}
		return ErrNotFound
	}
	if u.Disabled {
		return ErrDisabled
	}
	if caller.SessionID > 0 {
		active := false
		for _, s := range r.sessions {
			if s.ID == caller.SessionID && s.UserID == userID && s.RevokedAt == nil && s.ExpiresAt.After(now) {
				active = true
				break
			}
		}
		if !active {
			return ErrSessionRevoked
		}
		return nil
	}
	if caller.ExpectedAuthGen > 0 && u.AuthGen != caller.ExpectedAuthGen {
		return ErrSessionRevoked
	}
	return nil
}

func (r *memPasskeyRepo) CreatePasskey(_ context.Context, pk Passkey, caller PasskeyCallerAuth, now time.Time) (Passkey, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if pk.CreatedAt.IsZero() {
		pk.CreatedAt = now.UTC()
	}
	if err := r.checkCallerLocked(pk.UserID, caller, now.UTC()); err != nil {
		return Passkey{}, err
	}
	count := 0
	for _, existing := range r.passkeys {
		if bytes.Equal(existing.CredentialID, pk.CredentialID) {
			return Passkey{}, ErrConflict
		}
		if existing.UserID == pk.UserID {
			count++
		}
	}
	if count >= MaxPasskeysPerUser {
		return Passkey{}, ErrPasskeyLimitReached
	}
	r.nextPKID++
	pk.ID = r.nextPKID
	r.passkeys[pk.ID] = pk.Clone()
	return pk.Clone(), nil
}

func (r *memPasskeyRepo) ListUserPasskeys(_ context.Context, userID int64) ([]Passkey, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Passkey, 0)
	for _, pk := range r.passkeys {
		if pk.UserID == userID {
			out = append(out, pk.Clone())
		}
	}
	return out, nil
}

func (r *memPasskeyRepo) GetPasskeyByCredentialID(_ context.Context, credentialID []byte) (Passkey, User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lookupErr != nil {
		return Passkey{}, User{}, r.lookupErr
	}
	for _, pk := range r.passkeys {
		if bytes.Equal(pk.CredentialID, credentialID) {
			u, ok := r.users[pk.UserID]
			if !ok {
				return Passkey{}, User{}, ErrNotFound
			}
			return pk.Clone(), u.Clone(), nil
		}
	}
	return Passkey{}, User{}, ErrNotFound
}

func (r *memPasskeyRepo) HasUserPasskeys(_ context.Context, userID int64) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, pk := range r.passkeys {
		if pk.UserID == userID {
			return true, nil
		}
	}
	return false, nil
}

func (r *memPasskeyRepo) revokeUserSessionsLocked(userID int64, now time.Time) (UserAuthState, []int64, error) {
	u, ok := r.users[userID]
	if !ok {
		return UserAuthState{}, nil, ErrNotFound
	}
	u.AuthGen++
	u.UpdatedAt = now.UTC()
	r.users[userID] = u
	var revokedIDs []int64
	ts := now.UTC()
	for k, s := range r.sessions {
		if s.UserID == userID && s.RevokedAt == nil {
			s.RevokedAt = &ts
			r.sessions[k] = s
			revokedIDs = append(revokedIDs, s.ID)
		}
	}
	return u.AuthState(), revokedIDs, nil
}

func (r *memPasskeyRepo) CompletePasskeyLogin(
	_ context.Context,
	userID, passkeyID int64,
	nextSignCount uint32,
	userPresent, userVerified, backupEligible, backupState bool,
	session Session,
	tokenHash []byte,
) (PasskeyLoginResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.updateErr != nil {
		return PasskeyLoginResult{}, r.updateErr
	}
	u, ok := r.users[userID]
	if !ok {
		return PasskeyLoginResult{}, ErrNotFound
	}
	pk, ok := r.passkeys[passkeyID]
	if !ok || pk.UserID != userID {
		return PasskeyLoginResult{}, ErrNotFound
	}
	if pk.CloneWarning {
		return PasskeyLoginResult{User: u.Clone()}, ErrPasskeyCloned
	}
	nowUTC := session.CreatedAt.UTC()
	if nowUTC.IsZero() {
		nowUTC = time.Now().UTC()
	}
	zeroSynced := pk.SignCount == 0 && nextSignCount == 0
	monotonic := nextSignCount > pk.SignCount
	if !zeroSynced && !monotonic {
		pk.CloneWarning = true
		r.passkeys[passkeyID] = pk
		st, revokedIDs, err := r.revokeUserSessionsLocked(userID, nowUTC)
		if err != nil {
			return PasskeyLoginResult{}, err
		}
		return PasskeyLoginResult{
			User:              u.Clone(),
			NewlyQuarantined:  true,
			AuthState:         st,
			RevokedSessionIDs: revokedIDs,
		}, ErrPasskeyCloned
	}
	if u.Disabled {
		return PasskeyLoginResult{}, ErrDisabled
	}
	if session.RequireAdmin && !u.IsAdmin() {
		return PasskeyLoginResult{}, ErrAdminRequired
	}
	pk.SignCount = nextSignCount
	pk.UserPresent = userPresent
	pk.UserVerified = pk.UserVerified || userVerified
	pk.BackupEligible = backupEligible
	pk.BackupState = backupState
	ts := nowUTC
	pk.LastUsedAt = &ts
	r.passkeys[passkeyID] = pk

	r.nextSessID++
	outSess := session.Clone()
	outSess.ID = r.nextSessID
	outSess.UserID = userID
	outSess.CreatedAt = nowUTC
	r.sessions[string(tokenHash)] = outSess.Clone()
	return PasskeyLoginResult{
		User:    u.Clone(),
		Session: outSess,
	}, nil
}

func (r *memPasskeyRepo) DeleteUserPasskey(_ context.Context, userID, passkeyID int64, caller PasskeyCallerAuth, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.checkCallerLocked(userID, caller, now.UTC()); err != nil {
		return err
	}
	pk, ok := r.passkeys[passkeyID]
	if !ok || pk.UserID != userID {
		return ErrNotFound
	}
	delete(r.passkeys, passkeyID)
	return nil
}

func (r *memPasskeyRepo) ClearUserPasskeysAtomic(_ context.Context, userID int64, now time.Time) (int64, UserAuthState, []int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st, revokedIDs, err := r.revokeUserSessionsLocked(userID, now)
	if err != nil {
		return 0, UserAuthState{}, nil, err
	}
	var n int64
	for id, pk := range r.passkeys {
		if pk.UserID == userID {
			delete(r.passkeys, id)
			n++
		}
	}
	return n, st, revokedIDs, nil
}

func TestWebAuthnPasskeyLifecycleAndPasswordlessPolicy(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	repo := newMemPasskeyRepo()
	svc := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(clock))
	defer svc.Close()

	mgr := NewWebAuthnManager(WebAuthnConfig{
		Identity:              svc,
		RPDisplayName:         "Goby",
		MaxLoginChallenges:    3,
		MaxRegisterChallenges: 2,
		Now:                   clock,
	})

	alice, err := svc.CreateUser(ctx, CreateUserInput{
		Username: "alice",
		Password: "secret-password-1",
		Role:     RoleAdmin,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	// 1. Before binding a Passkey, native password login works normally.
	if _, _, err := svc.Authenticate(ctx, "alice", "secret-password-1", "Web", "d1", DefaultProtocol, time.Hour); err != nil {
		t.Fatalf("native Authenticate before passkey: %v", err)
	}

	// 2. Register a Passkey via real P-256 WebAuthn ceremony (also tests uppercase RPID canonicalization).
	const rpID = "emby.example.com"
	const origin = "https://emby.example.com"
	auth := newSoftWebAuthnAuthenticator(t, rpID)

	regChallengeID, regOpts, err := mgr.BeginRegistration(ctx, alice, 0, "Emby.Example.Com", origin)
	if err != nil {
		t.Fatalf("BeginRegistration: %v", err)
	}
	regResp := auth.createCredential(t, origin, regOpts)
	pk, err := mgr.FinishRegistration(ctx, alice, PasskeyCallerAuth{}, regChallengeID, "  MacBook Touch ID  ", regResp, "EMBY.EXAMPLE.COM", origin)
	if err != nil {
		t.Fatalf("FinishRegistration: %v", err)
	}
	if pk.Name != "MacBook Touch ID" || !pk.BackupEligible || !pk.BackupState {
		t.Fatalf("unexpected persisted passkey: %+v", pk)
	}

	// Replaying the registration challenge must fail.
	if _, err := mgr.FinishRegistration(ctx, alice, PasskeyCallerAuth{}, regChallengeID, "Dup", regResp, rpID, origin); !errors.Is(err, ErrPasskeyChallengeInvalid) {
		t.Fatalf("replayed registration error = %v, want ErrPasskeyChallengeInvalid", err)
	}

	// 3. Anti-enumeration & passwordless policy:
	//    - Wrong password MUST return ErrUnauthorized (never leaking passkey enrollment).
	//    - Valid password on native protocol returns ErrPasskeyRequired.
	if _, _, err := svc.Authenticate(ctx, "alice", "wrong-password", "Web", "d2", DefaultProtocol, time.Hour); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("native Authenticate with wrong password = %v, want ErrUnauthorized", err)
	}
	if _, _, err := svc.Authenticate(ctx, "alice", "secret-password-1", "Web", "d2", DefaultProtocol, time.Hour); !errors.Is(err, ErrPasskeyRequired) {
		t.Fatalf("native Authenticate with passkey bound = %v, want ErrPasskeyRequired", err)
	}
	if _, _, err := svc.Authenticate(ctx, "alice", "secret-password-1", "Web", "d2", "", time.Hour); !errors.Is(err, ErrPasskeyRequired) {
		t.Fatalf("default-protocol Authenticate with passkey bound = %v, want ErrPasskeyRequired", err)
	}
	if _, _, err := svc.Authenticate(ctx, "alice", "secret-password-1", "Web", "d2", "Native", time.Hour); !errors.Is(err, ErrPasskeyRequired) {
		t.Fatalf("mixed-case Native Authenticate with passkey bound = %v, want ErrPasskeyRequired", err)
	}

	// 4. Emby compatibility password login MUST remain available.
	if _, p, err := svc.Authenticate(ctx, "alice", "secret-password-1", "Infuse", "apple-tv", "emby", time.Hour); err != nil || p.Protocol != "emby" {
		t.Fatalf("emby Authenticate with passkey bound = (%+v, %v), want success", p, err)
	}

	// 5. Discoverable passwordless Passkey login succeeds and updates sign_count + last_used_at.
	loginChallengeID, loginOpts, err := mgr.BeginLogin(rpID, origin, "203.0.113.10")
	if err != nil {
		t.Fatalf("BeginLogin: %v", err)
	}
	now = now.Add(10 * time.Second)
	loginResp := auth.assertLogin(t, origin, loginOpts)
	rawToken, principal, err := mgr.FinishLogin(ctx, loginChallengeID, loginResp, rpID, origin, "Goby Web", "dev-pk", time.Hour)
	if err != nil {
		t.Fatalf("FinishLogin: %v", err)
	}
	if rawToken == "" || principal.User.ID != alice.ID || principal.Protocol != DefaultProtocol {
		t.Fatalf("unexpected passkey login principal: %+v", principal)
	}
	resolved, err := svc.ResolveToken(ctx, rawToken)
	if err != nil || resolved.User.ID != alice.ID {
		t.Fatalf("ResolveToken(passkey session) = (%+v, %v), want alice", resolved, err)
	}
	listed, err := svc.ListUserPasskeys(ctx, alice.ID)
	if err != nil || len(listed) != 1 || listed[0].SignCount != 1 || listed[0].LastUsedAt == nil {
		t.Fatalf("ListUserPasskeys after login = (%+v, %v)", listed, err)
	}

	// 6. Unverified (UV=0) assertion MUST be rejected for passwordless login.
	uvCh, uvOpts, err := mgr.BeginLogin(rpID, origin, "203.0.113.10")
	if err != nil {
		t.Fatalf("BeginLogin(uv=0): %v", err)
	}
	uvZeroResp := auth.assertLoginWithOptions(t, origin, uvOpts, false, nil)
	if _, _, err := mgr.FinishLogin(ctx, uvCh, uvZeroResp, rpID, origin, "Web", "d", time.Hour); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("UV=0 assertion error = %v, want ErrUnauthorized", err)
	}

	// 7. Infrastructure lookup errors MUST propagate directly (not masked as ErrUnauthorized).
	dbCh, dbOpts, err := mgr.BeginLogin(rpID, origin, "203.0.113.10")
	if err != nil {
		t.Fatalf("BeginLogin(db err): %v", err)
	}
	dbResp := auth.assertLogin(t, origin, dbOpts)
	sentinelDBErr := errors.New("pg pool timeout")
	repo.lookupErr = sentinelDBErr
	if _, _, err := mgr.FinishLogin(ctx, dbCh, dbResp, rpID, origin, "Web", "d", time.Hour); !errors.Is(err, sentinelDBErr) {
		t.Fatalf("lookup infra error = %v, want %v", err, sentinelDBErr)
	}
	repo.lookupErr = nil

	// 8. Challenge pool isolation & DoS resistance:
	//    Filling loginChallenges across distinct IPs returns ErrRateLimited without evicting active login or register challenges.
	activeRegCh, _, err := mgr.BeginRegistration(ctx, alice, 0, rpID, origin)
	if err != nil {
		t.Fatalf("BeginRegistration(isolated): %v", err)
	}
	keepLoginCh, keepLoginOpts, err := mgr.BeginLogin(rpID, origin, "203.0.113.1")
	if err != nil {
		t.Fatalf("BeginLogin #1: %v", err)
	}
	if _, _, err := mgr.BeginLogin(rpID, origin, "203.0.113.2"); err != nil {
		t.Fatalf("BeginLogin #2: %v", err)
	}
	if _, _, err := mgr.BeginLogin(rpID, origin, "203.0.113.3"); err != nil {
		t.Fatalf("BeginLogin #3: %v", err)
	}
	if _, _, err := mgr.BeginLogin(rpID, origin, "203.0.113.4"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("overflow BeginLogin = %v, want ErrRateLimited", err)
	}
	// Existing active login challenge MUST still be valid (was not evicted).
	if _, _, err := mgr.FinishLogin(ctx, keepLoginCh, auth.assertLogin(t, origin, keepLoginOpts), rpID, origin, "Web", "d-keep", time.Hour); err != nil {
		t.Fatalf("active login challenge after pool saturation failed: %v", err)
	}
	// Existing active registration challenge MUST remain untouched.
	if _, err := mgr.takeChallenge(activeRegCh, passkeyChallengeRegister); err != nil {
		t.Fatalf("registration challenge evicted by login pool saturation: %v", err)
	}
	// Advance clock to clear the 2 remaining unused login challenges.
	now = now.Add(6 * time.Minute)

	// 9. Cloned authenticator detection:
	//    - If persisting clone_warning fails in DB, propagate the DB error instead of silently ignoring it.
	//    - When DB succeeds, reject with PasskeyClonedError (carrying user/passkey/rpID), quarantine key,
	//      and immediately revoke all active sessions for the compromised user.
	cloneErrCh, cloneErrOpts, err := mgr.BeginLogin(rpID, origin, "203.0.113.10")
	if err != nil {
		t.Fatalf("BeginLogin(clone db err): %v", err)
	}
	regressed := uint32(1)
	sentinelUpdateErr := errors.New("pg write timeout")
	repo.updateErr = sentinelUpdateErr
	if _, _, err := mgr.FinishLogin(ctx, cloneErrCh, auth.assertLoginWithOptions(t, origin, cloneErrOpts, true, &regressed), rpID, origin, "Web", "d-clone-db", time.Hour); !errors.Is(err, sentinelUpdateErr) {
		t.Fatalf("clone persistence error = %v, want %v", err, sentinelUpdateErr)
	}
	repo.updateErr = nil

	cloneCh, cloneOpts, err := mgr.BeginLogin(rpID, origin, "203.0.113.10")
	if err != nil {
		t.Fatalf("BeginLogin(clone): %v", err)
	}
	cloneResp := auth.assertLoginWithOptions(t, origin, cloneOpts, true, &regressed)
	_, _, cloneFinishErr := mgr.FinishLogin(ctx, cloneCh, cloneResp, rpID, origin, "Web", "d-clone", time.Hour)
	var clonedDetail *PasskeyClonedError
	if !errors.Is(cloneFinishErr, ErrPasskeyCloned) || !errors.As(cloneFinishErr, &clonedDetail) || clonedDetail.UserID != alice.ID || clonedDetail.Username != "alice" || clonedDetail.PasskeyID != pk.ID || clonedDetail.RPID != rpID {
		t.Fatalf("cloned sign_count login = %v (%+v), want PasskeyClonedError for alice/pk/%s", cloneFinishErr, clonedDetail, rpID)
	}
	if _, err := svc.ResolveToken(ctx, rawToken); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("ResolveToken(prior session after clone detection) = %v, want ErrUnauthorized", err)
	}
	listedCloned, err := svc.ListUserPasskeys(ctx, alice.ID)
	if err != nil || len(listedCloned) != 1 || !listedCloned[0].CloneWarning || !listedCloned[0].Summary().CloneWarning {
		t.Fatalf("expected CloneWarning=true after regression, got %+v (%v)", listedCloned, err)
	}
	// Subsequent login with the flagged key MUST stay blocked even with a higher counter,
	// and MUST NOT repeatedly revoke clean sessions minted by the user's other Passkeys.
	regBackupCh, regBackupOpts, err := mgr.BeginRegistration(ctx, alice, 0, rpID, origin)
	if err != nil {
		t.Fatalf("BeginRegistration(clean backup): %v", err)
	}
	cleanBackupAuth := newSoftWebAuthnAuthenticator(t, rpID)
	cleanBackupPK, err := mgr.FinishRegistration(ctx, alice, PasskeyCallerAuth{}, regBackupCh, "Clean Backup", cleanBackupAuth.createCredential(t, origin, regBackupOpts), rpID, origin)
	if err != nil {
		t.Fatalf("FinishRegistration(clean backup): %v", err)
	}
	cleanLoginCh, cleanLoginOpts, err := mgr.BeginLogin(rpID, origin, "203.0.113.10")
	if err != nil {
		t.Fatalf("BeginLogin(clean backup): %v", err)
	}
	cleanTok, _, err := mgr.FinishLogin(ctx, cleanLoginCh, cleanBackupAuth.assertLogin(t, origin, cleanLoginOpts), rpID, origin, "Web", "d-clean", time.Hour)
	if err != nil {
		t.Fatalf("FinishLogin(clean backup): %v", err)
	}
	cloneCh2, cloneOpts2, err := mgr.BeginLogin(rpID, origin, "203.0.113.10")
	if err != nil {
		t.Fatalf("BeginLogin(clone2): %v", err)
	}
	higher := uint32(99)
	if _, _, err := mgr.FinishLogin(ctx, cloneCh2, auth.assertLoginWithOptions(t, origin, cloneOpts2, true, &higher), rpID, origin, "Web", "d-clone2", time.Hour); !errors.Is(err, ErrPasskeyCloned) {
		t.Fatalf("flagged passkey subsequent login = %v, want ErrPasskeyCloned", err)
	}
	if _, err := svc.ResolveToken(ctx, cleanTok); err != nil {
		t.Fatalf("repeat attempt with already-quarantined key must NOT revoke clean backup session: %v", err)
	}
	if err := svc.DeleteOwnPasskey(ctx, alice.ID, cleanBackupPK.ID, PasskeyCallerAuth{}); err != nil {
		t.Fatalf("DeleteOwnPasskey(clean backup): %v", err)
	}

	// 10. Deleting the last Passkey restores native Web password login.
	if err := svc.DeleteOwnPasskey(ctx, alice.ID, pk.ID, PasskeyCallerAuth{}); err != nil {
		t.Fatalf("DeleteOwnPasskey: %v", err)
	}
	if _, _, err := svc.Authenticate(ctx, "alice", "secret-password-1", "Web", "d3", DefaultProtocol, time.Hour); err != nil {
		t.Fatalf("native Authenticate after deleting last passkey: %v", err)
	}

	// 11. Disabled user with Passkey bound returns ErrDisabled on normal assertion,
	//     and still quarantines + audits a cloned assertion so re-enabling does not leave a cloned key active.
	regCh2, regOpts2, err := mgr.BeginRegistration(ctx, alice, 0, rpID, origin)
	if err != nil {
		t.Fatalf("BeginRegistration #2: %v", err)
	}
	auth2 := newSoftWebAuthnAuthenticator(t, rpID)
	pk2, err := mgr.FinishRegistration(ctx, alice, PasskeyCallerAuth{}, regCh2, "Backup Key", auth2.createCredential(t, origin, regOpts2), rpID, origin)
	if err != nil {
		t.Fatalf("FinishRegistration #2: %v", err)
	}
	// Advance auth2 counter to 2 via a real login before disabling.
	advCh, advOpts, err := mgr.BeginLogin(rpID, origin, "203.0.113.10")
	if err != nil {
		t.Fatalf("BeginLogin(advance): %v", err)
	}
	auth2.signCount = 1
	activeTokBeforeDisable, _, err := mgr.FinishLogin(ctx, advCh, auth2.assertLogin(t, origin, advOpts), rpID, origin, "Web", "d-adv", time.Hour)
	if err != nil {
		t.Fatalf("FinishLogin(advance): %v", err)
	}
	if err := svc.DisableUser(ctx, alice.ID); err != nil {
		t.Fatalf("DisableUser: %v", err)
	}
	if _, _, err := svc.Authenticate(ctx, "alice", "secret-password-1", "Web", "d-dis", DefaultProtocol, time.Hour); !errors.Is(err, ErrDisabled) {
		t.Fatalf("disabled passkey-user password login = %v, want ErrDisabled", err)
	}
	disCh, disOpts, err := mgr.BeginLogin(rpID, origin, "203.0.113.10")
	if err != nil {
		t.Fatalf("BeginLogin(disabled): %v", err)
	}
	if _, _, err := mgr.FinishLogin(ctx, disCh, auth2.assertLogin(t, origin, disOpts), rpID, origin, "Web", "d-dis2", time.Hour); !errors.Is(err, ErrDisabled) {
		t.Fatalf("disabled user passkey login = %v, want ErrDisabled", err)
	}
	// Advance clock so disabled-clone challenge is strictly after auth2's last_used_at.
	now = now.Add(2 * time.Second)
	// Cloned assertion against a disabled user MUST still persist CloneWarning=true and return PasskeyClonedError.
	disCloneCh, disCloneOpts, err := mgr.BeginLogin(rpID, origin, "203.0.113.10")
	if err != nil {
		t.Fatalf("BeginLogin(disabled clone): %v", err)
	}
	regressedDisabled := uint32(1)
	if _, _, err := mgr.FinishLogin(ctx, disCloneCh, auth2.assertLoginWithOptions(t, origin, disCloneOpts, true, &regressedDisabled), rpID, origin, "Web", "d-dis-clone", time.Hour); !errors.Is(err, ErrPasskeyCloned) {
		t.Fatalf("disabled user cloned passkey login = %v, want ErrPasskeyCloned", err)
	}
	listedDisCloned, err := svc.ListUserPasskeys(ctx, alice.ID)
	if err != nil || len(listedDisCloned) != 1 || listedDisCloned[0].ID != pk2.ID || !listedDisCloned[0].CloneWarning {
		t.Fatalf("expected disabled user's cloned passkey quarantined, got %+v (%v)", listedDisCloned, err)
	}
	if err := svc.EnableUser(ctx, alice.ID); err != nil {
		t.Fatalf("EnableUser: %v", err)
	}

	// 12. Admin ClearUserPasskeys recovery restores native Web password login and revokes existing sessions.
	cleared, err := svc.ClearUserPasskeys(ctx, alice.ID)
	if err != nil || cleared != 1 {
		t.Fatalf("ClearUserPasskeys = (%d, %v), want (1, nil)", cleared, err)
	}
	if _, err := svc.ResolveToken(ctx, activeTokBeforeDisable); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("ResolveToken(session after ClearUserPasskeys) = %v, want ErrUnauthorized", err)
	}
	if _, _, err := svc.Authenticate(ctx, "alice", "secret-password-1", "Web", "d5", DefaultProtocol, time.Hour); err != nil {
		t.Fatalf("native Authenticate after admin clear: %v", err)
	}
}

func TestWebAuthnManagerLowercasesConfiguredRPID(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 15, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	repo := newMemPasskeyRepo()
	svc := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(clock))
	defer svc.Close()

	mgr := NewWebAuthnManager(WebAuthnConfig{
		Identity:              svc,
		RPID:                  "Emby.Example.Com",
		RPOrigins:             []string{"https://emby.example.com"},
		MaxRegisterChallenges: 4,
	})
	user, err := svc.CreateUser(ctx, CreateUserInput{
		Username: "upper-rp",
		Password: "secret-password-1",
		Role:     RoleUser,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	// Small MaxRegisterChallenges (< defaultMaxPasskeyRegPerUser) must clamp per-user
	// cap so a single user's repeated BeginRegistration self-evicts instead of 429ing.
	for i := 0; i < 6; i++ {
		if _, _, err := mgr.BeginRegistration(ctx, user, 0, "", ""); err != nil {
			t.Fatalf("self-evicting BeginRegistration #%d with MaxRegisterChallenges=4 failed: %v", i+1, err)
		}
	}
	auth := newSoftWebAuthnAuthenticator(t, "emby.example.com")
	chID, opts, err := mgr.BeginRegistration(ctx, user, 0, "", "")
	if err != nil {
		t.Fatalf("BeginRegistration: %v", err)
	}
	if _, err := mgr.FinishRegistration(ctx, user, PasskeyCallerAuth{}, chID, "Key", auth.createCredential(t, "https://emby.example.com", opts), "", ""); err != nil {
		t.Fatalf("FinishRegistration with uppercase configured RPID failed: %v", err)
	}

	// Explicit malformed RPOrigins (including blank or control-character-only entries) MUST fail closed.
	for _, badOrigins := range [][]string{
		{"emby.example.com"},
		{""},
		{"\r\n"},
		{"https://emby.example.com", "https://alt.example.com/badpath"},
	} {
		malformedMgr := NewWebAuthnManager(WebAuthnConfig{
			Identity:  svc,
			RPOrigins: badOrigins,
		})
		if _, _, err := malformedMgr.BeginLogin("emby.example.com", "https://emby.example.com", "198.51.100.1"); !errors.Is(err, ErrPasskeyOriginInvalid) {
			t.Fatalf("BeginLogin with malformed RPOrigins %v = %v, want ErrPasskeyOriginInvalid", badOrigins, err)
		}
	}

	// Explicit single-host RPOrigins with empty RPID pins rpId directly to the configured origin host
	// (preventing parent-domain widening while still working behind proxies forwarding internal Host headers).
	exactOriginMgr := NewWebAuthnManager(WebAuthnConfig{
		Identity:  svc,
		RPOrigins: []string{"https://emby.example.com"},
	})
	for _, tc := range []struct{ reqHost, reqOrigin string }{
		{"example.com", "https://example.com"},
		{"goby", "http://goby:8096"},
		{"emby.example.com", "https://emby.example.com"},
	} {
		_, optsJSON, err := exactOriginMgr.BeginLogin(tc.reqHost, tc.reqOrigin, "198.51.100.1")
		if err != nil {
			t.Fatalf("BeginLogin(%q, %q) with explicit single-host RPOrigins failed: %v", tc.reqHost, tc.reqOrigin, err)
		}
		var parsed struct {
			PublicKey struct {
				RPID string `json:"rpId"`
			} `json:"publicKey"`
		}
		if err := json.Unmarshal(optsJSON, &parsed); err != nil || parsed.PublicKey.RPID != "emby.example.com" {
			t.Fatalf("BeginLogin(%q, %q) rpId = %q (err=%v), want emby.example.com", tc.reqHost, tc.reqOrigin, parsed.PublicKey.RPID, err)
		}
	}

	// Bracketed IPv6 without port must bucket into distinct /64 prefixes (not "unknown").
	b1 := PasskeyIPBucket("[2001:db8:1::1]")
	b2 := PasskeyIPBucket("[2001:db8:2::1]")
	if b1 != "2001:db8:1::/64" || b2 != "2001:db8:2::/64" {
		t.Fatalf("PasskeyIPBucket bracketed IPv6 = (%q, %q), want distinct /64 prefixes", b1, b2)
	}

	// BeginLogin fails fast with ErrPasskeyUnsupported when Repository does not implement PasskeyRepository.
	type nonPasskeyRepo struct{ Repository }
	unsupportedSvc := NewService(nonPasskeyRepo{})
	defer unsupportedSvc.Close()
	unsupportedMgr := NewWebAuthnManager(WebAuthnConfig{Identity: unsupportedSvc})
	if _, _, err := unsupportedMgr.BeginLogin("emby.example.com", "https://emby.example.com", "198.51.100.1"); !errors.Is(err, ErrPasskeyUnsupported) {
		t.Fatalf("BeginLogin on non-PasskeyRepository = %v, want ErrPasskeyUnsupported", err)
	}

	// Hardware key registered with non-zero initial counter (last_used_at == nil) must still
	// quarantine a cloned lower-counter assertion even within the 500ms clock-skew window
	// and even when the caller cancels ctx mid-flight.
	neverUsedAuth := newSoftWebAuthnAuthenticator(t, "emby.example.com")
	neverUsedAuth.signCount = 10
	regInitCh, regInitOpts, err := mgr.BeginRegistration(ctx, user, 0, "", "")
	if err != nil {
		t.Fatalf("BeginRegistration(init counter): %v", err)
	}
	initPK, err := mgr.FinishRegistration(ctx, user, PasskeyCallerAuth{}, regInitCh, "Init Counter Key", neverUsedAuth.createCredential(t, "https://emby.example.com", regInitOpts), "", "")
	if err != nil {
		t.Fatalf("FinishRegistration(init counter): %v", err)
	}
	now = now.Add(100 * time.Millisecond)
	initLoginCh, initLoginOpts, err := mgr.BeginLogin("", "", "198.51.100.2")
	if err != nil {
		t.Fatalf("BeginLogin(init counter clone): %v", err)
	}
	lowerBeforeFirstLogin := uint32(5)
	canceledCtx, cancelReq := context.WithCancel(ctx)
	cancelReq()
	if _, _, err := mgr.FinishLogin(canceledCtx, initLoginCh, neverUsedAuth.assertLoginWithOptions(t, "https://emby.example.com", initLoginOpts, true, &lowerBeforeFirstLogin), "", "", "Web", "d-init", time.Hour); !errors.Is(err, ErrPasskeyCloned) {
		t.Fatalf("never-used key lower counter assertion under canceled ctx = %v, want ErrPasskeyCloned", err)
	}
	initList, err := svc.ListUserPasskeys(ctx, user.ID)
	if err != nil {
		t.Fatalf("ListUserPasskeys(init counter): %v", err)
	}
	var initQuarantined bool
	for _, item := range initList {
		if item.ID == initPK.ID && item.CloneWarning {
			initQuarantined = true
		}
	}
	if !initQuarantined {
		t.Fatalf("expected never-used passkey with regressed counter to be quarantined, got %+v", initList)
	}

	// Configured RPID without explicit RPOrigins must reject mismatched and plain-HTTP non-localhost origins,
	// and FinishLogin must validate origin BEFORE burning an active challenge.
	strictMgr := NewWebAuthnManager(WebAuthnConfig{
		Identity: svc,
		RPID:     "example.com",
	})
	if _, _, err := strictMgr.BeginLogin("evil.attacker.test", "https://evil.attacker.test", "198.51.100.1"); !errors.Is(err, ErrPasskeyOriginInvalid) {
		t.Fatalf("BeginLogin with mismatched origin = %v, want ErrPasskeyOriginInvalid", err)
	}
	if _, _, err := strictMgr.BeginLogin("emby.example.com", "http://emby.example.com", "198.51.100.1"); !errors.Is(err, ErrPasskeyOriginInvalid) {
		t.Fatalf("BeginLogin with plain http non-localhost origin = %v, want ErrPasskeyOriginInvalid", err)
	}
	strictCh, _, err := strictMgr.BeginLogin("emby.example.com", "https://emby.example.com:8443", "198.51.100.1")
	if err != nil {
		t.Fatalf("BeginLogin with matching subdomain origin failed: %v", err)
	}
	if _, _, err := strictMgr.FinishLogin(ctx, strictCh, json.RawMessage(`{}`), "emby.example.com", "http://emby.example.com", "Web", "d", time.Hour); !errors.Is(err, ErrPasskeyOriginInvalid) {
		t.Fatalf("FinishLogin with plain http origin = %v, want ErrPasskeyOriginInvalid", err)
	}
	// Challenge must still exist (not burned by invalid origin above), so bad JSON yields ErrUnauthorized (not ErrPasskeyChallengeInvalid).
	if _, _, err := strictMgr.FinishLogin(ctx, strictCh, json.RawMessage(`{}`), "emby.example.com", "https://emby.example.com:8443", "Web", "d", time.Hour); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("FinishLogin after invalid-origin attempt = %v, want ErrUnauthorized (challenge preserved)", err)
	}
	// Auto-derived localhost HTTP origin remains allowed for local development, while
	// IP literals and malformed WebAuthn hostnames fail closed inside effectiveRP.
	autoMgr := NewWebAuthnManager(WebAuthnConfig{Identity: svc})
	if _, _, err := autoMgr.BeginLogin("localhost", "http://localhost:5173", "127.0.0.1"); err != nil {
		t.Fatalf("BeginLogin with http://localhost:5173 failed: %v", err)
	}
	if _, _, err := autoMgr.BeginLogin("emby.example.com", "http://emby.example.com", "127.0.0.1"); !errors.Is(err, ErrPasskeyOriginInvalid) {
		t.Fatalf("auto-derived BeginLogin with plain http non-localhost = %v, want ErrPasskeyOriginInvalid", err)
	}
	if _, _, err := autoMgr.BeginLogin("127.0.0.1", "https://127.0.0.1:8443", "127.0.0.1"); !errors.Is(err, ErrPasskeyOriginInvalid) {
		t.Fatalf("auto-derived BeginLogin with IP literal = %v, want ErrPasskeyOriginInvalid", err)
	}
	if _, _, err := strictMgr.BeginLogin("bad..example.com", "https://bad..example.com", "127.0.0.1"); !errors.Is(err, ErrPasskeyOriginInvalid) {
		t.Fatalf("BeginLogin with invalid origin hostname under explicit RPID = %v, want ErrPasskeyOriginInvalid", err)
	}
	if err := ValidateWebAuthnConfig("example.test\r\n", nil); err == nil {
		t.Fatal("ValidateWebAuthnConfig accepted control characters in RPID")
	}
	if err := ValidateWebAuthnConfig("\u00a0example.test", nil); err == nil {
		t.Fatal("ValidateWebAuthnConfig accepted non-ASCII whitespace in RPID")
	}
	if err := ValidateWebAuthnConfig(" example.test ", nil); err == nil {
		t.Fatal("ValidateWebAuthnConfig accepted leading/trailing spaces in RPID")
	}
	if _, _, ok := CanonicalizeWebAuthnOrigin("\u00a0https://emby.example.com"); ok {
		t.Fatal("CanonicalizeWebAuthnOrigin accepted leading U+00A0 whitespace")
	}
	if _, _, ok := CanonicalizeWebAuthnOrigin(" https://emby.example.com "); ok {
		t.Fatal("CanonicalizeWebAuthnOrigin accepted leading/trailing ASCII spaces")
	}
	badCtrlMgr := NewWebAuthnManager(WebAuthnConfig{Identity: svc, RPID: "example.test\r\n"})
	if _, _, err := badCtrlMgr.BeginLogin("example.test", "https://example.test", "127.0.0.1"); !errors.Is(err, ErrPasskeyOriginInvalid) {
		t.Fatalf("NewWebAuthnManager with control chars in RPID = %v, want ErrPasskeyOriginInvalid", err)
	}
	if _, _, err := autoMgr.BeginLogin("example.test\r\n", "https://example.test", "127.0.0.1"); !errors.Is(err, ErrPasskeyOriginInvalid) {
		t.Fatalf("effectiveRP with control chars in reqRPID = %v, want ErrPasskeyOriginInvalid", err)
	}
	// RequireAdmin must reject non-admin users without minting a session.
	if _, _, err := svc.AuthenticateWithOptions(ctx, user.Username, "secret-password-1", "Admin", "adm-1", DefaultProtocol, time.Hour, AuthenticateOptions{RequireAdmin: true}); !errors.Is(err, ErrAdminRequired) {
		t.Fatalf("AuthenticateWithOptions(RequireAdmin=true) for non-admin = %v, want ErrAdminRequired", err)
	}
	// Exact Retry-After merge across combined failures + inFlight entries exceeding limit.
	retryNS := computeRetryAfterNS(
		[]int64{10 * int64(time.Second), 20 * int64(time.Second)},
		[]int64{25 * int64(time.Second), 28 * int64(time.Second)},
		3,
		60*int64(time.Second),
		10*int64(time.Second),
		30*int64(time.Second),
	)
	// Active total = 4, limit = 3 -> need 2 expiries: inFlight[0]+10=35s, inFlight[1]+10=38s -> 38-30=8s.
	if retryNS != 8*int64(time.Second) {
		t.Fatalf("computeRetryAfterNS combined excess = %v, want 8s", time.Duration(retryNS))
	}

	// BeginRegistration must fail fast with ErrDisabled for disabled users (both stale and fresh DB state).
	disabledUser := user
	disabledUser.Disabled = true
	if _, _, err := mgr.BeginRegistration(ctx, disabledUser, 0, "", ""); !errors.Is(err, ErrDisabled) {
		t.Fatalf("BeginRegistration(disabled user) = %v, want ErrDisabled", err)
	}
	if err := svc.DisableUser(ctx, user.ID); err != nil {
		t.Fatalf("DisableUser: %v", err)
	}
	if _, _, err := mgr.BeginRegistration(ctx, user, 0, "", ""); !errors.Is(err, ErrDisabled) {
		t.Fatalf("BeginRegistration(freshly disabled user) = %v, want ErrDisabled", err)
	}
	if err := svc.EnableUser(ctx, user.ID); err != nil {
		t.Fatalf("EnableUser: %v", err)
	}

	// Per-IP /64 cap: cycling IPv6 /128 addresses in one /64 prefix stays bounded to defaultMaxPasskeyLoginPerIP
	// without evicting existing challenges (excess returns ErrRateLimited) and never fills the global pool for other callers.
	ipv6Mgr := NewWebAuthnManager(WebAuthnConfig{
		Identity:           svc,
		MaxLoginChallenges: 64,
	})
	for i := 1; i <= defaultMaxPasskeyLoginPerIP; i++ {
		ip := fmt.Sprintf("2001:db8:abcd:1::%x", i)
		if _, optsJSON, err := ipv6Mgr.BeginLogin("example.com", "https://example.com", ip); err != nil {
			t.Fatalf("IPv6 /64 BeginLogin #%d: %v", i, err)
		} else if i == 1 {
			var parsed struct {
				PublicKey struct {
					Timeout int64 `json:"timeout"`
				} `json:"publicKey"`
			}
			if err := json.Unmarshal(optsJSON, &parsed); err != nil || parsed.PublicKey.Timeout != defaultPasskeyLoginChallengeTTL.Milliseconds() {
				t.Fatalf("login options timeout = %d (err=%v), want %d", parsed.PublicKey.Timeout, err, defaultPasskeyLoginChallengeTTL.Milliseconds())
			}
		}
	}
	if _, _, err := ipv6Mgr.BeginLogin("example.com", "https://example.com", "2001:db8:abcd:1::ff"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("IPv6 /64 excess BeginLogin = %v, want ErrRateLimited without evicting active challenges", err)
	}
	if activeCount := ipv6Mgr.loginPool.activeLen(); activeCount != defaultMaxPasskeyLoginPerIP {
		t.Fatalf("IPv6 /64 active login challenges = %d, want %d", activeCount, defaultMaxPasskeyLoginPerIP)
	}
	// Another IPv6 /64 network still succeeds unimpeded.
	if _, _, err := ipv6Mgr.BeginLogin("example.com", "https://example.com", "2001:db8:abcd:2::1"); err != nil {
		t.Fatalf("distinct IPv6 /64 BeginLogin failed: %v", err)
	}

	// Transport allowlist strips arbitrary/oversized strings and deduplicates W3C transports.
	sanitized := sanitizePasskeyTransports([]protocol.AuthenticatorTransport{
		"internal",
		"INTERNAL",
		protocol.AuthenticatorTransport(strings.Repeat("x", 1024)),
		"evil-custom",
		"hybrid",
	})
	if !slices.Equal(sanitized, []string{"internal", "hybrid"}) {
		t.Fatalf("sanitizePasskeyTransports = %v, want [internal hybrid]", sanitized)
	}
}

func TestPG17PasskeyLifecycle(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)
	repo := NewPGRepository(pool)
	now := time.Date(2026, 12, 30, 12, 30, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	svc := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(clock))
	defer svc.Close()

	mgr := NewWebAuthnManager(WebAuthnConfig{
		Identity: svc,
		Now:      clock,
	})

	user, err := svc.CreateUser(ctx, CreateUserInput{
		Username: "pg-passkey-user",
		Password: "pg-secret-password",
		Role:     RoleAdmin,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	const rpID = "goby.test"
	const origin = "https://goby.test"
	auth := newSoftWebAuthnAuthenticator(t, rpID)

	chID, opts, err := mgr.BeginRegistration(ctx, user, 0, rpID, origin)
	if err != nil {
		t.Fatalf("BeginRegistration: %v", err)
	}
	pk, err := mgr.FinishRegistration(ctx, user, PasskeyCallerAuth{}, chID, "iCloud Keychain", auth.createCredential(t, origin, opts), rpID, origin)
	if err != nil {
		t.Fatalf("FinishRegistration: %v", err)
	}

	// Native password CreateSession with RequireNoPasskeys MUST fail atomically with ErrPasskeyRequired.
	if _, err := repo.CreateSession(ctx, Session{
		UserID:            user.ID,
		ExpectedAuthGen:   user.AuthGen,
		RequireNoPasskeys: true,
		ClientName:        "Web",
		DeviceID:          "d-race",
		Protocol:          DefaultProtocol,
		ExpiresAt:         now.Add(time.Hour),
		LastSeenAt:        now,
		CreatedAt:         now,
	}, []byte("race-token-hash-0123456789abcdef")); !errors.Is(err, ErrPasskeyRequired) {
		t.Fatalf("CreateSession(RequireNoPasskeys=true) = %v, want ErrPasskeyRequired", err)
	}

	// Stale caller auth_gen MUST be rejected by CreatePasskey and DeleteUserPasskey with ErrSessionRevoked.
	if _, err := svc.CreateUserPasskey(ctx, Passkey{
		UserID:       user.ID,
		Name:         "Stale",
		CredentialID: []byte("stale-cred-id"),
		PublicKey:    []byte("stale-pub-key"),
	}, PasskeyCallerAuth{ExpectedAuthGen: user.AuthGen + 99}); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("CreateUserPasskey with stale auth_gen = %v, want ErrSessionRevoked", err)
	}
	if err := svc.DeleteOwnPasskey(ctx, user.ID, pk.ID, PasskeyCallerAuth{ExpectedAuthGen: user.AuthGen + 99}); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("DeleteOwnPasskey with stale auth_gen = %v, want ErrSessionRevoked", err)
	}

	// Native password login blocked; Emby password login still works.
	if _, _, err := svc.Authenticate(ctx, user.Username, "pg-secret-password", "Web", "d1", DefaultProtocol, time.Hour); !errors.Is(err, ErrPasskeyRequired) {
		t.Fatalf("native Authenticate = %v, want ErrPasskeyRequired", err)
	}
	if _, _, err := svc.Authenticate(ctx, user.Username, "pg-secret-password", "Infuse", "d2", "emby", time.Hour); err != nil {
		t.Fatalf("emby Authenticate: %v", err)
	}

	// Discoverable login persists updated sign_count and last_used_at in PostgreSQL.
	loginCh, loginOpts, err := mgr.BeginLogin(rpID, origin, "203.0.113.55")
	if err != nil {
		t.Fatalf("BeginLogin: %v", err)
	}
	now = now.Add(time.Minute)
	tok, principal, err := mgr.FinishLogin(ctx, loginCh, auth.assertLogin(t, origin, loginOpts), rpID, origin, "Web", "d3", time.Hour)
	if err != nil {
		t.Fatalf("FinishLogin: %v", err)
	}
	if tok == "" || principal.User.ID != user.ID {
		t.Fatalf("unexpected principal: %+v", principal)
	}

	listed, err := svc.ListUserPasskeys(ctx, user.ID)
	if err != nil || len(listed) != 1 || listed[0].ID != pk.ID || listed[0].SignCount != 1 || listed[0].LastUsedAt == nil {
		t.Fatalf("ListUserPasskeys = (%+v, %v)", listed, err)
	}

	// Concurrent strictly-monotonic advances (1 -> 2, then 3) both succeed atomically with session issuance;
	// real-time monotonic concurrent out-of-order stale counter (2 < 3) is rejected cleanly without flipping clone_warning,
	// while a genuinely non-concurrent strictly-lower non-zero counter (2 < 3 issued after last_used_at) DOES quarantine.
	mkSess := func(ts time.Time, tag string) (Session, []byte) {
		h := sha256.Sum256([]byte(tag))
		return Session{
			UserID:     user.ID,
			ClientName: "Web",
			DeviceID:   tag,
			Protocol:   DefaultProtocol,
			ExpiresAt:  ts.Add(time.Hour),
			LastSeenAt: ts,
			CreatedAt:  ts,
		}, h[:]
	}
	s2, h2 := mkSess(now.Add(time.Second), "pg-login-2")
	if _, err := repo.CompletePasskeyLogin(ctx, user.ID, pk.ID, 2, true, true, true, true, s2, h2); err != nil {
		t.Fatalf("monotonic CompletePasskeyLogin(1->2): %v", err)
	}
	s3, h3 := mkSess(now.Add(2*time.Second), "pg-login-3")
	if _, err := repo.CompletePasskeyLogin(ctx, user.ID, pk.ID, 3, true, true, true, true, s3, h3); err != nil {
		t.Fatalf("monotonic CompletePasskeyLogin(2->3): %v", err)
	}
	// Regressed counter (2 < 3) quarantines the credential and revokes active sessions atomically.
	auth2 := newSoftWebAuthnAuthenticator(t, rpID)
	chID2, opts2, err := mgr.BeginRegistration(ctx, user, 0, rpID, origin)
	if err != nil {
		t.Fatalf("BeginRegistration(pk2): %v", err)
	}
	pk2, err := mgr.FinishRegistration(ctx, user, PasskeyCallerAuth{}, chID2, "YubiKey Backup", auth2.createCredential(t, origin, opts2), rpID, origin)
	if err != nil {
		t.Fatalf("FinishRegistration(pk2): %v", err)
	}
	sPK2Win, hPK2Win := mkSess(now.Add(3*time.Second), "pg-pk2-win")
	if _, err := repo.CompletePasskeyLogin(ctx, user.ID, pk2.ID, 3, true, true, true, true, sPK2Win, hPK2Win); err != nil {
		t.Fatalf("CompletePasskeyLogin(pk2 0->3): %v", err)
	}
	sPK2Clone, hPK2Clone := mkSess(now.Add(4*time.Second), "pg-pk2-clone")
	regressedRes, err := repo.CompletePasskeyLogin(ctx, user.ID, pk2.ID, 2, true, true, true, true, sPK2Clone, hPK2Clone)
	if !errors.Is(err, ErrPasskeyCloned) || !regressedRes.NewlyQuarantined || len(regressedRes.RevokedSessionIDs) == 0 {
		t.Fatalf("regressed counter CompletePasskeyLogin(2 < 3) = (%+v, %v), want NewlyQuarantined + ErrPasskeyCloned + revoked sessions", regressedRes, err)
	}
	// Re-mint a clean session so the subsequent zero-counter clone test on pk also verifies session revocation.
	sKeep, hKeep := mkSess(now.Add(5*time.Second), "pg-keep-sess")
	if _, err := repo.CreateSession(ctx, sKeep, hKeep); err != nil {
		t.Fatalf("CreateSession(pg-keep-sess): %v", err)
	}
	// Zero-counter assertion against a non-zero stored counter (0 vs 3) quarantines and revokes sessions atomically.
	sClone, hClone := mkSess(now.Add(6*time.Second), "pg-login-clone")
	cloneRes, err := repo.CompletePasskeyLogin(ctx, user.ID, pk.ID, 0, true, true, true, true, sClone, hClone)
	if !errors.Is(err, ErrPasskeyCloned) || !cloneRes.NewlyQuarantined || len(cloneRes.RevokedSessionIDs) == 0 {
		t.Fatalf("zero-counter vs non-zero stored CompletePasskeyLogin(0 vs 3) = (%+v, %v), want NewlyQuarantined + ErrPasskeyCloned + revoked sessions", cloneRes, err)
	}
	// Repeat attempt against already-quarantined credential MUST NOT report NewlyQuarantined.
	sRep, hRep := mkSess(now.Add(7*time.Second), "pg-login-repeat")
	repeatRes, err := repo.CompletePasskeyLogin(ctx, user.ID, pk.ID, 99, true, true, true, true, sRep, hRep)
	if !errors.Is(err, ErrPasskeyCloned) || repeatRes.NewlyQuarantined {
		t.Fatalf("repeat attempt on quarantined passkey = (%+v, %v), want NewlyQuarantined=false + ErrPasskeyCloned", repeatRes, err)
	}
	listedAfterClone, err := svc.ListUserPasskeys(ctx, user.ID)
	if err != nil || len(listedAfterClone) != 2 || !listedAfterClone[0].CloneWarning || !listedAfterClone[1].CloneWarning {
		t.Fatalf("expected both passkeys CloneWarning=true in PG after clone races, got %+v (%v)", listedAfterClone, err)
	}

	// Admin ClearUserPasskeys atomically removes passkeys and revokes existing sessions in PG.
	cleared, err := svc.ClearUserPasskeys(ctx, user.ID)
	if err != nil || cleared != 2 {
		t.Fatalf("ClearUserPasskeys = (%d, %v), want (2, nil)", cleared, err)
	}
	if _, err := svc.ResolveToken(ctx, tok); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("ResolveToken after PG ClearUserPasskeys = %v, want ErrUnauthorized", err)
	}

	// Deleting user cascades user_passkeys cleanly.
	if err := svc.DeleteUser(ctx, user.ID); err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}
	if _, _, err := svc.GetPasskeyByCredentialID(ctx, pk.CredentialID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetPasskeyByCredentialID after user delete = %v, want ErrNotFound", err)
	}
}
