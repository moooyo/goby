package apiv1_test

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
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"
	"golang.org/x/crypto/bcrypt"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	"github.com/moooyo/goby/internal/api/httpedge"
	apiv1 "github.com/moooyo/goby/internal/api/v1"
	"github.com/moooyo/goby/internal/core/identity"
)

type passkeyMemRepo struct {
	*memAuthRepo
	pkMu     sync.Mutex
	nextPKID int64
	passkeys map[int64]identity.Passkey
}

func newPasskeyMemRepo() *passkeyMemRepo {
	return &passkeyMemRepo{
		memAuthRepo: newMemAuthRepo(),
		passkeys:    make(map[int64]identity.Passkey),
	}
}

func (r *passkeyMemRepo) checkCallerLocked(userID int64, caller identity.PasskeyCallerAuth, now time.Time) error {
	u, ok := r.users[userID]
	if !ok {
		if caller.ExpectedAuthGen > 0 || caller.SessionID > 0 {
			return identity.ErrSessionRevoked
		}
		return identity.ErrNotFound
	}
	if u.Disabled {
		return identity.ErrDisabled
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
			return identity.ErrSessionRevoked
		}
		return nil
	}
	if caller.ExpectedAuthGen > 0 && u.AuthGen != caller.ExpectedAuthGen {
		return identity.ErrSessionRevoked
	}
	return nil
}

func (r *passkeyMemRepo) CreateSession(ctx context.Context, s identity.Session, tokenHash []byte) (identity.Session, error) {
	if s.RequireNoPasskeys {
		has, err := r.HasUserPasskeys(ctx, s.UserID)
		if err != nil {
			return identity.Session{}, err
		}
		if has {
			return identity.Session{}, identity.ErrPasskeyRequired
		}
	}
	return r.memAuthRepo.CreateSession(ctx, s, tokenHash)
}

func (r *passkeyMemRepo) CreatePasskey(_ context.Context, pk identity.Passkey, caller identity.PasskeyCallerAuth, now time.Time) (identity.Passkey, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if pk.CreatedAt.IsZero() {
		pk.CreatedAt = now.UTC()
	}
	if err := r.checkCallerLocked(pk.UserID, caller, now.UTC()); err != nil {
		return identity.Passkey{}, err
	}
	r.pkMu.Lock()
	defer r.pkMu.Unlock()
	count := 0
	for _, existing := range r.passkeys {
		if bytes.Equal(existing.CredentialID, pk.CredentialID) {
			return identity.Passkey{}, identity.ErrConflict
		}
		if existing.UserID == pk.UserID {
			count++
		}
	}
	if count >= identity.MaxPasskeysPerUser {
		return identity.Passkey{}, identity.ErrPasskeyLimitReached
	}
	r.nextPKID++
	pk.ID = r.nextPKID
	r.passkeys[pk.ID] = pk.Clone()
	return pk.Clone(), nil
}

func (r *passkeyMemRepo) ListUserPasskeys(_ context.Context, userID int64) ([]identity.Passkey, error) {
	r.pkMu.Lock()
	defer r.pkMu.Unlock()
	out := make([]identity.Passkey, 0)
	for _, pk := range r.passkeys {
		if pk.UserID == userID {
			out = append(out, pk.Clone())
		}
	}
	return out, nil
}

func (r *passkeyMemRepo) GetPasskeyByCredentialID(_ context.Context, credentialID []byte) (identity.Passkey, identity.User, error) {
	r.pkMu.Lock()
	var matched identity.Passkey
	var found bool
	for _, pk := range r.passkeys {
		if bytes.Equal(pk.CredentialID, credentialID) {
			matched = pk.Clone()
			found = true
			break
		}
	}
	r.pkMu.Unlock()
	if !found {
		return identity.Passkey{}, identity.User{}, identity.ErrNotFound
	}
	u, err := r.GetUser(context.Background(), matched.UserID)
	if err != nil {
		return identity.Passkey{}, identity.User{}, err
	}
	return matched, u, nil
}

func (r *passkeyMemRepo) HasUserPasskeys(_ context.Context, userID int64) (bool, error) {
	r.pkMu.Lock()
	defer r.pkMu.Unlock()
	for _, pk := range r.passkeys {
		if pk.UserID == userID {
			return true, nil
		}
	}
	return false, nil
}

func (r *passkeyMemRepo) revokeUserSessionsLocked(userID int64, now time.Time) (identity.UserAuthState, []int64, error) {
	u, ok := r.users[userID]
	if !ok {
		return identity.UserAuthState{}, nil, identity.ErrNotFound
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

func (r *passkeyMemRepo) CompletePasskeyLogin(
	_ context.Context,
	userID, passkeyID int64,
	nextSignCount uint32,
	userPresent, userVerified, backupEligible, backupState bool,
	session identity.Session,
	tokenHash []byte,
) (identity.PasskeyLoginResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pkMu.Lock()
	defer r.pkMu.Unlock()
	u, ok := r.users[userID]
	if !ok {
		return identity.PasskeyLoginResult{}, identity.ErrNotFound
	}
	pk, ok := r.passkeys[passkeyID]
	if !ok || pk.UserID != userID {
		return identity.PasskeyLoginResult{}, identity.ErrNotFound
	}
	if pk.CloneWarning {
		return identity.PasskeyLoginResult{User: u.Clone()}, identity.ErrPasskeyCloned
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
			return identity.PasskeyLoginResult{}, err
		}
		return identity.PasskeyLoginResult{
			User:              u.Clone(),
			NewlyQuarantined:  true,
			AuthState:         st,
			RevokedSessionIDs: revokedIDs,
		}, identity.ErrPasskeyCloned
	}
	if u.Disabled {
		return identity.PasskeyLoginResult{}, identity.ErrDisabled
	}
	if session.RequireAdmin && !u.IsAdmin() {
		return identity.PasskeyLoginResult{}, identity.ErrAdminRequired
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
	r.sessions[string(tokenHash)] = outSess
	return identity.PasskeyLoginResult{
		User:    u.Clone(),
		Session: outSess,
	}, nil
}

func (r *passkeyMemRepo) DeleteUserPasskey(_ context.Context, userID, passkeyID int64, caller identity.PasskeyCallerAuth, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.checkCallerLocked(userID, caller, now.UTC()); err != nil {
		return err
	}
	r.pkMu.Lock()
	defer r.pkMu.Unlock()
	pk, ok := r.passkeys[passkeyID]
	if !ok || pk.UserID != userID {
		return identity.ErrNotFound
	}
	delete(r.passkeys, passkeyID)
	return nil
}

func (r *passkeyMemRepo) ClearUserPasskeysAtomic(_ context.Context, userID int64, now time.Time) (int64, identity.UserAuthState, []int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pkMu.Lock()
	defer r.pkMu.Unlock()
	st, revokedIDs, err := r.revokeUserSessionsLocked(userID, now)
	if err != nil {
		return 0, identity.UserAuthState{}, nil, err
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

type apiSoftAuthenticator struct {
	key        *ecdsa.PrivateKey
	credID     []byte
	userHandle []byte
	signCount  uint32
}

func newAPISoftAuthenticator(t *testing.T) *apiSoftAuthenticator {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	credID := make([]byte, 32)
	if _, err := rand.Read(credID); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	return &apiSoftAuthenticator{key: key, credID: credID}
}

func (a *apiSoftAuthenticator) create(t *testing.T, origin string, opts json.RawMessage) json.RawMessage {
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
	if err := json.Unmarshal(opts, &parsed); err != nil {
		t.Fatalf("unmarshal creation options: %v", err)
	}
	uh, err := base64.RawURLEncoding.DecodeString(parsed.PublicKey.User.ID)
	if err != nil {
		t.Fatalf("decode user handle: %v", err)
	}
	a.userHandle = uh

	rpHash := sha256.Sum256([]byte(parsed.PublicKey.RP.ID))
	xBytes := make([]byte, 32)
	yBytes := make([]byte, 32)
	a.key.X.FillBytes(xBytes)
	a.key.Y.FillBytes(yBytes)
	coseKey, err := cbor.Marshal(map[int]any{1: 2, 3: -7, -1: 1, -2: xBytes, -3: yBytes})
	if err != nil {
		t.Fatalf("marshal cose key: %v", err)
	}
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
		t.Fatalf("marshal attObj: %v", err)
	}
	clientData, err := json.Marshal(map[string]any{
		"type":      "webauthn.create",
		"challenge": parsed.PublicKey.Challenge,
		"origin":    origin,
	})
	if err != nil {
		t.Fatalf("marshal clientData: %v", err)
	}
	idB64 := base64.RawURLEncoding.EncodeToString(a.credID)
	raw, err := json.Marshal(map[string]any{
		"id":    idB64,
		"rawId": idB64,
		"type":  "public-key",
		"response": map[string]any{
			"clientDataJSON":    base64.RawURLEncoding.EncodeToString(clientData),
			"attestationObject": base64.RawURLEncoding.EncodeToString(attObj),
			"transports":        []string{"internal"},
		},
	})
	if err != nil {
		t.Fatalf("marshal creation resp: %v", err)
	}
	return raw
}

func (a *apiSoftAuthenticator) assert(t *testing.T, origin string, opts json.RawMessage) json.RawMessage {
	t.Helper()
	var parsed struct {
		PublicKey struct {
			Challenge string `json:"challenge"`
			RPID      string `json:"rpId"`
		} `json:"publicKey"`
	}
	if err := json.Unmarshal(opts, &parsed); err != nil {
		t.Fatalf("unmarshal assertion options: %v", err)
	}
	rpHash := sha256.Sum256([]byte(parsed.PublicKey.RPID))
	a.signCount++
	var authData bytes.Buffer
	authData.Write(rpHash[:])
	authData.WriteByte(0x01 | 0x04 | 0x08 | 0x10)
	_ = binary.Write(&authData, binary.BigEndian, a.signCount)

	clientData, err := json.Marshal(map[string]any{
		"type":      "webauthn.get",
		"challenge": parsed.PublicKey.Challenge,
		"origin":    origin,
	})
	if err != nil {
		t.Fatalf("marshal clientData: %v", err)
	}
	cdHash := sha256.Sum256(clientData)
	payload := append(slices.Clone(authData.Bytes()), cdHash[:]...)
	digest := sha256.Sum256(payload)
	sig, err := ecdsa.SignASN1(rand.Reader, a.key, digest[:])
	if err != nil {
		t.Fatalf("SignASN1: %v", err)
	}
	idB64 := base64.RawURLEncoding.EncodeToString(a.credID)
	raw, err := json.Marshal(map[string]any{
		"id":    idB64,
		"rawId": idB64,
		"type":  "public-key",
		"response": map[string]any{
			"clientDataJSON":    base64.RawURLEncoding.EncodeToString(clientData),
			"authenticatorData": base64.RawURLEncoding.EncodeToString(authData.Bytes()),
			"signature":         base64.RawURLEncoding.EncodeToString(sig),
			"userHandle":        base64.RawURLEncoding.EncodeToString(a.userHandle),
		},
	})
	if err != nil {
		t.Fatalf("marshal assertion resp: %v", err)
	}
	return raw
}

func TestPasskeyHTTPFlowAndAdminRecovery(t *testing.T) {
	now := time.Date(2026, 12, 30, 14, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	repo := newPasskeyMemRepo()
	idSvc := identity.NewService(repo, identity.WithBcryptCost(bcrypt.MinCost), identity.WithClock(clock))
	defer idSvc.Close()

	adminUser, err := idSvc.CreateUser(context.Background(), identity.CreateUserInput{
		Username: "admin",
		Password: "admin-password-1",
		Role:     identity.RoleAdmin,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	rl := identity.NewLoginRateLimiter(identity.LoginRateLimiterConfig{
		MaxFailuresPerPair: 3,
		FailureWindow:      5 * time.Minute,
		MaxFailuresPerIP:   10,
		IPFailureWindow:    5 * time.Minute,
		TrustedProxies:     []string{"10.0.1.2/32"},
		Now:                clock,
	})
	v1Routes := apiv1.NewHandler(apiv1.Config{
		Identity:         idSvc,
		LoginRateLimiter: rl,
		TrustedProxies:   []string{"10.0.1.2/32"},
		Now:              clock,
	}).Routes()
	adminRoutes := adminapi.NewHandler(adminapi.Config{
		Identity:       idSvc,
		TrustedProxies: []string{"10.0.1.2/32"},
		Now:            clock,
	}).Routes()

	doReq := func(handler http.Handler, method, path, token string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatalf("encode body: %v", err)
			}
		}
		req := httptest.NewRequest(method, path, &buf)
		req.RemoteAddr = "10.0.1.2:44321"
		req.Host = "emby.zshrc.dev"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-Proto", "https")
		// Client-injected X-Forwarded-Host MUST be ignored behind proxies that don't strip it.
		req.Header.Set("X-Forwarded-Host", "spoofed.attacker.example")
		req.Header.Set("X-Forwarded-For", "198.51.100.77")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. Initial password login succeeds before binding a Passkey.
	recLogin := doReq(v1Routes, http.MethodPost, "/api/v1/auth/login", "", map[string]string{
		"username": "admin",
		"password": "admin-password-1",
	})
	if recLogin.Code != http.StatusOK {
		t.Fatalf("initial password login = %d (%s), want 200", recLogin.Code, recLogin.Body.String())
	}
	var initialSession apiv1.LoginResponse
	if err := json.Unmarshal(recLogin.Body.Bytes(), &initialSession); err != nil {
		t.Fatalf("decode login response: %v", err)
	}

	// 2. Cookie-authenticated Passkey registration behind reverse proxy:
	//    verifies same-origin allowed, cross-origin rejected, and spoofed X-Forwarded-Host ignored.
	var sessionCookie *http.Cookie
	for _, c := range recLogin.Result().Cookies() {
		if c.Name == httpedge.SessionCookieName {
			sessionCookie = c
		}
	}
	if sessionCookie == nil {
		t.Fatalf("missing %s cookie on initial login", httpedge.SessionCookieName)
	}

	doCookieReq := func(handler http.Handler, method, path, originHdr string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		req.RemoteAddr = "10.0.1.2:44321"
		req.Host = "emby.zshrc.dev"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("X-Forwarded-Host", "spoofed.attacker.example")
		req.Header.Set("X-Forwarded-For", "198.51.100.77")
		if originHdr != "" {
			req.Header.Set("Origin", originHdr)
		}
		req.AddCookie(sessionCookie)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	recEvilCSRF := doCookieReq(v1Routes, http.MethodPost, "/api/v1/auth/me/passkeys/register/begin", "https://spoofed.attacker.example", map[string]any{})
	if recEvilCSRF.Code != http.StatusForbidden {
		t.Fatalf("cross-origin cookie register/begin = %d, want 403", recEvilCSRF.Code)
	}

	recRegBegin := doCookieReq(v1Routes, http.MethodPost, "/api/v1/auth/me/passkeys/register/begin", "https://emby.zshrc.dev", map[string]any{})
	if recRegBegin.Code != http.StatusOK {
		t.Fatalf("cookie register/begin = %d (%s), want 200", recRegBegin.Code, recRegBegin.Body.String())
	}
	var regChallenge apiv1.PasskeyChallengeResponse
	if err := json.Unmarshal(recRegBegin.Body.Bytes(), &regChallenge); err != nil {
		t.Fatalf("decode regChallenge: %v", err)
	}
	if !strings.Contains(string(regChallenge.Options), `"emby.zshrc.dev"`) {
		t.Fatalf("expected derived rpId emby.zshrc.dev in options, got %s", string(regChallenge.Options))
	}

	// 2b. Invalid registration challenge on authenticated endpoint MUST return 400 (NOT 401)
	//     so the browser's active session is never cleared.
	recRegBadCh := doCookieReq(v1Routes, http.MethodPost, "/api/v1/auth/me/passkeys/register/finish", "https://emby.zshrc.dev", map[string]any{
		"challenge_id": "nonexistent-challenge",
		"name":         "Bad",
		"credential":   json.RawMessage(`{}`),
	})
	if recRegBadCh.Code != http.StatusBadRequest {
		t.Fatalf("invalid register/finish challenge = %d (%s), want 400", recRegBadCh.Code, recRegBadCh.Body.String())
	}

	// 2c. Explicit JSON null credential returns 400 WITHOUT burning the active challenge.
	recRegNullCred := doCookieReq(v1Routes, http.MethodPost, "/api/v1/auth/me/passkeys/register/finish", "https://emby.zshrc.dev", map[string]any{
		"challenge_id": regChallenge.ChallengeID,
		"name":         "MacBook Pro",
		"credential":   nil,
	})
	if recRegNullCred.Code != http.StatusBadRequest {
		t.Fatalf("null register/finish credential = %d (%s), want 400", recRegNullCred.Code, recRegNullCred.Body.String())
	}

	auth := newAPISoftAuthenticator(t)
	credJSON := auth.create(t, "https://emby.zshrc.dev", regChallenge.Options)
	recRegFinish := doCookieReq(v1Routes, http.MethodPost, "/api/v1/auth/me/passkeys/register/finish", "https://emby.zshrc.dev", map[string]any{
		"challenge_id": regChallenge.ChallengeID,
		"name":         "MacBook Pro",
		"credential":   json.RawMessage(credJSON),
	})
	if recRegFinish.Code != http.StatusCreated {
		t.Fatalf("register/finish = %d (%s), want 201", recRegFinish.Code, recRegFinish.Body.String())
	}
	var createdPK identity.PasskeySummary
	if err := json.Unmarshal(recRegFinish.Body.Bytes(), &createdPK); err != nil {
		t.Fatalf("decode created passkey: %v", err)
	}
	if createdPK.ID <= 0 || createdPK.Name != "MacBook Pro" {
		t.Fatalf("unexpected created passkey: %+v", createdPK)
	}

	// 3. Anti-enumeration & Web passwordless enforcement:
	//    - Wrong password -> 401 unauthorized (does not leak passkey_required).
	//    - Correct password -> 403 passkey_required.
	recWrongPW := doReq(v1Routes, http.MethodPost, "/api/v1/auth/login", "", map[string]string{
		"username": "admin",
		"password": "wrong-password",
	})
	if recWrongPW.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password on passkey user = %d (%s), want 401", recWrongPW.Code, recWrongPW.Body.String())
	}
	recBlocked := doReq(v1Routes, http.MethodPost, "/api/v1/auth/login", "", map[string]string{
		"username": "admin",
		"password": "admin-password-1",
	})
	if recBlocked.Code != http.StatusForbidden {
		t.Fatalf("password login with passkey bound = %d (%s), want 403", recBlocked.Code, recBlocked.Body.String())
	}
	var errEnv httpedge.ErrorEnvelope
	if err := json.Unmarshal(recBlocked.Body.Bytes(), &errEnv); err != nil || errEnv.Error.Code != "passkey_required" {
		t.Fatalf("expected passkey_required error envelope, got %s", recBlocked.Body.String())
	}

	// 3b. CRITICAL: Emby password token MUST NOT be accepted on /api/v1/* or /admin/v1/*.
	embyTok, _, err := idSvc.Authenticate(context.Background(), "admin", "admin-password-1", "Infuse", "apple-tv", "emby", time.Hour)
	if err != nil {
		t.Fatalf("emby Authenticate: %v", err)
	}
	uidPath := "/admin/v1/users/" + strconv.FormatInt(adminUser.ID, 10) + "/passkeys"
	if rec := doReq(v1Routes, http.MethodGet, "/api/v1/auth/me/passkeys", embyTok, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("emby token on /api/v1/auth/me/passkeys = %d, want 401", rec.Code)
	}
	if rec := doReq(v1Routes, http.MethodDelete, "/api/v1/auth/me/passkeys/"+strconv.FormatInt(createdPK.ID, 10), embyTok, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("emby token on DELETE own passkey = %d, want 401", rec.Code)
	}
	if rec := doReq(adminRoutes, http.MethodDelete, uidPath, embyTok, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("emby token on /admin/v1 clear passkeys = %d, want 401", rec.Code)
	}

	// 4a. Non-admin account requesting require_admin=true on /api/v1/auth/login returns 403 admin_required
	//     without minting a session or emitting Set-Cookie: goby_session (preserving any Player cookie),
	//     and repeated attempts are rate-limited to prevent unthrottled bcrypt CPU floods.
	if _, err := idSvc.CreateUser(context.Background(), identity.CreateUserInput{
		Username: "member-only",
		Password: "member-password-123",
		Role:     identity.RoleUser,
	}); err != nil {
		t.Fatalf("CreateUser(member-only): %v", err)
	}
	for i := 1; i <= 3; i++ {
		reqAdminDenied := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"member-only","password":"member-password-123","require_admin":true}`))
		reqAdminDenied.RemoteAddr = "10.0.1.2:44321"
		reqAdminDenied.Host = "emby.zshrc.dev"
		reqAdminDenied.Header.Set("Content-Type", "application/json")
		reqAdminDenied.Header.Set("X-Forwarded-Proto", "https")
		reqAdminDenied.Header.Set("X-Forwarded-For", "198.51.100.89")
		recAdminDenied := httptest.NewRecorder()
		v1Routes.ServeHTTP(recAdminDenied, reqAdminDenied)
		if recAdminDenied.Code != http.StatusForbidden || !strings.Contains(recAdminDenied.Body.String(), `"admin_required"`) {
			t.Fatalf("non-admin require_admin login #%d = %d (%s), want 403 admin_required", i, recAdminDenied.Code, recAdminDenied.Body.String())
		}
		if len(recAdminDenied.Result().Cookies()) != 0 {
			t.Fatalf("non-admin require_admin login unexpectedly set cookies: %+v", recAdminDenied.Result().Cookies())
		}
	}
	reqAdminDeniedRL := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"member-only","password":"member-password-123","require_admin":true}`))
	reqAdminDeniedRL.RemoteAddr = "10.0.1.2:44321"
	reqAdminDeniedRL.Host = "emby.zshrc.dev"
	reqAdminDeniedRL.Header.Set("Content-Type", "application/json")
	reqAdminDeniedRL.Header.Set("X-Forwarded-Proto", "https")
	reqAdminDeniedRL.Header.Set("X-Forwarded-For", "198.51.100.89")
	recAdminDeniedRL := httptest.NewRecorder()
	v1Routes.ServeHTTP(recAdminDeniedRL, reqAdminDeniedRL)
	if recAdminDeniedRL.Code != http.StatusTooManyRequests {
		t.Fatalf("4th non-admin require_admin login = %d (%s), want 429", recAdminDeniedRL.Code, recAdminDeniedRL.Body.String())
	}

	// 4. Passwordless Passkey login succeeds (including empty body with application/json Content-Type)
	//    and sets Secure HttpOnly session cookie.
	reqEmptyBegin := httptest.NewRequest(http.MethodPost, "/api/v1/auth/passkeys/login/begin", nil)
	reqEmptyBegin.RemoteAddr = "10.0.1.2:44321"
	reqEmptyBegin.Host = "emby.zshrc.dev"
	reqEmptyBegin.Header.Set("Content-Type", "application/json")
	reqEmptyBegin.Header.Set("X-Forwarded-Proto", "https")
	reqEmptyBegin.Header.Set("X-Forwarded-For", "198.51.100.88")
	recEmptyBegin := httptest.NewRecorder()
	v1Routes.ServeHTTP(recEmptyBegin, reqEmptyBegin)
	if recEmptyBegin.Code != http.StatusOK {
		t.Fatalf("empty-body application/json login/begin = %d (%s), want 200", recEmptyBegin.Code, recEmptyBegin.Body.String())
	}
	recLoginBegin := doReq(v1Routes, http.MethodPost, "/api/v1/auth/passkeys/login/begin", "", map[string]any{})
	if recLoginBegin.Code != http.StatusOK {
		t.Fatalf("login/begin = %d (%s), want 200", recLoginBegin.Code, recLoginBegin.Body.String())
	}
	var loginChallenge apiv1.PasskeyChallengeResponse
	if err := json.Unmarshal(recLoginBegin.Body.Bytes(), &loginChallenge); err != nil {
		t.Fatalf("decode loginChallenge: %v", err)
	}
	// Explicit JSON null credential on login/finish returns 400 WITHOUT consuming the challenge.
	recLoginNullCred := doReq(v1Routes, http.MethodPost, "/api/v1/auth/passkeys/login/finish", "", map[string]any{
		"challenge_id": loginChallenge.ChallengeID,
		"credential":   nil,
	})
	if recLoginNullCred.Code != http.StatusBadRequest {
		t.Fatalf("null login/finish credential = %d (%s), want 400", recLoginNullCred.Code, recLoginNullCred.Body.String())
	}

	assertJSON := auth.assert(t, "https://emby.zshrc.dev", loginChallenge.Options)
	recLoginFinish := doReq(v1Routes, http.MethodPost, "/api/v1/auth/passkeys/login/finish", "", map[string]any{
		"challenge_id": loginChallenge.ChallengeID,
		"credential":   json.RawMessage(assertJSON),
		"client_name":  "Goby Web Player",
		"device_id":    "web-1",
	})
	if recLoginFinish.Code != http.StatusOK {
		t.Fatalf("login/finish = %d (%s), want 200", recLoginFinish.Code, recLoginFinish.Body.String())
	}
	var pkSession apiv1.LoginResponse
	if err := json.Unmarshal(recLoginFinish.Body.Bytes(), &pkSession); err != nil {
		t.Fatalf("decode pkSession: %v", err)
	}
	if pkSession.AccessToken == "" || pkSession.User.ID != adminUser.ID {
		t.Fatalf("unexpected passkey session: %+v", pkSession)
	}
	var foundSecureCookie bool
	for _, c := range recLoginFinish.Result().Cookies() {
		if c.Name == httpedge.SessionCookieName && c.Secure && c.HttpOnly {
			foundSecureCookie = true
		}
	}
	if !foundSecureCookie {
		t.Fatalf("expected Secure HttpOnly %s cookie, got %+v", httpedge.SessionCookieName, recLoginFinish.Result().Cookies())
	}

	// 5. Admin inspects and clears user's Passkeys -> password login is restored.
	recAdminList := doReq(adminRoutes, http.MethodGet, uidPath, pkSession.AccessToken, nil)
	if recAdminList.Code != http.StatusOK {
		t.Fatalf("admin list passkeys = %d (%s), want 200", recAdminList.Code, recAdminList.Body.String())
	}
	var adminList adminapi.UserPasskeysResponse
	if err := json.Unmarshal(recAdminList.Body.Bytes(), &adminList); err != nil || adminList.Total != 1 {
		t.Fatalf("unexpected admin passkeys list: %s", recAdminList.Body.String())
	}

	recAdminClear := doReq(adminRoutes, http.MethodDelete, uidPath, pkSession.AccessToken, nil)
	if recAdminClear.Code != http.StatusNoContent {
		t.Fatalf("admin clear passkeys = %d (%s), want 204", recAdminClear.Code, recAdminClear.Body.String())
	}
	// Clearing passkeys must immediately revoke prior active sessions.
	if rec := doReq(v1Routes, http.MethodGet, "/api/v1/auth/me/passkeys", pkSession.AccessToken, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("prior passkey session after admin clear = %d, want 401", rec.Code)
	}

	// Advance clock past previous failed password attempts window so clean restore check runs.
	now = now.Add(6 * time.Minute)
	recRestored := doReq(v1Routes, http.MethodPost, "/api/v1/auth/login", "", map[string]string{
		"username": "admin",
		"password": "admin-password-1",
	})
	if recRestored.Code != http.StatusOK {
		t.Fatalf("password login after admin clear = %d (%s), want 200", recRestored.Code, recRestored.Body.String())
	}
	var restoredCookie *http.Cookie
	for _, c := range recRestored.Result().Cookies() {
		if c.Name == httpedge.SessionCookieName {
			restoredCookie = c
		}
	}
	if restoredCookie == nil {
		t.Fatalf("missing %s cookie on restored login", httpedge.SessionCookieName)
	}

	// 6. Password-login failures using reserved-looking usernames ("__passkey__" / "passkey")
	//    MUST NOT collide with the disjoint Passkey rate-limit namespace.
	for i := 0; i < 3; i++ {
		if rec := doReq(v1Routes, http.MethodPost, "/api/v1/auth/login", "", map[string]string{
			"username": "__passkey__",
			"password": "bad-password",
		}); rec.Code != http.StatusUnauthorized {
			t.Fatalf("decoy __passkey__ login #%d = %d, want 401", i+1, rec.Code)
		}
	}
	if rec := doReq(v1Routes, http.MethodPost, "/api/v1/auth/passkeys/login/begin", "", map[string]any{}); rec.Code != http.StatusOK {
		t.Fatalf("passkey login/begin after __passkey__ password failures = %d, want 200 (disjoint bucket)", rec.Code)
	}

	// 7. Per-IP rate limiting on unauthenticated POST /api/v1/auth/passkeys/login/begin
	//    (19 more requests complete the 20/min window; 21st returns 429 + Retry-After).
	for i := 0; i < 19; i++ {
		if rec := doReq(v1Routes, http.MethodPost, "/api/v1/auth/passkeys/login/begin", "", map[string]any{}); rec.Code != http.StatusOK {
			t.Fatalf("login/begin #%d = %d, want 200", i+2, rec.Code)
		}
	}
	recBeginLimited := doReq(v1Routes, http.MethodPost, "/api/v1/auth/passkeys/login/begin", "", map[string]any{})
	if recBeginLimited.Code != http.StatusTooManyRequests || recBeginLimited.Header().Get("Retry-After") == "" {
		t.Fatalf("21st login/begin = %d (Retry-After=%q), want 429 with Retry-After", recBeginLimited.Code, recBeginLimited.Header().Get("Retry-After"))
	}

	// 8. Repeated invalid Passkey login finish attempts trigger 429 per-IP rate limiting
	//    (section 6 already recorded 3 IP failures from 198.51.100.77; 7 more reach MaxFailuresPerIP=10).
	for i := 0; i < 7; i++ {
		recBad := doReq(v1Routes, http.MethodPost, "/api/v1/auth/passkeys/login/finish", "", map[string]any{
			"challenge_id": "invalid-challenge",
			"credential":   json.RawMessage(`{}`),
		})
		if recBad.Code != http.StatusUnauthorized {
			t.Fatalf("invalid finish #%d = %d, want 401", i+1, recBad.Code)
		}
	}
	recLimited := doReq(v1Routes, http.MethodPost, "/api/v1/auth/passkeys/login/finish", "", map[string]any{
		"challenge_id": "invalid-challenge",
		"credential":   json.RawMessage(`{}`),
	})
	if recLimited.Code != http.StatusTooManyRequests {
		t.Fatalf("rate-limited finish = %d (%s), want 429", recLimited.Code, recLimited.Body.String())
	}
	// Once per-IP blocked, beginPasskeyLogin also returns 429 after the 1-minute begin window clears.
	now = now.Add(2 * time.Minute)
	recBeginIPBlocked := doReq(v1Routes, http.MethodPost, "/api/v1/auth/passkeys/login/begin", "", map[string]any{})
	if recBeginIPBlocked.Code != http.StatusTooManyRequests {
		t.Fatalf("IP-blocked login/begin = %d (%s), want 429", recBeginIPBlocked.Code, recBeginIPBlocked.Body.String())
	}

	// 9. Non-default port Host:port (e.g. emby.zshrc.dev:8443) is preserved for Cookie CSRF & WebAuthn.
	reqPort := httptest.NewRequest(http.MethodPost, "/api/v1/auth/me/passkeys/register/begin", bytes.NewReader([]byte(`{}`)))
	reqPort.RemoteAddr = "10.0.1.2:44321"
	reqPort.Host = "emby.zshrc.dev:8443"
	reqPort.Header.Set("Content-Type", "application/json")
	reqPort.Header.Set("X-Forwarded-Proto", "https")
	reqPort.Header.Set("Origin", "https://emby.zshrc.dev:8443")
	reqPort.AddCookie(restoredCookie)
	recPort := httptest.NewRecorder()
	v1Routes.ServeHTTP(recPort, reqPort)
	if recPort.Code != http.StatusOK {
		t.Fatalf("cookie register/begin on :8443 = %d (%s), want 200", recPort.Code, recPort.Body.String())
	}

	// 10. Cross-site simple POSTs without application/json Content-Type are rejected with 415
	//     before consuming per-IP login challenge slots, and IPv6 /64 prefix bucketing caps
	//     cycling /128 addresses cleanly.
	reqNoCT := httptest.NewRequest(http.MethodPost, "/api/v1/auth/passkeys/login/begin", strings.NewReader(`{}`))
	reqNoCT.RemoteAddr = "10.0.1.2:44321"
	reqNoCT.Host = "emby.zshrc.dev"
	reqNoCT.Header.Set("X-Forwarded-Proto", "https")
	reqNoCT.Header.Set("X-Forwarded-For", "2001:db8:cafe:1::1")
	recNoCT := httptest.NewRecorder()
	v1Routes.ServeHTTP(recNoCT, reqNoCT)
	if recNoCT.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("login/begin without JSON Content-Type = %d (%s), want 415", recNoCT.Code, recNoCT.Body.String())
	}
	// Duplicate Content-Type headers must fail closed with 415.
	reqDupCT := httptest.NewRequest(http.MethodPost, "/api/v1/auth/passkeys/login/begin", strings.NewReader(`{}`))
	reqDupCT.RemoteAddr = "10.0.1.2:44321"
	reqDupCT.Host = "emby.zshrc.dev"
	reqDupCT.Header.Add("Content-Type", "application/json")
	reqDupCT.Header.Add("Content-Type", "text/plain")
	reqDupCT.Header.Set("X-Forwarded-Proto", "https")
	reqDupCT.Header.Set("X-Forwarded-For", "2001:db8:cafe:1::1")
	recDupCT := httptest.NewRecorder()
	v1Routes.ServeHTTP(recDupCT, reqDupCT)
	if recDupCT.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("login/begin with duplicate Content-Type = %d (%s), want 415", recDupCT.Code, recDupCT.Body.String())
	}
	// Non-application, malformed, blank, non-ASCII, or >127-byte +json media types must return 415.
	for _, badCT := range []string{
		"text/plain+json",
		"application/+json",
		"   ",
	} {
		reqBadCT := httptest.NewRequest(http.MethodPost, "/api/v1/auth/passkeys/login/begin", strings.NewReader(`{}`))
		reqBadCT.RemoteAddr = "10.0.1.2:44321"
		reqBadCT.Host = "emby.zshrc.dev"
		reqBadCT.Header.Set("Content-Type", badCT)
		reqBadCT.Header.Set("X-Forwarded-Proto", "https")
		reqBadCT.Header.Set("X-Forwarded-For", "2001:db8:cafe:1::1")
		recBadCT := httptest.NewRecorder()
		v1Routes.ServeHTTP(recBadCT, reqBadCT)
		if recBadCT.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("login/begin with %q = %d (%s), want 415", badCT, recBadCT.Code, recBadCT.Body.String())
		}
	}
	// Oversized (>1 MiB) body on login/begin must return 413 Payload Too Large.
	oversized := `{"pad":"` + strings.Repeat("a", int(httpedge.MaxJSONBodyBytes)+128) + `"}`
	reqTooLarge := httptest.NewRequest(http.MethodPost, "/api/v1/auth/passkeys/login/begin", strings.NewReader(oversized))
	reqTooLarge.RemoteAddr = "10.0.1.2:44321"
	reqTooLarge.Host = "emby.zshrc.dev"
	reqTooLarge.Header.Set("Content-Type", "application/json")
	reqTooLarge.Header.Set("X-Forwarded-Proto", "https")
	reqTooLarge.Header.Set("X-Forwarded-For", "2001:db8:cafe:1::1")
	recTooLarge := httptest.NewRecorder()
	v1Routes.ServeHTTP(recTooLarge, reqTooLarge)
	if recTooLarge.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("login/begin with >1 MiB body = %d (%s), want 413", recTooLarge.Code, recTooLarge.Body.String())
	}
	// Malformed JSON body on login/begin must return 400 Bad Request, and typeless no-cors POSTs
	// to login/finish or /auth/login must return 415 Unsupported Media Type before reading body.
	reqBadJSONBegin := httptest.NewRequest(http.MethodPost, "/api/v1/auth/passkeys/login/begin", strings.NewReader(`{broken`))
	reqBadJSONBegin.RemoteAddr = "10.0.1.2:44321"
	reqBadJSONBegin.Host = "emby.zshrc.dev"
	reqBadJSONBegin.Header.Set("Content-Type", "application/json")
	reqBadJSONBegin.Header.Set("X-Forwarded-Proto", "https")
	reqBadJSONBegin.Header.Set("X-Forwarded-For", "2001:db8:cafe:1::1")
	recBadJSONBegin := httptest.NewRecorder()
	v1Routes.ServeHTTP(recBadJSONBegin, reqBadJSONBegin)
	if recBadJSONBegin.Code != http.StatusBadRequest {
		t.Fatalf("login/begin with malformed JSON = %d (%s), want 400", recBadJSONBegin.Code, recBadJSONBegin.Body.String())
	}
	reqFinNoCT := httptest.NewRequest(http.MethodPost, "/api/v1/auth/passkeys/login/finish", strings.NewReader(`{broken`))
	reqFinNoCT.RemoteAddr = "10.0.1.2:44321"
	reqFinNoCT.Host = "emby.zshrc.dev"
	reqFinNoCT.Header.Set("X-Forwarded-Proto", "https")
	reqFinNoCT.Header.Set("X-Forwarded-For", "2001:db8:cafe:1::1")
	recFinNoCT := httptest.NewRecorder()
	v1Routes.ServeHTTP(recFinNoCT, reqFinNoCT)
	if recFinNoCT.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("login/finish without JSON Content-Type = %d (%s), want 415", recFinNoCT.Code, recFinNoCT.Body.String())
	}
	reqLoginNoCT := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{broken`))
	reqLoginNoCT.RemoteAddr = "10.0.1.2:44321"
	reqLoginNoCT.Host = "emby.zshrc.dev"
	reqLoginNoCT.Header.Set("X-Forwarded-Proto", "https")
	reqLoginNoCT.Header.Set("X-Forwarded-For", "2001:db8:cafe:1::1")
	recLoginNoCT := httptest.NewRecorder()
	v1Routes.ServeHTTP(recLoginNoCT, reqLoginNoCT)
	if recLoginNoCT.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("/auth/login without JSON Content-Type = %d (%s), want 415", recLoginNoCT.Code, recLoginNoCT.Body.String())
	}
	for i := 1; i <= 20; i++ {
		reqV6 := httptest.NewRequest(http.MethodPost, "/api/v1/auth/passkeys/login/begin", strings.NewReader(`{}`))
		reqV6.RemoteAddr = "10.0.1.2:44321"
		reqV6.Host = "emby.zshrc.dev"
		reqV6.Header.Set("Content-Type", "application/json")
		reqV6.Header.Set("X-Forwarded-Proto", "https")
		reqV6.Header.Set("X-Forwarded-For", "2001:db8:cafe:1::"+strconv.Itoa(i))
		recV6 := httptest.NewRecorder()
		v1Routes.ServeHTTP(recV6, reqV6)
		if recV6.Code != http.StatusOK {
			t.Fatalf("IPv6 /64 login/begin #%d = %d (%s), want 200", i, recV6.Code, recV6.Body.String())
		}
	}
	reqV6Over := httptest.NewRequest(http.MethodPost, "/api/v1/auth/passkeys/login/begin", strings.NewReader(`{}`))
	reqV6Over.RemoteAddr = "10.0.1.2:44321"
	reqV6Over.Host = "emby.zshrc.dev"
	reqV6Over.Header.Set("Content-Type", "application/json")
	reqV6Over.Header.Set("X-Forwarded-Proto", "https")
	reqV6Over.Header.Set("X-Forwarded-For", "2001:db8:cafe:1::999")
	recV6Over := httptest.NewRecorder()
	v1Routes.ServeHTTP(recV6Over, reqV6Over)
	if recV6Over.Code != http.StatusTooManyRequests {
		t.Fatalf("21st IPv6 /64 login/begin = %d (%s), want 429", recV6Over.Code, recV6Over.Body.String())
	}

	// 11. IPv6 /64 prefix bucketing also applies to login/finish LoginRateLimiter and IsIPBlocked.
	for i := 1; i <= 10; i++ {
		reqFinV6 := httptest.NewRequest(http.MethodPost, "/api/v1/auth/passkeys/login/finish", strings.NewReader(`{"challenge_id":"bad","credential":{}}`))
		reqFinV6.RemoteAddr = "10.0.1.2:44321"
		reqFinV6.Host = "emby.zshrc.dev"
		reqFinV6.Header.Set("Content-Type", "application/json")
		reqFinV6.Header.Set("X-Forwarded-Proto", "https")
		reqFinV6.Header.Set("X-Forwarded-For", "2001:db8:beef:1::"+strconv.Itoa(i))
		recFinV6 := httptest.NewRecorder()
		v1Routes.ServeHTTP(recFinV6, reqFinV6)
		if recFinV6.Code != http.StatusUnauthorized {
			t.Fatalf("IPv6 /64 login/finish #%d = %d, want 401", i, recFinV6.Code)
		}
	}
	reqFinV6Over := httptest.NewRequest(http.MethodPost, "/api/v1/auth/passkeys/login/finish", strings.NewReader(`{"challenge_id":"bad","credential":{}}`))
	reqFinV6Over.RemoteAddr = "10.0.1.2:44321"
	reqFinV6Over.Host = "emby.zshrc.dev"
	reqFinV6Over.Header.Set("Content-Type", "application/json")
	reqFinV6Over.Header.Set("X-Forwarded-Proto", "https")
	reqFinV6Over.Header.Set("X-Forwarded-For", "2001:db8:beef:1::999")
	recFinV6Over := httptest.NewRecorder()
	v1Routes.ServeHTTP(recFinV6Over, reqFinV6Over)
	if recFinV6Over.Code != http.StatusTooManyRequests {
		t.Fatalf("11th IPv6 /64 login/finish = %d (%s), want 429", recFinV6Over.Code, recFinV6Over.Body.String())
	}
	reqBeginV6Blocked := httptest.NewRequest(http.MethodPost, "/api/v1/auth/passkeys/login/begin", strings.NewReader(`{}`))
	reqBeginV6Blocked.RemoteAddr = "10.0.1.2:44321"
	reqBeginV6Blocked.Host = "emby.zshrc.dev"
	reqBeginV6Blocked.Header.Set("Content-Type", "application/json")
	reqBeginV6Blocked.Header.Set("X-Forwarded-Proto", "https")
	reqBeginV6Blocked.Header.Set("X-Forwarded-For", "2001:db8:beef:1::abc")
	recBeginV6Blocked := httptest.NewRecorder()
	v1Routes.ServeHTTP(recBeginV6Blocked, reqBeginV6Blocked)
	if recBeginV6Blocked.Code != http.StatusTooManyRequests {
		t.Fatalf("IPv6 /64 blocked login/begin = %d (%s), want 429", recBeginV6Blocked.Code, recBeginV6Blocked.Body.String())
	}

	// 12. Password login and Passkey login share the same IPv6 /64 per-IP failure budget.
	for i := 1; i <= 10; i++ {
		reqPwV6 := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"nobody-`+strconv.Itoa(i)+`","password":"bad"}`))
		reqPwV6.RemoteAddr = "10.0.1.2:44321"
		reqPwV6.Host = "emby.zshrc.dev"
		reqPwV6.Header.Set("Content-Type", "application/json")
		reqPwV6.Header.Set("X-Forwarded-Proto", "https")
		reqPwV6.Header.Set("X-Forwarded-For", "2001:db8:dead:1::"+strconv.Itoa(i))
		recPwV6 := httptest.NewRecorder()
		v1Routes.ServeHTTP(recPwV6, reqPwV6)
		if recPwV6.Code != http.StatusUnauthorized {
			t.Fatalf("IPv6 /64 password login #%d = %d, want 401", i, recPwV6.Code)
		}
	}
	reqCrossBlocked := httptest.NewRequest(http.MethodPost, "/api/v1/auth/passkeys/login/begin", strings.NewReader(`{}`))
	reqCrossBlocked.RemoteAddr = "10.0.1.2:44321"
	reqCrossBlocked.Host = "emby.zshrc.dev"
	reqCrossBlocked.Header.Set("Content-Type", "application/json")
	reqCrossBlocked.Header.Set("X-Forwarded-Proto", "https")
	reqCrossBlocked.Header.Set("X-Forwarded-For", "2001:db8:dead:1::999")
	recCrossBlocked := httptest.NewRecorder()
	v1Routes.ServeHTTP(recCrossBlocked, reqCrossBlocked)
	if recCrossBlocked.Code != http.StatusTooManyRequests {
		t.Fatalf("passkey login/begin after password IPv6 /64 lockout = %d (%s), want 429", recCrossBlocked.Code, recCrossBlocked.Body.String())
	}
}
