package adminapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/moooyo/goby/internal/api/httpedge"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
)

type memLibraryAdmin struct {
	mu     sync.Mutex
	nextID int64
	libs   []LibrarySummary
}

func (m *memLibraryAdmin) ListLibraries(_ context.Context) ([]LibrarySummary, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]LibrarySummary, len(m.libs))
	copy(out, m.libs)
	return out, nil
}

func (m *memLibraryAdmin) CreateLibrary(_ context.Context, input CreateLibraryInput) (LibrarySummary, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, existing := range m.libs {
		if existing.Name == input.Name {
			return LibrarySummary{}, ErrLibraryConflict
		}
	}
	m.nextID++
	lib := LibrarySummary{
		ID:                    m.nextID,
		Name:                  input.Name,
		Kind:                  input.Kind,
		StorageURI:            input.StorageURI,
		DefaultOrderingScheme: "aired",
		AutoPosterEnabled:     input.AutoPosterEnabled && input.Kind != "music",
		AutoPreviewEnabled:    input.AutoPreviewEnabled && input.Kind != "music",
	}
	m.libs = append(m.libs, lib)
	return lib, nil
}

func (m *memLibraryAdmin) UpdateLibrary(_ context.Context, libraryID int64, input UpdateLibraryInput) (LibrarySummary, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	idx := -1
	for i := range m.libs {
		if m.libs[i].ID == libraryID {
			idx = i
		} else if input.Name != nil && m.libs[i].Name == *input.Name {
			return LibrarySummary{}, ErrLibraryConflict
		}
	}
	if idx < 0 {
		return LibrarySummary{}, ErrLibraryNotFound
	}
	if input.Name != nil {
		m.libs[idx].Name = *input.Name
	}
	if input.DefaultOrderingScheme != nil {
		m.libs[idx].DefaultOrderingScheme = *input.DefaultOrderingScheme
	}
	if m.libs[idx].Kind != "music" {
		if input.AutoPosterEnabled != nil {
			m.libs[idx].AutoPosterEnabled = *input.AutoPosterEnabled
		}
		if input.AutoPreviewEnabled != nil {
			m.libs[idx].AutoPreviewEnabled = *input.AutoPreviewEnabled
		}
	}
	return m.libs[idx], nil
}

func (m *memLibraryAdmin) DeleteLibrary(_ context.Context, libraryID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.libs {
		if m.libs[i].ID == libraryID {
			m.libs = append(m.libs[:i], m.libs[i+1:]...)
			return nil
		}
	}
	return ErrLibraryNotFound
}

func TestFirstRunSetupConcurrencyAndLibraries(t *testing.T) {
	pool := pgtest.Open(t)
	pgtest.SeedLibrary(t, pool, 1, "Movies", "movie", "/media")
	idRepo := identity.NewPGRepository(pool)
	idSvc := identity.NewService(idRepo)
	t.Cleanup(func() { _ = idSvc.Close() })
	jobQ := jobs.NewPGQueue(pool)
	jobRunner := jobs.NewRunner(jobQ, jobs.RunnerConfig{NodeID: "test-node"})
	libAdmin := &memLibraryAdmin{}

	h := NewHandler(Config{
		NodeID:    "test-node",
		Identity:  idSvc,
		Jobs:      jobRunner,
		Libraries: libAdmin,
	})
	srv := httptest.NewServer(h.Routes())
	defer srv.Close()

	// 1. Fresh server reports initialized=false.
	resp, err := http.Get(srv.URL + "/admin/v1/setup/status")
	if err != nil {
		t.Fatalf("GET setup/status: %v", err)
	}
	var st SetupStatusResponse
	_ = json.NewDecoder(resp.Body).Decode(&st)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || st.Initialized {
		t.Fatalf("expected initialized=false, got status=%d %+v", resp.StatusCode, st)
	}

	// 2. Race 6 concurrent setup initializations — exactly ONE must succeed (201)
	// and the remaining 5 must return 409 Conflict.
	var okCount, conflictCount atomic.Int32
	var token string
	var tokMu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			payload, _ := json.Marshal(InitializeSetupRequest{
				Username:    "admin",
				Password:    "super-secret-pass",
				LibraryName: "Movies",
				LibraryKind: "movie",
				LibraryPath: "/media",
			})
			r, err := http.Post(srv.URL+"/admin/v1/setup/initialize", "application/json", bytes.NewReader(payload))
			if err != nil {
				t.Errorf("POST initialize: %v", err)
				return
			}
			defer r.Body.Close()
			switch r.StatusCode {
			case http.StatusCreated:
				okCount.Add(1)
				var out InitializeSetupResponse
				_ = json.NewDecoder(r.Body).Decode(&out)
				if out.AccessToken == "" || out.Library == nil || out.Library.ID != 1 || out.ScanJobID <= 0 {
					t.Errorf("unexpected init response: %+v", out)
				}
				tokMu.Lock()
				token = out.AccessToken
				tokMu.Unlock()
			case http.StatusConflict:
				conflictCount.Add(1)
			default:
				t.Errorf("unexpected status %d", r.StatusCode)
			}
		}()
	}
	wg.Wait()
	if okCount.Load() != 1 || conflictCount.Load() != 5 {
		t.Fatalf("expected 1x201 + 5x409, got ok=%d conflict=%d", okCount.Load(), conflictCount.Load())
	}

	// 3. Setup status now reports initialized=true.
	resp2, err := http.Get(srv.URL + "/admin/v1/setup/status")
	if err != nil {
		t.Fatalf("GET setup/status after init: %v", err)
	}
	var st2 SetupStatusResponse
	_ = json.NewDecoder(resp2.Body).Decode(&st2)
	resp2.Body.Close()
	if !st2.Initialized {
		t.Fatal("expected initialized=true after setup")
	}

	// 4. Returned admin token can list and create libraries immediately.
	reqList, _ := http.NewRequest(http.MethodGet, srv.URL+"/admin/v1/libraries", nil)
	reqList.Header.Set("Authorization", "Bearer "+token)
	lr, err := http.DefaultClient.Do(reqList)
	if err != nil || lr.StatusCode != http.StatusOK {
		t.Fatalf("GET libraries: resp=%v err=%v", lr, err)
	}
	var libsResp LibrariesResponse
	_ = json.NewDecoder(lr.Body).Decode(&libsResp)
	lr.Body.Close()
	if libsResp.Total != 1 || libsResp.Libraries[0].Name != "Movies" {
		t.Fatalf("unexpected libraries: %+v", libsResp)
	}

	bodyTV, _ := json.Marshal(CreateLibraryInput{Name: "TV Shows", Kind: "tv", StorageURI: "/media/tv"})
	reqCreate, _ := http.NewRequest(http.MethodPost, srv.URL+"/admin/v1/libraries", bytes.NewReader(bodyTV))
	reqCreate.Header.Set("Authorization", "Bearer "+token)
	reqCreate.Header.Set("Content-Type", "application/json")
	cr, err := http.DefaultClient.Do(reqCreate)
	if err != nil || cr.StatusCode != http.StatusCreated {
		t.Fatalf("POST libraries: resp=%v err=%v", cr, err)
	}
	cr.Body.Close()
}

type noScanIdentityRepo struct {
	*identity.PGRepository
	hasAnyCalls atomic.Int32
	listCalls   atomic.Int32
}

func (r *noScanIdentityRepo) HasAnyUser(ctx context.Context) (bool, error) {
	r.hasAnyCalls.Add(1)
	return r.PGRepository.HasAnyUser(ctx)
}

func (r *noScanIdentityRepo) ListUsers(ctx context.Context) ([]identity.User, error) {
	r.listCalls.Add(1)
	return r.PGRepository.ListUsers(ctx)
}

type errLibraryAdmin struct {
	memLibraryAdmin
	createErr error
}

func (e *errLibraryAdmin) CreateLibrary(ctx context.Context, input CreateLibraryInput) (LibrarySummary, error) {
	if e.createErr != nil {
		return LibrarySummary{}, e.createErr
	}
	return e.memLibraryAdmin.CreateLibrary(ctx, input)
}

func TestHealthzReadinessCheck(t *testing.T) {
	// Default (nil HealthChecker) returns 200 OK.
	hNil := NewHandler(Config{NodeID: "node-nil"})
	rec := httptest.NewRecorder()
	hNil.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("nil checker /healthz status = %d, want 200", rec.Code)
	}

	// Healthy checker returns 200 OK.
	var fail atomic.Bool
	h := NewHandler(Config{
		NodeID: "node-ha",
		HealthChecker: func(ctx context.Context) error {
			if _, hasDeadline := ctx.Deadline(); !hasDeadline {
				return errors.New("missing deadline on health check context")
			}
			if fail.Load() {
				return errors.New("pg: connection refused")
			}
			return nil
		},
	})
	rec = httptest.NewRecorder()
	h.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("healthy /healthz status = %d, want 200", rec.Code)
	}

	// Failing checker returns 503 Service Unavailable without leaking raw DB error.
	fail.Store(true)
	rec = httptest.NewRecorder()
	h.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unhealthy /healthz status = %d, want 503", rec.Code)
	}
	var out HealthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode /healthz: %v", err)
	}
	if out.Status != "unavailable" || out.NodeID != "node-ha" {
		t.Fatalf("unexpected unhealthy response: %+v", out)
	}
	if strings.Contains(rec.Body.String(), "connection refused") {
		t.Fatalf("/healthz leaked internal error: %s", rec.Body.String())
	}
}

func TestSetupStatusUsesFastExistenceCheck(t *testing.T) {
	repo := &noScanIdentityRepo{PGRepository: identity.NewPGRepository(pgtest.Open(t))}
	idSvc := identity.NewService(repo, identity.WithBcryptCost(4))
	defer idSvc.Close()

	h := NewHandler(Config{NodeID: "test-node", Identity: idSvc})
	routes := h.Routes()

	rec := httptest.NewRecorder()
	routes.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/v1/setup/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("setup/status before user status = %d", rec.Code)
	}
	var st SetupStatusResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &st)
	if st.Initialized {
		t.Fatal("expected initialized=false before any user exists")
	}

	if _, err := idSvc.CreateUser(context.Background(), identity.CreateUserInput{
		Username: "admin",
		Password: "long-enough-password",
		Role:     identity.RoleAdmin,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	rec = httptest.NewRecorder()
	routes.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/v1/setup/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("setup/status after user status = %d", rec.Code)
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &st)
	if !st.Initialized {
		t.Fatal("expected initialized=true after user exists")
	}
	if err := ApplyEnvBootstrap(t.Context(), EnvBootstrapConfig{Identity: idSvc, AdminUser: "already-initialized", AdminPassword: "unused-value"}); err != nil {
		t.Fatal(err)
	}
	if repo.hasAnyCalls.Load() != 3 {
		t.Fatalf("HasAnyUser calls = %d, want 3", repo.hasAnyCalls.Load())
	}
	if repo.listCalls.Load() != 0 {
		t.Fatalf("setup/status must not full-scan ListUsers, got %d calls", repo.listCalls.Load())
	}
}

func TestResetPasswordEnforcesMinLengthAndCreateLibraryErrorMapping(t *testing.T) {
	idRepo := identity.NewPGRepository(pgtest.Open(t))
	idSvc := identity.NewService(idRepo, identity.WithBcryptCost(4))
	defer idSvc.Close()

	ctx := context.Background()
	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "admin",
		Password: "admin-password-1",
		Role:     identity.RoleAdmin,
	}); err != nil {
		t.Fatalf("CreateUser admin: %v", err)
	}
	alice, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "alice",
		Password: "alice-password-1",
		Role:     identity.RoleUser,
	})
	if err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	adminTok, _, err := idSvc.Authenticate(ctx, "admin", "admin-password-1", "test", "dev", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("Authenticate admin: %v", err)
	}

	libAdmin := &errLibraryAdmin{}
	h := NewHandler(Config{
		NodeID:       "test-node",
		MetricsToken: "scrape-secret",
		Identity:     idSvc,
		Libraries:    libAdmin,
	})
	routes := h.Routes()

	doPost := func(path string, body any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+adminTok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		routes.ServeHTTP(rec, req)
		return rec
	}

	// Short passwords (< 8 chars) must be rejected with 400.
	for _, shortPW := range []string{"", "a", "1234567"} {
		rec := doPost("/admin/v1/users/"+strings.TrimSpace("2")+"/password", ResetPasswordRequest{Password: shortPW})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("password %q status = %d, want 400 (body=%s)", shortPW, rec.Code, rec.Body.String())
		}
	}
	// 8-char password succeeds with 204.
	if rec := doPost("/admin/v1/users/"+strings.TrimSpace("2")+"/password", ResetPasswordRequest{Password: "12345678"}); rec.Code != http.StatusNoContent {
		t.Fatalf("8-char password status = %d, want 204 (body=%s)", rec.Code, rec.Body.String())
	}
	_ = alice

	// CreateLibrary error mapping: duplicate -> 409, invalid URI -> 400, DB outage -> sanitized 500.
	if rec := doPost("/admin/v1/libraries", CreateLibraryInput{Name: "Movies", Kind: "movie", StorageURI: "/media/movies"}); rec.Code != http.StatusCreated {
		t.Fatalf("first create library status = %d, want 201", rec.Code)
	}
	if rec := doPost("/admin/v1/libraries", CreateLibraryInput{Name: "Movies", Kind: "movie", StorageURI: "/media/movies2"}); rec.Code != http.StatusConflict {
		t.Fatalf("duplicate library status = %d, want 409 (body=%s)", rec.Code, rec.Body.String())
	}

	libAdmin.createErr = ErrInvalidStorageURI
	if rec := doPost("/admin/v1/libraries", CreateLibraryInput{Name: "BadPath", Kind: "movie", StorageURI: "/etc/passwd"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid storage URI status = %d, want 400", rec.Code)
	}

	libAdmin.createErr = errors.New("pg: dial tcp 10.0.0.99:5432: connection refused")
	rec := doPost("/admin/v1/libraries", CreateLibraryInput{Name: "Outage", Kind: "movie", StorageURI: "/media/outage"})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("DB outage create library status = %d, want 500 (body=%s)", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "10.0.0.99") || strings.Contains(rec.Body.String(), "connection refused") {
		t.Fatalf("create library leaked internal DB error: %s", rec.Body.String())
	}

	// Metrics endpoint uses runtime/metrics (no STW runtime.ReadMemStats) and exports runtime memory stats.
	mReq := httptest.NewRequest(http.MethodGet, "/admin/v1/metrics", nil)
	mReq.Header.Set("Authorization", "Bearer scrape-secret")
	mRec := httptest.NewRecorder()
	routes.ServeHTTP(mRec, mReq)
	if mRec.Code != http.StatusOK {
		t.Fatalf("/admin/v1/metrics status = %d, want 200", mRec.Code)
	}
	mBody := mRec.Body.String()
	for _, want := range []string{
		"goby_go_goroutines ",
		"goby_go_heap_alloc_bytes ",
		"goby_go_memory_total_bytes ",
		"goby_go_gc_cycles_total ",
	} {
		if !strings.Contains(mBody, want) {
			t.Fatalf("/admin/v1/metrics missing %q:\n%s", want, mBody)
		}
	}
	opsSrc, err := os.ReadFile("ops.go")
	if err != nil {
		t.Fatalf("read ops.go: %v", err)
	}
	if strings.Contains(string(opsSrc), "ReadMemStats") {
		t.Fatal("ops.go must use runtime/metrics instead of STW runtime.ReadMemStats")
	}
}

type memAdminIdentityRepo struct {
	identity.Repository
	mu         sync.Mutex
	nextUserID int64
	nextSessID int64
	users      map[int64]identity.User
	sessions   map[string]identity.Session
	createErr  error
	policyErr  error
}

func newMemAdminIdentityRepo() *memAdminIdentityRepo {
	return &memAdminIdentityRepo{
		users:    make(map[int64]identity.User),
		sessions: make(map[string]identity.Session),
	}
}

func (r *memAdminIdentityRepo) ListUsers(_ context.Context) ([]identity.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]identity.User, 0, len(r.users))
	for _, u := range r.users {
		out = append(out, u.Clone())
	}
	return out, nil
}

func (r *memAdminIdentityRepo) CreateUser(_ context.Context, u identity.User) (identity.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.createErr != nil {
		return identity.User{}, r.createErr
	}
	r.nextUserID++
	u.ID = r.nextUserID
	r.users[u.ID] = u.Clone()
	return u.Clone(), nil
}

func (r *memAdminIdentityRepo) GetUser(_ context.Context, id int64) (identity.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.users[id]
	if !ok {
		return identity.User{}, identity.ErrNotFound
	}
	return u.Clone(), nil
}

func (r *memAdminIdentityRepo) GetUserByUsername(_ context.Context, username string) (identity.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, u := range r.users {
		if u.Username == username {
			return u.Clone(), nil
		}
	}
	return identity.User{}, identity.ErrNotFound
}

func (r *memAdminIdentityRepo) UpdateUserPolicy(_ context.Context, userID int64, _ identity.PolicyUpdate, _ time.Time) (identity.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.policyErr != nil {
		return identity.User{}, r.policyErr
	}
	u, ok := r.users[userID]
	if !ok {
		return identity.User{}, identity.ErrNotFound
	}
	return u.Clone(), nil
}

func (r *memAdminIdentityRepo) CreateSession(_ context.Context, s identity.Session, tokenHash []byte) (identity.Session, error) {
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

func (r *memAdminIdentityRepo) GetSessionByTokenHash(_ context.Context, tokenHash []byte) (identity.Session, identity.User, error) {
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

func (r *memAdminIdentityRepo) TouchSession(_ context.Context, _ int64, _ time.Time) error { return nil }

func TestPprofStrictAdminBearerAuthSecondsCapMetricsCacheControlAndUserErrorSanitization(t *testing.T) {
	ctx := context.Background()
	repo := newMemAdminIdentityRepo()
	idSvc := identity.NewService(repo, identity.WithBcryptCost(bcrypt.MinCost))
	defer idSvc.Close()

	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{Username: "admin", Password: "password123", Role: identity.RoleAdmin}); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	viewer, err := idSvc.CreateUser(ctx, identity.CreateUserInput{Username: "viewer", Password: "password123", Role: identity.RoleUser})
	if err != nil {
		t.Fatalf("create viewer: %v", err)
	}
	adminTok, _, err := idSvc.Authenticate(ctx, "admin", "password123", "test", "a", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("auth admin: %v", err)
	}
	viewerTok, _, err := idSvc.Authenticate(ctx, "viewer", "password123", "test", "v", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("auth viewer: %v", err)
	}

	routes := NewHandler(Config{
		NodeID:       "pprof-node",
		MetricsToken: "scrape-metrics-secret",
		Identity:     idSvc,
	}).Routes()

	// 1. Metrics endpoint sets Cache-Control: private, no-store and still accepts MetricsToken.
	mReq := httptest.NewRequest(http.MethodGet, "/admin/v1/metrics", nil)
	mReq.Header.Set("Authorization", "Bearer scrape-metrics-secret")
	mRec := httptest.NewRecorder()
	routes.ServeHTTP(mRec, mReq)
	if mRec.Code != http.StatusOK || mRec.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("metrics status=%d cc=%q, want 200 private, no-store", mRec.Code, mRec.Header().Get("Cache-Control"))
	}

	// 2. pprof rejects unauthenticated (401), MetricsToken (401), non-admin Bearer (403), and cookie-only admin (403).
	recUnauth := httptest.NewRecorder()
	routes.ServeHTTP(recUnauth, httptest.NewRequest(http.MethodGet, "/admin/v1/debug/pprof/", nil))
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("pprof unauth status = %d, want 401", recUnauth.Code)
	}

	reqMetrics := httptest.NewRequest(http.MethodGet, "/admin/v1/debug/pprof/", nil)
	reqMetrics.Header.Set("Authorization", "Bearer scrape-metrics-secret")
	recMetrics := httptest.NewRecorder()
	routes.ServeHTTP(recMetrics, reqMetrics)
	if recMetrics.Code != http.StatusUnauthorized {
		t.Fatalf("pprof with MetricsToken status = %d, want 401", recMetrics.Code)
	}

	reqViewer := httptest.NewRequest(http.MethodGet, "/admin/v1/debug/pprof/", nil)
	reqViewer.Header.Set("Authorization", "Bearer "+viewerTok)
	recViewer := httptest.NewRecorder()
	routes.ServeHTTP(recViewer, reqViewer)
	if recViewer.Code != http.StatusForbidden {
		t.Fatalf("pprof with non-admin Bearer status = %d, want 403", recViewer.Code)
	}

	reqCookie := httptest.NewRequest(http.MethodGet, "/admin/v1/debug/pprof/", nil)
	reqCookie.AddCookie(&http.Cookie{Name: httpedge.SessionCookieName, Value: adminTok})
	recCookie := httptest.NewRecorder()
	routes.ServeHTTP(recCookie, reqCookie)
	if recCookie.Code != http.StatusForbidden {
		t.Fatalf("pprof with admin cookie status = %d, want 403", recCookie.Code)
	}

	// 3. Admin Bearer succeeds on pprof and enforces seconds <= 60 cap.
	reqAdmin := httptest.NewRequest(http.MethodGet, "/admin/v1/debug/pprof/", nil)
	reqAdmin.Header.Set("Authorization", "Bearer "+adminTok)
	recAdmin := httptest.NewRecorder()
	routes.ServeHTTP(recAdmin, reqAdmin)
	if recAdmin.Code != http.StatusOK || recAdmin.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("pprof admin Bearer status=%d cc=%q, want 200 private, no-store", recAdmin.Code, recAdmin.Header().Get("Cache-Control"))
	}

	for _, badPath := range []string{
		"/admin/v1/debug/pprof/profile?seconds=61",
		"/admin/v1/debug/pprof/profile?seconds=-1",
		"/admin/v1/debug/pprof/profile?seconds=notanumber",
		"/admin/v1/debug/pprof/trace?seconds=60.5",
		"/admin/v1/debug/pprof/trace?seconds=NaN",
		"/admin/v1/debug/pprof/heap?seconds=120",
	} {
		req := httptest.NewRequest(http.MethodGet, badPath, nil)
		req.Header.Set("Authorization", "Bearer "+adminTok)
		rec := httptest.NewRecorder()
		routes.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("GET %s status = %d, want 400 (body=%s)", badPath, rec.Code, rec.Body.String())
		}
	}

	reqPostProfile := httptest.NewRequest(http.MethodPost, "/admin/v1/debug/pprof/profile", strings.NewReader("seconds=999"))
	reqPostProfile.Header.Set("Authorization", "Bearer "+adminTok)
	reqPostProfile.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recPostProfile := httptest.NewRecorder()
	routes.ServeHTTP(recPostProfile, reqPostProfile)
	if recPostProfile.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /debug/pprof/profile status = %d, want 405", recPostProfile.Code)
	}

	// 4. CreateUser and UpdateUserPolicy return 400 for validation errors and sanitized 500 for DB errors.
	doAdmin := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+adminTok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		routes.ServeHTTP(rec, req)
		return rec
	}

	if rec := doAdmin(http.MethodPost, "/admin/v1/users", `{"username":"bad","password":"password123","role":"superuser"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid role create status = %d, want 400", rec.Code)
	}
	repo.createErr = errors.New("pq: internal replica failure at 10.0.0.9")
	recCreateDB := doAdmin(http.MethodPost, "/admin/v1/users", `{"username":"charlie","password":"password123"}`)
	if recCreateDB.Code != http.StatusInternalServerError || strings.Contains(recCreateDB.Body.String(), "10.0.0.9") {
		t.Fatalf("create user DB error status=%d body=%s, want sanitized 500", recCreateDB.Code, recCreateDB.Body.String())
	}
	repo.createErr = nil

	policyPath := "/admin/v1/users/" + strings.TrimSpace("2") + "/policy"
	_ = viewer
	if rec := doAdmin(http.MethodPatch, policyPath, `{"max_active_sessions":-3}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("negative max_active_sessions policy status = %d, want 400", rec.Code)
	}
	repo.policyErr = errors.New("pq: constraint secret_col error")
	recPolicyDB := doAdmin(http.MethodPatch, policyPath, `{"max_active_sessions":2}`)
	if recPolicyDB.Code != http.StatusInternalServerError || strings.Contains(recPolicyDB.Body.String(), "secret_col") {
		t.Fatalf("update policy DB error status=%d body=%s, want sanitized 500", recPolicyDB.Code, recPolicyDB.Body.String())
	}
}

func TestSetupInitializeRollsBackLibraryOnCreateUserFailure(t *testing.T) {
	repo := newMemAdminIdentityRepo()
	repo.createErr = errors.New("simulated create user DB failure")
	idSvc := identity.NewService(repo, identity.WithBcryptCost(bcrypt.MinCost))
	defer idSvc.Close()

	libAdmin := &memLibraryAdmin{}
	routes := NewHandler(Config{
		NodeID:    "setup-rollback-node",
		Identity:  idSvc,
		Libraries: libAdmin,
	}).Routes()

	payload, _ := json.Marshal(InitializeSetupRequest{
		Username:    "admin",
		Password:    "super-secret-pass",
		LibraryName: "Movies",
		LibraryKind: "movie",
		LibraryPath: "/media/movies",
	})
	req := httptest.NewRequest(http.MethodPost, "/admin/v1/setup/initialize", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	routes.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("setup initialize status = %d, want 500 (body=%s)", rec.Code, rec.Body.String())
	}
	libs, err := libAdmin.ListLibraries(context.Background())
	if err != nil {
		t.Fatalf("ListLibraries: %v", err)
	}
	if len(libs) != 0 {
		t.Fatalf("expected failed setup to roll back library, found %+v", libs)
	}
}

func TestV13AdminMetricsActiveStreamsByTier(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 25, 20, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	psSvc := playstate.NewService(nil, playstate.Config{NodeID: "metrics-node", ActiveTTL: 90 * time.Second, Now: nowFn})
	if _, err := psSvc.AdmitPlayback(ctx, playstate.AdmitPlaybackRequest{AuthSessionID: 1, UserID: 7, ItemID: 101, Tier: "direct_play", Now: now}); err != nil {
		t.Fatalf("AdmitPlayback #1: %v", err)
	}
	if _, err := psSvc.AdmitPlayback(ctx, playstate.AdmitPlaybackRequest{AuthSessionID: 2, UserID: 8, ItemID: 102, Tier: "transcode", Now: now}); err != nil {
		t.Fatalf("AdmitPlayback #2: %v", err)
	}

	routes := NewHandler(Config{
		NodeID:       "metrics-node",
		MetricsToken: "scrape-token",
		Playstate:    psSvc,
		Now:          nowFn,
	}).Routes()

	req := httptest.NewRequest(http.MethodGet, "/admin/v1/metrics", nil)
	req.Header.Set("Authorization", "Bearer scrape-token")
	rec := httptest.NewRecorder()
	routes.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"goby_playback_active_streams 2",
		`goby_playback_active_streams_by_tier{tier="direct_play"} 1`,
		`goby_playback_active_streams_by_tier{tier="transcode"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics output missing %q:\n%s", want, body)
		}
	}
}
