package apiv1_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	apiv1 "github.com/moooyo/goby/internal/api/v1"
	"github.com/moooyo/goby/internal/core/identity"
)

func TestPG17NativeStagePreviewsRespectAccessAndSignedSource(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()
	const route = "/api/v1/items/101/stage-previews"
	if res := doJSON(t, env.mux, http.MethodGet, route, "", nil); res.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status=%d", res.Code)
	}
	login, principal, err := env.idSvc.Authenticate(ctx, "alice", "secret123", "theme-fixture", "fixture-device", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if res := doJSON(t, env.mux, http.MethodGet, "/api/v1/items/301/stage-previews", login, nil); res.Code != http.StatusForbidden {
		t.Fatalf("blocked library status=%d body=%s", res.Code, res.Body.String())
	}
	res := doJSON(t, env.mux, http.MethodGet, route, login, nil)
	var response apiv1.StagePreviewResponse
	if res.Code != http.StatusOK || res.Header().Get("Cache-Control") != "private, no-store" || json.Unmarshal(res.Body.Bytes(), &response) != nil {
		t.Fatalf("preview status=%d body=%s", res.Code, res.Body.String())
	}
	if len(response.Sources) != 3 || response.Sources[0].Kind != "theme" || !response.Sources[0].Sound || response.Sources[1].MIME != "audio/mpeg" || response.Sources[2].Kind != "trailer" {
		t.Fatalf("unexpected preview source kinds or types")
	}
	request := func(target string, rangeHeader string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, target, nil)
		if rangeHeader != "" {
			req.Header.Set("Range", rangeHeader)
		}
		w := httptest.NewRecorder()
		env.mux.ServeHTTP(w, req)
		return w
	}
	original := response.Sources[0].URL
	rr := request(original, "bytes=0-4")
	if rr.Code != http.StatusPartialContent || rr.Body.String() != "theme" || rr.Header().Get("Content-Type") != "video/mp4" || rr.Header().Get("Cache-Control") != "private, max-age=31536000, immutable" || rr.Header().Get("ETag") == "" {
		t.Fatalf("signed video status=%d cache=%q etag=%q body=%s", rr.Code, rr.Header().Get("Cache-Control"), rr.Header().Get("ETag"), rr.Body.String())
	}
	req304 := httptest.NewRequest(http.MethodGet, original, nil)
	req304.Header.Set("If-None-Match", rr.Header().Get("ETag"))
	w304 := httptest.NewRecorder()
	env.mux.ServeHTTP(w304, req304)
	if w304.Code != http.StatusNotModified {
		t.Fatalf("signed video 304 status=%d", w304.Code)
	}
	if rr := request(response.Sources[1].URL, ""); rr.Code != http.StatusOK || rr.Header().Get("Content-Type") != "audio/mpeg" || rr.Body.String() != "theme song fixture" {
		t.Fatalf("signed audio status=%d body=%s", rr.Code, rr.Body.String())
	}
	if rr := request(strings.Replace(original, "/theme-video/", "/trailer/", 1), ""); rr.Code != http.StatusForbidden {
		t.Fatalf("cross-source signed URL status=%d", rr.Code)
	}
	if rr := request(strings.Replace(original, "/101/", "/301/", 1), ""); rr.Code != http.StatusForbidden {
		t.Fatalf("cross-item signed URL status=%d", rr.Code)
	}
	parsed, err := url.Parse(original)
	if err != nil {
		t.Fatal(err)
	}
	if rr := request("/media/v1/assets/501/direct?"+parsed.RawQuery, ""); rr.Code != http.StatusForbidden {
		t.Fatalf("preview ticket on original playback status=%d", rr.Code)
	}
	if err := env.idSvc.RevokeSession(ctx, principal.SessionID); err != nil {
		t.Fatal(err)
	}
	if rr := request(original, ""); rr.Code != http.StatusUnauthorized && rr.Code != http.StatusForbidden {
		t.Fatalf("revoked preview ticket status=%d", rr.Code)
	}
}
