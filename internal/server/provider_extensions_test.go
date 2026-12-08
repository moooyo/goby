package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/providerext"
)

func testProviderExtManifest(id, name, host string) string {
	return fmt.Sprintf(`{
  "version": "goby.provider.v1",
  "id": %q,
  "name": %q,
  "kind": "metadata",
  "allowed_hosts": [%q],
  "rate_limit_per_second": 2.0,
  "secrets": ["api_token", "client_secret"],
  "search": {
    "method": "GET",
    "host": %q,
    "path_template": "/v1/search",
    "query_templates": {
      "query": "{{query}}"
    },
    "header_templates": {
      "Authorization": "Bearer {{secret:api_token}}"
    },
    "results_path": "results",
    "mapping": {
      "external_id": "id",
      "title": "title"
    }
  }
}`, id, name, host, host)
}

func newTestProviderExtMux(reg *providerext.Registry, principal *identity.Principal, checkAdmin func(context.Context, identity.Principal) error) *http.ServeMux {
	mux := http.NewServeMux()
	h := newProviderExtensionHandlers(reg, checkAdmin)
	wrap := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if principal != nil {
				r = r.WithContext(context.WithValue(r.Context(), principalKey, *principal))
			}
			next(w, r)
		}
	}
	registerProviderExtensionMux(mux, wrap, h)
	return mux
}

func testAdminPrincipal() *identity.Principal {
	return &identity.Principal{
		User: identity.User{
			ID:              "admin-user-1",
			Name:            "Admin",
			IsAdministrator: true,
		},
		SessionID: "admin-session-1",
		Kind:      "admin",
	}
}

func decodeAPIErrorCode(t *testing.T, body []byte) string {
	t.Helper()
	var payload struct {
		Error struct {
			Code    string `json:"Code"`
			Message string `json:"Message"`
		} `json:"Error"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode api error %q: %v", string(body), err)
	}
	return payload.Error.Code
}

func TestProviderExtensionsValidateValidAndSSRFRejection(t *testing.T) {
	reg := providerext.NewRegistry()
	mux := newTestProviderExtMux(reg, testAdminPrincipal(), func(context.Context, identity.Principal) error {
		return nil
	})

	// 1. Valid raw manifest JSON.
	raw := testProviderExtManifest("bangumi-v0", "Bangumi", "api.bgm.tv")
	req := httptest.NewRequest(http.MethodPost, "/admin/v1/providers/extensions/validate", strings.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("validate raw status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
	}
	var validResp providerExtensionValidateResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &validResp); err != nil {
		t.Fatalf("unmarshal validate response: %v", err)
	}
	if !validResp.Valid || validResp.Summary.ID != "bangumi-v0" || validResp.Summary.Name != "Bangumi" {
		t.Fatalf("unexpected validate response: %+v", validResp)
	}
	// Dry-run validation must not register the extension.
	if len(reg.List()) != 0 {
		t.Fatalf("validate mutated registry: %+v", reg.List())
	}

	// 2. Valid {Manifest: ...} envelope.
	envelope := fmt.Sprintf(`{"Manifest": %s}`, raw)
	req = httptest.NewRequest(http.MethodPost, "/admin/v1/providers/extensions/validate", strings.NewReader(envelope))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("validate envelope status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}

	// 3. SSRF / private-host rejections.
	ssrfHosts := []string{
		"localhost",
		"127.0.0.1",
		"169.254.169.254",
		"metadata.google.internal",
		"nas.local",
		"service.corp",
	}
	for _, badHost := range ssrfHosts {
		payload := testProviderExtManifest("ssrf-ext", "Bad Host", badHost)
		req = httptest.NewRequest(http.MethodPost, "/admin/v1/providers/extensions/validate", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("host %q status = %d, want 400 (body=%s)", badHost, rec.Code, rec.Body.String())
		}
		if code := decodeAPIErrorCode(t, rec.Body.Bytes()); code != "invalid_manifest" {
			t.Fatalf("host %q error code = %q, want invalid_manifest", badHost, code)
		}
	}

	// 4. Oversized body (> 64 KiB) rejected with 413.
	oversized := `{"Manifest":{"padding":"` + strings.Repeat("a", maxProviderExtensionBodyBytes+64) + `"}}`
	req = httptest.NewRequest(http.MethodPost, "/admin/v1/providers/extensions/validate", strings.NewReader(oversized))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status = %d, want 413 (body=%s)", rec.Code, rec.Body.String())
	}

	// 5. Duplicate JSON keys rejected with 400.
	dupJSON := `{"Manifest":null,"Manifest":null}`
	req = httptest.NewRequest(http.MethodPost, "/admin/v1/providers/extensions/validate", strings.NewReader(dupJSON))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("duplicate JSON keys status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}

	// 6. Wrong Content-Type rejected with 415.
	req = httptest.NewRequest(http.MethodPost, "/admin/v1/providers/extensions/validate", strings.NewReader(raw))
	req.Header.Set("Content-Type", "text/plain")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("wrong content-type status = %d, want 415", rec.Code)
	}
}

func TestProviderExtensionsLifecycleAndSecretRedaction(t *testing.T) {
	reg := providerext.NewRegistry()
	mux := newTestProviderExtMux(reg, testAdminPrincipal(), func(context.Context, identity.Principal) error {
		return nil
	})

	// Initial list is empty with MaxExtensions == 16.
	req := httptest.NewRequest(http.MethodGet, "/admin/v1/providers/extensions", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("initial list status = %d, want 200", rec.Code)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("list Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
	}
	var listResp providerExtensionListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal initial list: %v", err)
	}
	if len(listResp.Items) != 0 || listResp.MaxExtensions != providerext.MaxRegisteredExtensions {
		t.Fatalf("initial list = %+v, want empty with MaxExtensions=16", listResp)
	}

	// Install extension with secret values.
	const (
		secretSentinel     = "goby-provider-secret-sentinel-do-not-echo"
		undeclaredSentinel = "goby-undeclared-secret-sentinel"
	)
	createBody := fmt.Sprintf(`{
		"Manifest": %s,
		"Secrets": {
			"api_token": %q,
			"client_secret": "",
			"extra_secret": %q
		}
	}`, testProviderExtManifest("tvdb-v4", "TheTVDB v4", "api4.thetvdb.com"), secretSentinel, undeclaredSentinel)

	req = httptest.NewRequest(http.MethodPost, "/admin/v1/providers/extensions", strings.NewReader(createBody))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("create Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
	}
	if strings.Contains(rec.Body.String(), secretSentinel) || strings.Contains(rec.Body.String(), undeclaredSentinel) {
		t.Fatalf("create response leaked secret value: %s", rec.Body.String())
	}
	var created providerext.ManifestSummary
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal created summary: %v", err)
	}
	if created.ID != "tvdb-v4" || len(created.ConfiguredSecrets) != 1 || created.ConfiguredSecrets[0] != "api_token" {
		t.Fatalf("unexpected created summary: %+v", created)
	}

	// List returns the registered extension without leaking secret values.
	req = httptest.NewRequest(http.MethodGet, "/admin/v1/providers/extensions", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d, want 200", rec.Code)
	}
	if strings.Contains(rec.Body.String(), secretSentinel) || strings.Contains(rec.Body.String(), undeclaredSentinel) {
		t.Fatalf("list response leaked secret value: %s", rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	if len(listResp.Items) != 1 || listResp.Items[0].ID != "tvdb-v4" {
		t.Fatalf("unexpected list items: %+v", listResp.Items)
	}

	// Delete registered extension -> 204 No Content.
	req = httptest.NewRequest(http.MethodDelete, "/admin/v1/providers/extensions/tvdb-v4", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d, want 204 (body=%s)", rec.Code, rec.Body.String())
	}

	// Second delete -> 404 not_found.
	req = httptest.NewRequest(http.MethodDelete, "/admin/v1/providers/extensions/tvdb-v4", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("second delete status = %d, want 404 (body=%s)", rec.Code, rec.Body.String())
	}
	if code := decodeAPIErrorCode(t, rec.Body.Bytes()); code != "not_found" {
		t.Fatalf("second delete error code = %q, want not_found", code)
	}
}

func TestProviderExtensionsCapacityCap(t *testing.T) {
	reg := providerext.NewRegistry()
	mux := newTestProviderExtMux(reg, testAdminPrincipal(), func(context.Context, identity.Principal) error {
		return nil
	})

	for i := 0; i < providerext.MaxRegisteredExtensions; i++ {
		id := fmt.Sprintf("cap-ext-%02d", i)
		body := fmt.Sprintf(`{"Manifest": %s}`, testProviderExtManifest(id, "Cap "+id, "api.example.org"))
		req := httptest.NewRequest(http.MethodPost, "/admin/v1/providers/extensions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create %s status = %d, want 201 (body=%s)", id, rec.Code, rec.Body.String())
		}
	}

	// 17th unique ID must fail with 409 Conflict.
	overflowBody := fmt.Sprintf(`{"Manifest": %s}`, testProviderExtManifest("cap-ext-overflow", "Overflow", "api.example.org"))
	req := httptest.NewRequest(http.MethodPost, "/admin/v1/providers/extensions", strings.NewReader(overflowBody))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("17th extension status = %d, want 409 (body=%s)", rec.Code, rec.Body.String())
	}
	if code := decodeAPIErrorCode(t, rec.Body.Bytes()); code != "extension_limit_reached" {
		t.Fatalf("17th extension error code = %q, want extension_limit_reached", code)
	}

	// Updating an existing ID at cap succeeds.
	updateBody := fmt.Sprintf(`{"Manifest": %s}`, testProviderExtManifest("cap-ext-00", "Updated At Cap", "api.example.org"))
	req = httptest.NewRequest(http.MethodPost, "/admin/v1/providers/extensions", strings.NewReader(updateBody))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("update existing at cap status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
}

func TestProviderExtensionsUnauthorizedAndRevalidation(t *testing.T) {
	reg := providerext.NewRegistry()

	// 1. Missing principal -> 401 across all endpoints with Cache-Control: no-store.
	unauthMux := newTestProviderExtMux(reg, nil, nil)
	endpoints := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/admin/v1/providers/extensions", ""},
		{http.MethodPost, "/admin/v1/providers/extensions/validate", testProviderExtManifest("x", "X", "api.example.org")},
		{http.MethodPost, "/admin/v1/providers/extensions", fmt.Sprintf(`{"Manifest":%s}`, testProviderExtManifest("x", "X", "api.example.org"))},
		{http.MethodDelete, "/admin/v1/providers/extensions/x", ""},
	}
	for _, ep := range endpoints {
		req := httptest.NewRequest(ep.method, ep.path, strings.NewReader(ep.body))
		if ep.body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		unauthMux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s unauthenticated status = %d, want 401 (body=%s)", ep.method, ep.path, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s unauthenticated Cache-Control = %q, want no-store", ep.method, ep.path, rec.Header().Get("Cache-Control"))
		}
		if code := decodeAPIErrorCode(t, rec.Body.Bytes()); code != "authentication_required" {
			t.Fatalf("%s %s unauthenticated code = %q, want authentication_required", ep.method, ep.path, code)
		}
	}

	// 2. Non-admin principal -> 403 administrator_required.
	nonAdmin := &identity.Principal{
		User: identity.User{
			ID:              "regular-user",
			Name:            "Viewer",
			IsAdministrator: false,
		},
	}
	nonAdminMux := newTestProviderExtMux(reg, nonAdmin, nil)
	req := httptest.NewRequest(http.MethodGet, "/admin/v1/providers/extensions", nil)
	rec := httptest.NewRecorder()
	nonAdminMux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin status = %d, want 403", rec.Code)
	}
	if code := decodeAPIErrorCode(t, rec.Body.Bytes()); code != "administrator_required" {
		t.Fatalf("non-admin error code = %q, want administrator_required", code)
	}

	// 3. Revoked admin detected by checkAdmin revalidation -> 401 invalid_credentials.
	revokedMux := newTestProviderExtMux(reg, testAdminPrincipal(), func(context.Context, identity.Principal) error {
		return identity.ErrUnauthorized
	})
	req = httptest.NewRequest(http.MethodGet, "/admin/v1/providers/extensions", nil)
	rec = httptest.NewRecorder()
	revokedMux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked admin status = %d, want 401", rec.Code)
	}
	if code := decodeAPIErrorCode(t, rec.Body.Bytes()); code != "invalid_credentials" {
		t.Fatalf("revoked admin error code = %q, want invalid_credentials", code)
	}

	// 4. Client-session-forbidden admin -> 403 administrator_required.
	forbiddenMux := newTestProviderExtMux(reg, testAdminPrincipal(), func(context.Context, identity.Principal) error {
		return identity.ErrClientSessionForbidden
	})
	req = httptest.NewRequest(http.MethodDelete, "/admin/v1/providers/extensions/test-id", nil)
	rec = httptest.NewRecorder()
	forbiddenMux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("forbidden session status = %d, want 403", rec.Code)
	}
}

func TestProviderExtensionsConcurrentHTTPRace(t *testing.T) {
	reg := providerext.NewRegistry()
	mux := newTestProviderExtMux(reg, testAdminPrincipal(), func(context.Context, identity.Principal) error {
		return nil
	})

	var wg sync.WaitGroup
	for worker := 0; worker < 6; worker++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				id := fmt.Sprintf("race-%d-%d", w%3, i%3)
				manifest := testProviderExtManifest(id, "Race "+id, "api.example.org")

				// Validate
				vReq := httptest.NewRequest(http.MethodPost, "/admin/v1/providers/extensions/validate", bytes.NewBufferString(manifest))
				vReq.Header.Set("Content-Type", "application/json")
				vRec := httptest.NewRecorder()
				mux.ServeHTTP(vRec, vReq)
				if vRec.Code != http.StatusOK {
					t.Errorf("validate status = %d, want 200", vRec.Code)
				}

				// Create/update
				cBody := fmt.Sprintf(`{"Manifest":%s,"Secrets":{"api_token":"tok-%d-%d"}}`, manifest, w, i)
				cReq := httptest.NewRequest(http.MethodPost, "/admin/v1/providers/extensions", strings.NewReader(cBody))
				cReq.Header.Set("Content-Type", "application/json")
				cRec := httptest.NewRecorder()
				mux.ServeHTTP(cRec, cReq)
				if cRec.Code != http.StatusCreated && cRec.Code != http.StatusConflict {
					t.Errorf("create status = %d, want 201 or 409", cRec.Code)
				}

				// List
				lReq := httptest.NewRequest(http.MethodGet, "/admin/v1/providers/extensions", nil)
				lRec := httptest.NewRecorder()
				mux.ServeHTTP(lRec, lReq)
				if lRec.Code != http.StatusOK {
					t.Errorf("list status = %d, want 200", lRec.Code)
				}

				// Delete
				if i%3 == 0 {
					dReq := httptest.NewRequest(http.MethodDelete, "/admin/v1/providers/extensions/"+id, nil)
					dRec := httptest.NewRecorder()
					mux.ServeHTTP(dRec, dReq)
					if dRec.Code != http.StatusNoContent && dRec.Code != http.StatusNotFound {
						t.Errorf("delete status = %d, want 204 or 404", dRec.Code)
					}
				}
			}
		}(worker)
	}
	wg.Wait()
}
