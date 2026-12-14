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

	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/platform/bus"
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
	idRepo := identity.NewMemoryRepository()
	evBus := bus.NewMemoryBus("test-node")
	defer evBus.Close()
	idSvc := identity.NewService(idRepo, evBus)
	jobQ := jobs.NewMemoryQueue()
	jobRunner := jobs.NewRunner(jobQ, evBus, jobs.RunnerConfig{NodeID: "test-node"})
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
	*identity.MemoryRepository
	hasAnyCalls atomic.Int32
	listCalls   atomic.Int32
}

func (r *noScanIdentityRepo) HasAnyUser(ctx context.Context) (bool, error) {
	r.hasAnyCalls.Add(1)
	return r.MemoryRepository.HasAnyUser(ctx)
}

func (r *noScanIdentityRepo) ListUsers(ctx context.Context) ([]identity.User, error) {
	r.listCalls.Add(1)
	return r.MemoryRepository.ListUsers(ctx)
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
	repo := &noScanIdentityRepo{MemoryRepository: identity.NewMemoryRepository()}
	evBus := bus.NewMemoryBus("test-node")
	defer evBus.Close()
	idSvc := identity.NewService(repo, evBus, identity.WithBcryptCost(4))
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
	idRepo := identity.NewMemoryRepository()
	evBus := bus.NewMemoryBus("test-node")
	defer evBus.Close()
	idSvc := identity.NewService(idRepo, evBus, identity.WithBcryptCost(4))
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
