package providerext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
)

func makeTestManifestJSON(id, name string, kind ProviderKind, withSearch bool) []byte {
	var searchBlock string
	if withSearch {
		searchBlock = `,
  "search": {
    "method": "GET",
    "host": "api.example.org",
    "path_template": "/v1/search",
    "query_templates": {
      "q": "{{query}}"
    },
    "header_templates": {
      "Authorization": "Bearer {{secret:api_token}}"
    },
    "results_path": "items",
    "mapping": {
      "external_id": "id",
      "title": "title"
    }
  }`
	}
	return []byte(fmt.Sprintf(`{
  "version": "goby.provider.v1",
  "id": %q,
  "name": %q,
  "kind": %q,
  "allowed_hosts": ["api.example.org"],
  "rate_limit_per_second": 5.0,
  "secrets": ["api_token", "org_key"]%s,
  "detail": {
    "method": "GET",
    "host": "api.example.org",
    "path_template": "/v1/items/{{external_id}}",
    "mapping": {
      "external_id": "id",
      "title": "title"
    }
  }
}`, id, name, kind, searchBlock))
}

func TestRegistryLifecycleAndDeterministicOrdering(t *testing.T) {
	reg := NewRegistry()

	if items := reg.List(); items == nil || len(items) != 0 {
		t.Fatalf("empty registry List() = %#v, want non-nil empty slice", items)
	}
	if _, ok := reg.Get("missing"); ok {
		t.Fatal("Get(missing) unexpectedly succeeded")
	}
	if reg.Remove("missing") {
		t.Fatal("Remove(missing) = true, want false")
	}

	// Register out of alphabetical order.
	sZ, err := reg.Register(makeTestManifestJSON("zeta-ext", "Zeta", KindMetadata, true), map[string]string{
		"api_token": "tok-zeta",
	})
	if err != nil {
		t.Fatalf("Register(zeta-ext): %v", err)
	}
	if sZ.ID != "zeta-ext" || sZ.Name != "Zeta" || sZ.Version != ManifestVersion || sZ.Kind != KindMetadata {
		t.Fatalf("unexpected summary: %+v", sZ)
	}

	if _, err := reg.Register(makeTestManifestJSON("alpha-ext", "Alpha", KindImages, true), nil); err != nil {
		t.Fatalf("Register(alpha-ext): %v", err)
	}
	if _, err := reg.Register(makeTestManifestJSON("mid-ext", "Mid", KindSubtitles, false), nil); err != nil {
		t.Fatalf("Register(mid-ext): %v", err)
	}

	list := reg.List()
	if len(list) != 3 {
		t.Fatalf("len(List) = %d, want 3", len(list))
	}
	wantOrder := []string{"alpha-ext", "mid-ext", "zeta-ext"}
	for i, wantID := range wantOrder {
		if list[i].ID != wantID {
			t.Fatalf("List()[%d].ID = %q, want %q", i, list[i].ID, wantID)
		}
	}

	// Mutating returned summary slices must not affect registry state.
	list[2].AllowedHosts[0] = "evil.invalid"
	list[2].ConfiguredSecrets[0] = "tampered"
	again := reg.List()
	if again[2].AllowedHosts[0] != "api.example.org" || again[2].ConfiguredSecrets[0] != "api_token" {
		t.Fatalf("summary slices were not defensively cloned: %+v", again[2])
	}

	// Update existing extension in-place.
	updated, err := reg.Register(makeTestManifestJSON("zeta-ext", "Zeta Updated", KindMetadata, true), map[string]string{
		"api_token": "tok-zeta-2",
		"org_key":   "org-secret",
	})
	if err != nil {
		t.Fatalf("Register update(zeta-ext): %v", err)
	}
	if updated.Name != "Zeta Updated" {
		t.Fatalf("updated.Name = %q, want %q", updated.Name, "Zeta Updated")
	}
	if len(updated.ConfiguredSecrets) != 2 || updated.ConfiguredSecrets[0] != "api_token" || updated.ConfiguredSecrets[1] != "org_key" {
		t.Fatalf("updated.ConfiguredSecrets = %v, want [api_token org_key]", updated.ConfiguredSecrets)
	}

	eng, ok := reg.Get("zeta-ext")
	if !ok || eng == nil {
		t.Fatal("Get(zeta-ext) returned missing")
	}
	if eng.Manifest().Name != "Zeta Updated" {
		t.Fatalf("Get(zeta-ext).Manifest().Name = %q, want %q", eng.Manifest().Name, "Zeta Updated")
	}

	// Remove extension.
	if !reg.Remove("mid-ext") {
		t.Fatal("Remove(mid-ext) = false, want true")
	}
	if reg.Remove("mid-ext") {
		t.Fatal("second Remove(mid-ext) = true, want false")
	}
	if _, ok := reg.Get("mid-ext"); ok {
		t.Fatal("Get(mid-ext) still found after Remove")
	}
	if got := len(reg.List()); got != 2 {
		t.Fatalf("len(List) after Remove = %d, want 2", got)
	}
}

func TestRegistryCapacityLimit(t *testing.T) {
	reg := NewRegistry()

	for i := 0; i < MaxRegisteredExtensions; i++ {
		id := fmt.Sprintf("ext-%02d", i)
		if _, err := reg.Register(makeTestManifestJSON(id, "Ext "+id, KindMetadata, true), nil); err != nil {
			t.Fatalf("Register(%s) failed at count %d: %v", id, i, err)
		}
	}

	// 17th unique ID must fail with ErrRegistryFull.
	if _, err := reg.Register(makeTestManifestJSON("ext-overflow", "Overflow", KindMetadata, true), nil); !errors.Is(err, ErrRegistryFull) {
		t.Fatalf("Register(overflow) error = %v, want ErrRegistryFull", err)
	}

	// Updating an existing ID while at capacity must succeed in-place.
	if sum, err := reg.Register(makeTestManifestJSON("ext-00", "Ext Updated", KindMetadata, true), nil); err != nil {
		t.Fatalf("Register(update existing at cap) error = %v", err)
	} else if sum.Name != "Ext Updated" {
		t.Fatalf("sum.Name = %q, want %q", sum.Name, "Ext Updated")
	}
	if got := len(reg.List()); got != MaxRegisteredExtensions {
		t.Fatalf("len(List) = %d, want %d", got, MaxRegisteredExtensions)
	}

	// Removing one entry frees a slot.
	if !reg.Remove("ext-05") {
		t.Fatal("Remove(ext-05) = false, want true")
	}
	if _, err := reg.Register(makeTestManifestJSON("ext-new", "New After Remove", KindMetadata, true), nil); err != nil {
		t.Fatalf("Register(ext-new after remove) error = %v", err)
	}
	if got := len(reg.List()); got != MaxRegisteredExtensions {
		t.Fatalf("len(List) = %d, want %d", got, MaxRegisteredExtensions)
	}
}

func TestRegistrySummaryNeverLeaksSecretValues(t *testing.T) {
	reg := NewRegistry()

	const (
		secretVal1       = "super-secret-api-token-9f8e7d6c"
		secretVal2       = "another-confidential-org-key-1a2b3c"
		undeclaredKey    = "shadow_secret"
		undeclaredSecret = "undeclared-secret-value-xyz"
	)

	summary, err := reg.Register(makeTestManifestJSON("secret-check", "Secret Check", KindMetadata, true), map[string]string{
		"api_token":   secretVal1,
		"org_key":     "", // empty value must not be listed as configured
		undeclaredKey: undeclaredSecret,
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	if len(summary.ConfiguredSecrets) != 1 || summary.ConfiguredSecrets[0] != "api_token" {
		t.Fatalf("ConfiguredSecrets = %v, want [api_token]", summary.ConfiguredSecrets)
	}

	rawSummary, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("json.Marshal(summary): %v", err)
	}
	rawList, err := json.Marshal(reg.List())
	if err != nil {
		t.Fatalf("json.Marshal(List): %v", err)
	}

	for _, payload := range []string{string(rawSummary), string(rawList)} {
		for _, forbidden := range []string{secretVal1, secretVal2, undeclaredKey, undeclaredSecret} {
			if strings.Contains(payload, forbidden) {
				t.Fatalf("serialized summary leaked %q: %s", forbidden, payload)
			}
		}
	}
}

func TestRegistrySearchAllFilteringAndErrorIsolation(t *testing.T) {
	reg := NewRegistry()

	transportOK := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("Authorization") != "Bearer alpha-secret" {
			return jsonResponse(http.StatusUnauthorized, `{}`), nil
		}
		return jsonResponse(http.StatusOK, `{"items":[{"id":"101","title":"Alpha Hit"}]}`), nil
	})
	transportFail := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusTooManyRequests, `{}`), nil
	})
	transportImages := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, `{"items":[{"id":"img-1","title":"Poster"}]}`), nil
	})

	if _, err := reg.registerWithOptions(
		makeTestManifestJSON("meta-b-fail", "Meta Failing", KindMetadata, true),
		map[string]string{"api_token": "beta-secret"},
		engineOptions{transport: transportFail, slots: make(chan struct{}, 4)},
	); err != nil {
		t.Fatalf("register meta-b-fail: %v", err)
	}
	if _, err := reg.registerWithOptions(
		makeTestManifestJSON("meta-a-ok", "Meta OK", KindMetadata, true),
		map[string]string{"api_token": "alpha-secret"},
		engineOptions{transport: transportOK, slots: make(chan struct{}, 4)},
	); err != nil {
		t.Fatalf("register meta-a-ok: %v", err)
	}
	if _, err := reg.registerWithOptions(
		makeTestManifestJSON("meta-c-detail-only", "Meta Detail Only", KindMetadata, false),
		nil,
		engineOptions{transport: transportOK, slots: make(chan struct{}, 4)},
	); err != nil {
		t.Fatalf("register meta-c-detail-only: %v", err)
	}
	if _, err := reg.registerWithOptions(
		makeTestManifestJSON("img-a", "Image Ext", KindImages, true),
		map[string]string{"api_token": "img-secret"},
		engineOptions{transport: transportImages, slots: make(chan struct{}, 4)},
	); err != nil {
		t.Fatalf("register img-a: %v", err)
	}

	// Invalid input rejected immediately.
	if _, err := reg.SearchAll(context.Background(), KindMetadata, SearchRequest{Query: "   "}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("SearchAll empty query err = %v, want ErrInvalidInput", err)
	}

	// Canceled context rejected immediately.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := reg.SearchAll(canceledCtx, KindMetadata, SearchRequest{Query: "matrix"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("SearchAll canceled ctx err = %v, want context.Canceled", err)
	}

	// Search KindMetadata: should hit meta-a-ok and meta-b-fail in deterministic ID order,
	// skipping detail-only meta-c-detail-only and KindImages img-a.
	results, err := reg.SearchAll(context.Background(), KindMetadata, SearchRequest{Query: "matrix"})
	if err != nil {
		t.Fatalf("SearchAll(KindMetadata) error = %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("len(results) = %d, want 2: %+v", len(results), results)
	}
	if results[0].ExtensionID != "meta-a-ok" || results[0].Err != nil || len(results[0].Records) != 1 || results[0].Records[0].Title != "Alpha Hit" {
		t.Fatalf("unexpected results[0]: %+v", results[0])
	}
	if results[1].ExtensionID != "meta-b-fail" || !errors.Is(results[1].Err, ErrRateLimited) {
		t.Fatalf("unexpected results[1]: %+v (want ErrRateLimited)", results[1])
	}

	// Empty kind searches all searchable extensions across kinds.
	allResults, err := reg.SearchAll(context.Background(), "", SearchRequest{Query: "matrix"})
	if err != nil {
		t.Fatalf("SearchAll(all) error = %v", err)
	}
	if len(allResults) != 3 {
		t.Fatalf("len(allResults) = %d, want 3", len(allResults))
	}
	if allResults[0].ExtensionID != "img-a" || allResults[1].ExtensionID != "meta-a-ok" || allResults[2].ExtensionID != "meta-b-fail" {
		t.Fatalf("unexpected order in allResults: %+v", allResults)
	}
}

func TestRegistryConcurrentAccessRace(t *testing.T) {
	reg := NewRegistry()

	const workers = 8
	const iterations = 40

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				id := fmt.Sprintf("worker-%d-ext-%d", workerID%4, i%3)
				raw := makeTestManifestJSON(id, fmt.Sprintf("W%d-%d", workerID, i), KindMetadata, true)
				_, err := reg.Register(raw, map[string]string{
					"api_token": fmt.Sprintf("secret-%d-%d", workerID, i),
				})
				if err != nil && !errors.Is(err, ErrRegistryFull) {
					t.Errorf("Register(%s): unexpected error %v", id, err)
				}
				if eng, ok := reg.Get(id); ok && eng != nil {
					_ = eng.Manifest()
				}
				list := reg.List()
				for j := 1; j < len(list); j++ {
					if list[j-1].ID >= list[j].ID {
						t.Errorf("List() not strictly sorted: %q >= %q", list[j-1].ID, list[j].ID)
					}
				}
				if i%4 == 0 {
					reg.Remove(id)
				}
			}
		}(w)
	}
	wg.Wait()
}
