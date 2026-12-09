package adminapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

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
			return LibrarySummary{}, errors.New("library already exists")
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
