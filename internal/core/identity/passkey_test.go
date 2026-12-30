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
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"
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
		1:  2,       // kty: EC2
		3:  -7,      // alg: ES256
		-1: 1,       // crv: P-256
		-2: xBytes,  // x
		-3: yBytes,  // y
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
	authData.Write(make([]byte, 16)) // zero AAGUID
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

func (a *softWebAuthnAuthenticator) assertLogin(t *testing.T, origin string, assertionOptions json.RawMessage) json.RawMessage {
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
	a.signCount++

	var authData bytes.Buffer
	authData.Write(rpHash[:])
	authData.WriteByte(0x01 | 0x04 | 0x08 | 0x10) // UP | UV | BE | BS
	_ = binary.Write(&authData, binary.BigEndian, a.signCount)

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

type memPasskeyRepo struct {
	Repository
	mu           sync.Mutex
	nextUserID   int64
	nextSessID   int64
	nextPKID     int64
	users        map[int64]User
	sessions     map[string]Session
	passkeys     map[int64]Passkey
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

func (r *memPasskeyRepo) CreatePasskey(_ context.Context, pk Passkey) (Passkey, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, existing := range r.passkeys {
		if bytes.Equal(existing.CredentialID, pk.CredentialID) {
			return Passkey{}, ErrConflict
		}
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

func (r *memPasskeyRepo) UpdatePasskeyAfterLogin(_ context.Context, passkeyID int64, signCount uint32, cloneWarning, userPresent, userVerified, backupEligible, backupState bool, usedAt time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	pk, ok := r.passkeys[passkeyID]
	if !ok {
		return ErrNotFound
	}
	pk.SignCount = signCount
	pk.CloneWarning = pk.CloneWarning || cloneWarning
	pk.UserPresent = userPresent
	pk.UserVerified = pk.UserVerified || userVerified
	pk.BackupEligible = backupEligible
	pk.BackupState = backupState
	t := usedAt.UTC()
	pk.LastUsedAt = &t
	r.passkeys[passkeyID] = pk
	return nil
}

func (r *memPasskeyRepo) DeleteUserPasskey(_ context.Context, userID, passkeyID int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	pk, ok := r.passkeys[passkeyID]
	if !ok || pk.UserID != userID {
		return ErrNotFound
	}
	delete(r.passkeys, passkeyID)
	return nil
}

func (r *memPasskeyRepo) DeleteAllUserPasskeys(_ context.Context, userID int64) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var n int64
	for id, pk := range r.passkeys {
		if pk.UserID == userID {
			delete(r.passkeys, id)
			n++
		}
	}
	return n, nil
}

func TestWebAuthnPasskeyLifecycleAndPasswordlessPolicy(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	repo := newMemPasskeyRepo()
	svc := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(clock))
	defer svc.Close()

	mgr := NewWebAuthnManager(WebAuthnConfig{
		Identity:      svc,
		RPDisplayName: "Goby",
		Now:           clock,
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

	// 2. Register a Passkey via real P-256 WebAuthn ceremony.
	const rpID = "emby.example.com"
	const origin = "https://emby.example.com"
	auth := newSoftWebAuthnAuthenticator(t, rpID)

	regChallengeID, regOpts, err := mgr.BeginRegistration(ctx, alice, rpID, origin)
	if err != nil {
		t.Fatalf("BeginRegistration: %v", err)
	}
	regResp := auth.createCredential(t, origin, regOpts)
	pk, err := mgr.FinishRegistration(ctx, alice, regChallengeID, "  MacBook Touch ID  ", regResp, rpID, origin)
	if err != nil {
		t.Fatalf("FinishRegistration: %v", err)
	}
	if pk.Name != "MacBook Touch ID" || !pk.BackupEligible || !pk.BackupState {
		t.Fatalf("unexpected persisted passkey: %+v", pk)
	}

	// Replaying the registration challenge must fail.
	if _, err := mgr.FinishRegistration(ctx, alice, regChallengeID, "Dup", regResp, rpID, origin); !errors.Is(err, ErrPasskeyChallengeInvalid) {
		t.Fatalf("replayed registration error = %v, want ErrPasskeyChallengeInvalid", err)
	}

	// 3. Passwordless policy: native Web password login MUST be rejected even with the valid password.
	if _, _, err := svc.Authenticate(ctx, "alice", "secret-password-1", "Web", "d2", DefaultProtocol, time.Hour); !errors.Is(err, ErrPasskeyRequired) {
		t.Fatalf("native Authenticate with passkey bound = %v, want ErrPasskeyRequired", err)
	}
	if _, _, err := svc.Authenticate(ctx, "alice", "secret-password-1", "Web", "d2", "", time.Hour); !errors.Is(err, ErrPasskeyRequired) {
		t.Fatalf("default-protocol Authenticate with passkey bound = %v, want ErrPasskeyRequired", err)
	}

	// 4. Emby compatibility password login MUST remain available.
	if _, p, err := svc.Authenticate(ctx, "alice", "secret-password-1", "Infuse", "apple-tv", "emby", time.Hour); err != nil || p.Protocol != "emby" {
		t.Fatalf("emby Authenticate with passkey bound = (%+v, %v), want success", p, err)
	}

	// 5. Discoverable passwordless Passkey login succeeds and updates sign_count + last_used_at.
	loginChallengeID, loginOpts, err := mgr.BeginLogin(rpID, origin)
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

	// 6. Wrong origin fails; expired challenge fails.
	badOriginCh, badOriginOpts, err := mgr.BeginLogin(rpID, origin)
	if err != nil {
		t.Fatalf("BeginLogin(bad origin): %v", err)
	}
	badOriginResp := auth.assertLogin(t, "https://evil.example.com", badOriginOpts)
	if _, _, err := mgr.FinishLogin(ctx, badOriginCh, badOriginResp, rpID, origin, "Web", "d", time.Hour); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("wrong origin error = %v, want ErrUnauthorized", err)
	}

	expCh, expOpts, err := mgr.BeginLogin(rpID, origin)
	if err != nil {
		t.Fatalf("BeginLogin(expired): %v", err)
	}
	expResp := auth.assertLogin(t, origin, expOpts)
	now = now.Add(6 * time.Minute)
	if _, _, err := mgr.FinishLogin(ctx, expCh, expResp, rpID, origin, "Web", "d", time.Hour); !errors.Is(err, ErrPasskeyChallengeInvalid) {
		t.Fatalf("expired challenge error = %v, want ErrPasskeyChallengeInvalid", err)
	}

	// 7. Disabled user is rejected on Passkey login.
	if err := svc.DisableUser(ctx, alice.ID); err != nil {
		t.Fatalf("DisableUser: %v", err)
	}
	disCh, disOpts, err := mgr.BeginLogin(rpID, origin)
	if err != nil {
		t.Fatalf("BeginLogin(disabled): %v", err)
	}
	disResp := auth.assertLogin(t, origin, disOpts)
	if _, _, err := mgr.FinishLogin(ctx, disCh, disResp, rpID, origin, "Web", "d", time.Hour); !errors.Is(err, ErrDisabled) {
		t.Fatalf("disabled user passkey login = %v, want ErrDisabled", err)
	}
	if err := svc.EnableUser(ctx, alice.ID); err != nil {
		t.Fatalf("EnableUser: %v", err)
	}

	// 8. Deleting the last Passkey restores native Web password login.
	if err := svc.DeleteOwnPasskey(ctx, alice.ID, pk.ID); err != nil {
		t.Fatalf("DeleteOwnPasskey: %v", err)
	}
	if _, _, err := svc.Authenticate(ctx, "alice", "secret-password-1", "Web", "d3", DefaultProtocol, time.Hour); err != nil {
		t.Fatalf("native Authenticate after deleting last passkey: %v", err)
	}

	// 9. Admin ClearUserPasskeys recovery restores native Web password login.
	regCh2, regOpts2, err := mgr.BeginRegistration(ctx, alice, rpID, origin)
	if err != nil {
		t.Fatalf("BeginRegistration #2: %v", err)
	}
	auth2 := newSoftWebAuthnAuthenticator(t, rpID)
	if _, err := mgr.FinishRegistration(ctx, alice, regCh2, "Backup Key", auth2.createCredential(t, origin, regOpts2), rpID, origin); err != nil {
		t.Fatalf("FinishRegistration #2: %v", err)
	}
	if _, _, err := svc.Authenticate(ctx, "alice", "secret-password-1", "Web", "d4", DefaultProtocol, time.Hour); !errors.Is(err, ErrPasskeyRequired) {
		t.Fatalf("native Authenticate after re-binding = %v, want ErrPasskeyRequired", err)
	}
	cleared, err := svc.ClearUserPasskeys(ctx, alice.ID)
	if err != nil || cleared != 1 {
		t.Fatalf("ClearUserPasskeys = (%d, %v), want (1, nil)", cleared, err)
	}
	if _, _, err := svc.Authenticate(ctx, "alice", "secret-password-1", "Web", "d5", DefaultProtocol, time.Hour); err != nil {
		t.Fatalf("native Authenticate after admin clear: %v", err)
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

	chID, opts, err := mgr.BeginRegistration(ctx, user, rpID, origin)
	if err != nil {
		t.Fatalf("BeginRegistration: %v", err)
	}
	pk, err := mgr.FinishRegistration(ctx, user, chID, "iCloud Keychain", auth.createCredential(t, origin, opts), rpID, origin)
	if err != nil {
		t.Fatalf("FinishRegistration: %v", err)
	}

	// Native password login blocked; Emby password login still works.
	if _, _, err := svc.Authenticate(ctx, user.Username, "pg-secret-password", "Web", "d1", DefaultProtocol, time.Hour); !errors.Is(err, ErrPasskeyRequired) {
		t.Fatalf("native Authenticate = %v, want ErrPasskeyRequired", err)
	}
	if _, _, err := svc.Authenticate(ctx, user.Username, "pg-secret-password", "Infuse", "d2", "emby", time.Hour); err != nil {
		t.Fatalf("emby Authenticate: %v", err)
	}

	// Discoverable login persists updated sign_count and last_used_at in PostgreSQL.
	loginCh, loginOpts, err := mgr.BeginLogin(rpID, origin)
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

	// Deleting user cascades user_passkeys cleanly.
	if err := svc.DeleteUser(ctx, user.ID); err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}
	if _, _, err := svc.GetPasskeyByCredentialID(ctx, pk.CredentialID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetPasskeyByCredentialID after user delete = %v, want ErrNotFound", err)
	}
}
