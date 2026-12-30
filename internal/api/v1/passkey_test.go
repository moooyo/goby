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
	memAuthRepo
	pkMu     sync.Mutex
	nextPKID int64
	passkeys map[int64]identity.Passkey
}

func newPasskeyMemRepo() *passkeyMemRepo {
	return &passkeyMemRepo{
		memAuthRepo: *newMemAuthRepo(),
		passkeys:    make(map[int64]identity.Passkey),
	}
}

func (r *passkeyMemRepo) CreatePasskey(_ context.Context, pk identity.Passkey) (identity.Passkey, error) {
	r.pkMu.Lock()
	defer r.pkMu.Unlock()
	for _, existing := range r.passkeys {
		if bytes.Equal(existing.CredentialID, pk.CredentialID) {
			return identity.Passkey{}, identity.ErrConflict
		}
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

func (r *passkeyMemRepo) UpdatePasskeyAfterLogin(_ context.Context, passkeyID int64, expectedSignCount, nextSignCount uint32, cloneWarning, userPresent, userVerified, backupEligible, backupState bool, usedAt time.Time) error {
	r.pkMu.Lock()
	defer r.pkMu.Unlock()
	pk, ok := r.passkeys[passkeyID]
	if !ok {
		return identity.ErrNotFound
	}
	if cloneWarning {
		pk.CloneWarning = true
		r.passkeys[passkeyID] = pk
		return nil
	}
	if pk.CloneWarning {
		return identity.ErrPasskeyCloned
	}
	zeroSynced := pk.SignCount == 0 && nextSignCount == 0
	monotonic := pk.SignCount == expectedSignCount && nextSignCount > pk.SignCount
	if !zeroSynced && !monotonic {
		if nextSignCount <= pk.SignCount && (pk.SignCount > 0 || nextSignCount > 0) {
			pk.CloneWarning = true
			r.passkeys[passkeyID] = pk
		}
		return identity.ErrPasskeyCloned
	}
	pk.SignCount = nextSignCount
	pk.UserPresent = userPresent
	pk.UserVerified = pk.UserVerified || userVerified
	pk.BackupEligible = backupEligible
	pk.BackupState = backupState
	t := usedAt.UTC()
	pk.LastUsedAt = &t
	r.passkeys[passkeyID] = pk
	return nil
}

func (r *passkeyMemRepo) DeleteUserPasskey(_ context.Context, userID, passkeyID int64) error {
	r.pkMu.Lock()
	defer r.pkMu.Unlock()
	pk, ok := r.passkeys[passkeyID]
	if !ok || pk.UserID != userID {
		return identity.ErrNotFound
	}
	delete(r.passkeys, passkeyID)
	return nil
}

func (r *passkeyMemRepo) DeleteAllUserPasskeys(_ context.Context, userID int64) (int64, error) {
	r.pkMu.Lock()
	defer r.pkMu.Unlock()
	var n int64
	for id, pk := range r.passkeys {
		if pk.UserID == userID {
			delete(r.passkeys, id)
			n++
		}
	}
	return n, nil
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
		req.Host = "10.0.1.3:8096"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("X-Forwarded-Host", "emby.zshrc.dev")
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

	// 2. Cookie-authenticated Passkey registration behind Host-rewriting trusted proxy
	//    verifies CSRF origin check honors X-Forwarded-Host (same-origin allowed, cross-origin rejected).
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
		req.Host = "10.0.1.3:8096"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("X-Forwarded-Host", "emby.zshrc.dev")
		req.Header.Set("X-Forwarded-For", "198.51.100.77")
		if originHdr != "" {
			req.Header.Set("Origin", originHdr)
		}
		req.AddCookie(sessionCookie)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	recEvilCSRF := doCookieReq(v1Routes, http.MethodPost, "/api/v1/auth/me/passkeys/register/begin", "https://evil.example.com", map[string]any{})
	if recEvilCSRF.Code != http.StatusForbidden {
		t.Fatalf("cross-origin cookie register/begin = %d, want 403", recEvilCSRF.Code)
	}

	recRegBegin := doCookieReq(v1Routes, http.MethodPost, "/api/v1/auth/me/passkeys/register/begin", "https://emby.zshrc.dev", map[string]any{})
	if recRegBegin.Code != http.StatusOK {
		t.Fatalf("cookie register/begin behind X-Forwarded-Host = %d (%s), want 200", recRegBegin.Code, recRegBegin.Body.String())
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

	// 4. Passwordless Passkey login succeeds and sets Secure HttpOnly session cookie.
	recLoginBegin := doReq(v1Routes, http.MethodPost, "/api/v1/auth/passkeys/login/begin", "", nil)
	if recLoginBegin.Code != http.StatusOK {
		t.Fatalf("login/begin = %d (%s), want 200", recLoginBegin.Code, recLoginBegin.Body.String())
	}
	var loginChallenge apiv1.PasskeyChallengeResponse
	if err := json.Unmarshal(recLoginBegin.Body.Bytes(), &loginChallenge); err != nil {
		t.Fatalf("decode loginChallenge: %v", err)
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

	// Advance clock past previous failed password attempts window so clean restore check runs.
	now = now.Add(6 * time.Minute)
	recRestored := doReq(v1Routes, http.MethodPost, "/api/v1/auth/login", "", map[string]string{
		"username": "admin",
		"password": "admin-password-1",
	})
	if recRestored.Code != http.StatusOK {
		t.Fatalf("password login after admin clear = %d (%s), want 200", recRestored.Code, recRestored.Body.String())
	}

	// 6. Per-IP rate limiting on unauthenticated POST /api/v1/auth/passkeys/login/begin.
	for i := 0; i < 20; i++ {
		if rec := doReq(v1Routes, http.MethodPost, "/api/v1/auth/passkeys/login/begin", "", nil); rec.Code != http.StatusOK {
			t.Fatalf("login/begin #%d = %d, want 200", i+1, rec.Code)
		}
	}
	recBeginLimited := doReq(v1Routes, http.MethodPost, "/api/v1/auth/passkeys/login/begin", "", nil)
	if recBeginLimited.Code != http.StatusTooManyRequests || recBeginLimited.Header().Get("Retry-After") == "" {
		t.Fatalf("21st login/begin = %d (Retry-After=%q), want 429 with Retry-After", recBeginLimited.Code, recBeginLimited.Header().Get("Retry-After"))
	}

	// 7. Repeated invalid Passkey login finish attempts trigger 429 rate limiting.
	for i := 0; i < 3; i++ {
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
}
