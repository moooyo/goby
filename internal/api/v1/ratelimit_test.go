package apiv1_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/moooyo/goby/internal/api/httpedge"
	apiv1 "github.com/moooyo/goby/internal/api/v1"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
)

func TestNativeLoginRateLimitReturns429WithRetryAfter(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 13, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	idSvc := identity.NewService(identity.NewPGRepository(pgtest.Open(t)),
		identity.WithBcryptCost(bcrypt.MinCost),
		identity.WithClock(nowFn),
	)
	defer idSvc.Close()

	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "alice",
		Password: "correct-password",
		Role:     identity.RoleUser,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	limiter := identity.NewLoginRateLimiter(identity.LoginRateLimiterConfig{
		MaxFailuresPerPair: 3,
		FailureWindow:      2 * time.Minute,
		MaxFailuresPerIP:   10,
		IPFailureWindow:    2 * time.Minute,
		Now:                nowFn,
	})
	routes := apiv1.NewHandler(apiv1.Config{
		Identity:         idSvc,
		LoginRateLimiter: limiter,
		Now:              nowFn,
	}).Routes()

	postLogin := func(remoteAddr, username, password string) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(map[string]string{"username": username, "password": password})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader(raw))
		req.RemoteAddr = remoteAddr
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		routes.ServeHTTP(rec, req)
		return rec
	}

	// 3 failed logins return 401.
	for i := 0; i < 3; i++ {
		if rec := postLogin("198.51.100.10:1234", "alice", "wrong-password"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d status = %d, want 401", i+1, rec.Code)
		}
	}

	// 4th attempt is rate-limited with 429 + positive Retry-After.
	rec429 := postLogin("198.51.100.10:5678", "alice", "correct-password")
	if rec429.Code != http.StatusTooManyRequests {
		t.Fatalf("4th attempt status = %d, want 429 (body=%s)", rec429.Code, rec429.Body.String())
	}
	retrySecs, err := strconv.Atoi(rec429.Header().Get("Retry-After"))
	if err != nil || retrySecs <= 0 {
		t.Fatalf("invalid Retry-After header: %q", rec429.Header().Get("Retry-After"))
	}

	// Different client IP can still authenticate cleanly.
	if recOK := postLogin("198.51.100.11:9000", "alice", "correct-password"); recOK.Code != http.StatusOK {
		t.Fatalf("other IP status = %d, want 200", recOK.Code)
	}

	// After window elapses, original IP can authenticate again.
	now = now.Add(3 * time.Minute)
	if recAfter := postLogin("198.51.100.10:9000", "alice", "correct-password"); recAfter.Code != http.StatusOK {
		t.Fatalf("after window status = %d, want 200", recAfter.Code)
	}
}

type memAuthRepo struct {
	identity.Repository
	mu           sync.Mutex
	nextUserID   int64
	nextSessID   int64
	users        map[int64]identity.User
	sessions     map[string]identity.Session
	updateErr    error
	prefsErr     error
}

func newMemAuthRepo() *memAuthRepo {
	return &memAuthRepo{
		users:    make(map[int64]identity.User),
		sessions: make(map[string]identity.Session),
	}
}

func (r *memAuthRepo) CreateUser(_ context.Context, u identity.User) (identity.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextUserID++
	u.ID = r.nextUserID
	r.users[u.ID] = u.Clone()
	return u.Clone(), nil
}

func (r *memAuthRepo) GetUser(_ context.Context, id int64) (identity.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.users[id]
	if !ok {
		return identity.User{}, identity.ErrNotFound
	}
	return u.Clone(), nil
}

func (r *memAuthRepo) GetUserByUsername(_ context.Context, username string) (identity.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, u := range r.users {
		if u.Username == username {
			return u.Clone(), nil
		}
	}
	return identity.User{}, identity.ErrNotFound
}

func (r *memAuthRepo) CreateSession(_ context.Context, s identity.Session, tokenHash []byte) (identity.Session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s.ExpectedAuthGen > 0 {
		u, ok := r.users[s.UserID]
		if !ok {
			return identity.Session{}, identity.ErrUnauthorized
		}
		if u.Disabled {
			return identity.Session{}, identity.ErrDisabled
		}
		if u.AuthGen != s.ExpectedAuthGen {
			return identity.Session{}, identity.ErrUnauthorized
		}
	}
	r.nextSessID++
	s.ID = r.nextSessID
	r.sessions[string(tokenHash)] = s
	return s, nil
}

func (r *memAuthRepo) GetSessionByTokenHash(_ context.Context, tokenHash []byte) (identity.Session, identity.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.sessions[string(tokenHash)]
	if !ok {
		return identity.Session{}, identity.User{}, identity.ErrNotFound
	}
	u, ok := r.users[s.UserID]
	if !ok {
		return identity.Session{}, identity.User{}, identity.ErrNotFound
	}
	return s, u.Clone(), nil
}

func (r *memAuthRepo) TouchSession(_ context.Context, _ int64, _ time.Time) error { return nil }

func (r *memAuthRepo) ListUserSessions(_ context.Context, userID int64, _ time.Time) ([]identity.Session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []identity.Session
	for _, s := range r.sessions {
		if s.UserID == userID && s.RevokedAt == nil {
			out = append(out, s)
		}
	}
	return out, nil
}

func (r *memAuthRepo) RevokeSession(_ context.Context, sessionID int64, revokedAt time.Time) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, s := range r.sessions {
		if s.ID == sessionID {
			t := revokedAt
			s.RevokedAt = &t
			r.sessions[k] = s
			return s.UserID, nil
		}
	}
	return 0, identity.ErrNotFound
}

func (r *memAuthRepo) UpdatePasswordHash(_ context.Context, userID int64, hash string, now time.Time) (identity.UserAuthState, []int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.updateErr != nil {
		return identity.UserAuthState{}, nil, r.updateErr
	}
	u, ok := r.users[userID]
	if !ok {
		return identity.UserAuthState{}, nil, identity.ErrNotFound
	}
	u.PasswordHash = hash
	u.AuthGen++
	u.UpdatedAt = now
	r.users[userID] = u
	var revokedIDs []int64
	for k, s := range r.sessions {
		if s.UserID == userID && s.RevokedAt == nil {
			t := now
			s.RevokedAt = &t
			r.sessions[k] = s
			revokedIDs = append(revokedIDs, s.ID)
		}
	}
	return u.AuthState(), revokedIDs, nil
}

func (r *memAuthRepo) UpdateUserUIPrefs(_ context.Context, userID int64, uiPrefs map[string]any, now time.Time) (identity.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.prefsErr != nil {
		return identity.User{}, r.prefsErr
	}
	u, ok := r.users[userID]
	if !ok {
		return identity.User{}, identity.ErrNotFound
	}
	u.UIPrefs = uiPrefs
	u.UpdatedAt = now
	r.users[userID] = u
	return u.Clone(), nil
}

func TestChangeOwnPasswordRateLimitErrorSanitizationTrustedProxyAndNilMediaPlane(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	repo := newMemAuthRepo()
	idSvc := identity.NewService(repo, identity.WithBcryptCost(bcrypt.MinCost), identity.WithClock(nowFn))
	defer idSvc.Close()

	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "alice",
		Password: "correct-password",
		Role:     identity.RoleUser,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	tok, _, err := idSvc.Authenticate(ctx, "alice", "correct-password", "web", "d1", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}

	limiter := identity.NewLoginRateLimiter(identity.LoginRateLimiterConfig{
		MaxFailuresPerPair: 2,
		FailureWindow:      2 * time.Minute,
		MaxFailuresPerIP:   10,
		IPFailureWindow:    2 * time.Minute,
		Now:                nowFn,
	})
	routes := apiv1.NewHandler(apiv1.Config{
		Identity:         idSvc,
		LoginRateLimiter: limiter,
		TrustedProxies:   []string{"10.0.0.1/32"},
		Now:              nowFn,
	}).Routes()

	// 1. GET /api/v1/playback/capabilities succeeds without panicking when MediaPlane is nil.
	capReq := httptest.NewRequest(http.MethodGet, "/api/v1/playback/capabilities", nil)
	capReq.Header.Set("Authorization", "Bearer "+tok)
	capRec := httptest.NewRecorder()
	routes.ServeHTTP(capRec, capReq)
	if capRec.Code != http.StatusOK {
		t.Fatalf("capabilities with nil mediaPlane status = %d, want 200 (body=%s)", capRec.Code, capRec.Body.String())
	}
	var caps apiv1.CapabilitiesResponse
	if err := json.Unmarshal(capRec.Body.Bytes(), &caps); err != nil {
		t.Fatalf("decode capabilities: %v", err)
	}
	if caps.ParallelLimit != mediaplane.DefaultMaxDownloadsPerUser {
		t.Fatalf("ParallelLimit = %d, want %d", caps.ParallelLimit, mediaplane.DefaultMaxDownloadsPerUser)
	}

	// 2. TrustedProxies gates X-Forwarded-Proto for session cookie Secure attribute.
	loginPayload := `{"username":"alice","password":"correct-password"}`
	reqUntrusted := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(loginPayload))
	reqUntrusted.RemoteAddr = "203.0.113.5:1234"
	reqUntrusted.Header.Set("Content-Type", "application/json")
	reqUntrusted.Header.Set("X-Forwarded-Proto", "https")
	recUntrusted := httptest.NewRecorder()
	routes.ServeHTTP(recUntrusted, reqUntrusted)
	if recUntrusted.Code != http.StatusOK || recUntrusted.Result().Cookies()[0].Secure {
		t.Fatalf("untrusted X-Forwarded-Proto cookie should not be Secure: status=%d cookie=%+v", recUntrusted.Code, recUntrusted.Result().Cookies())
	}

	reqTrusted := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(loginPayload))
	reqTrusted.RemoteAddr = "10.0.0.1:443"
	reqTrusted.Header.Set("Content-Type", "application/json")
	reqTrusted.Header.Set("X-Forwarded-Proto", "http, https")
	recTrusted := httptest.NewRecorder()
	routes.ServeHTTP(recTrusted, reqTrusted)
	if recTrusted.Code != http.StatusOK || !recTrusted.Result().Cookies()[0].Secure {
		t.Fatalf("trusted proxy rightmost X-Forwarded-Proto=https should set Secure=true: status=%d cookie=%+v", recTrusted.Code, recTrusted.Result().Cookies())
	}

	// 3. ChangeOwnPassword enforces LoginRateLimiter (2 failures -> 429 + Retry-After).
	postChangePW := func(remoteAddr, curPW, newPW string) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(apiv1.ChangePasswordRequest{CurrentPassword: curPW, NewPassword: newPW})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/me/password", bytes.NewReader(raw))
		req.RemoteAddr = remoteAddr
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		routes.ServeHTTP(rec, req)
		return rec
	}
	for i := 0; i < 2; i++ {
		if rec := postChangePW("198.51.100.77:1111", "wrong-pw", "new-password-123"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("bad password attempt %d status = %d, want 401", i+1, rec.Code)
		}
	}
	recLimited := postChangePW("198.51.100.77:2222", "correct-password", "new-password-123")
	if recLimited.Code != http.StatusTooManyRequests || recLimited.Header().Get("Retry-After") == "" {
		t.Fatalf("3rd password attempt status=%d retry=%q, want 429 with Retry-After", recLimited.Code, recLimited.Header().Get("Retry-After"))
	}

	// 4. Internal DB errors from ChangeOwnPassword and UpdateOwnPreferences return 500 without leaking raw error text.
	repo.updateErr = errors.New("pq: secret internal db failure on users table")
	recDBErr := postChangePW("198.51.100.88:1111", "correct-password", "new-password-123")
	if recDBErr.Code != http.StatusInternalServerError {
		t.Fatalf("DB error on ChangeOwnPassword status = %d, want 500 (body=%s)", recDBErr.Code, recDBErr.Body.String())
	}
	if strings.Contains(recDBErr.Body.String(), "secret internal db") {
		t.Fatalf("ChangeOwnPassword leaked raw DB error: %s", recDBErr.Body.String())
	}
	repo.updateErr = nil

	repo.prefsErr = errors.New("pq: disk full on pg_wal")
	prefReq := httptest.NewRequest(http.MethodPatch, "/api/v1/auth/me/preferences", strings.NewReader(`{"ui_prefs":{"theme":"dark"}}`))
	prefReq.Header.Set("Authorization", "Bearer "+tok)
	prefReq.Header.Set("Content-Type", "application/json")
	prefRec := httptest.NewRecorder()
	routes.ServeHTTP(prefRec, prefReq)
	if prefRec.Code != http.StatusInternalServerError {
		t.Fatalf("DB error on UpdateOwnPreferences status = %d, want 500 (body=%s)", prefRec.Code, prefRec.Body.String())
	}
	if strings.Contains(prefRec.Body.String(), "pg_wal") {
		t.Fatalf("UpdateOwnPreferences leaked raw DB error: %s", prefRec.Body.String())
	}
	repo.prefsErr = nil

	// Validation error on UpdateOwnPreferences (>64 keys) still returns 400.
	manyKeys := make(map[string]any, 70)
	for i := 0; i < 70; i++ {
		manyKeys["k"+strconv.Itoa(i)] = i
	}
	manyRaw, _ := json.Marshal(map[string]any{"ui_prefs": manyKeys})
	badPrefReq := httptest.NewRequest(http.MethodPatch, "/api/v1/auth/me/preferences", bytes.NewReader(manyRaw))
	badPrefReq.Header.Set("Authorization", "Bearer "+tok)
	badPrefReq.Header.Set("Content-Type", "application/json")
	badPrefRec := httptest.NewRecorder()
	routes.ServeHTTP(badPrefRec, badPrefReq)
	if badPrefRec.Code != http.StatusBadRequest {
		t.Fatalf("excessive ui_prefs keys status = %d, want 400 (body=%s)", badPrefRec.Code, badPrefRec.Body.String())
	}
	_ = httpedge.SessionCookieName
}
