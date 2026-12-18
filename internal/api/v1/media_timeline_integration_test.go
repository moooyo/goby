package apiv1_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	apiv1 "github.com/moooyo/goby/internal/api/v1"
)

func TestPG17NativeMediaTimelineSignsOnlySelectedAssetDerivatives(t *testing.T) {
	env := setupTestEnv(t)
	loginRec := doJSON(t, env.mux, http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"username": "alice", "password": "secret123", "client_name": "Timeline integration",
	})
	var login apiv1.LoginResponse
	if loginRec.Code != http.StatusOK || json.Unmarshal(loginRec.Body.Bytes(), &login) != nil || login.AccessToken == "" {
		t.Fatalf("login status=%d body=%s", loginRec.Code, loginRec.Body.String())
	}
	base := "/api/v1/items/101/media-timeline"
	path := base + "?version_id=1001&asset_id=501"
	if rec := doJSON(t, env.mux, http.MethodGet, path, "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status=%d", rec.Code)
	}
	read := func(path string) apiv1.MediaTimelineResponse {
		t.Helper()
		rec := doJSON(t, env.mux, http.MethodGet, path, login.AccessToken, nil)
		var out apiv1.MediaTimelineResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil || rec.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatalf("timeline %s status=%d body=%s", path, rec.Code, rec.Body.String())
		}
		return out
	}
	timeline := read(path)
	if timeline.DurationMS != 7_000_000 || timeline.AssetID != 501 || timeline.SourceOffsetMS != 0 || len(timeline.Markers) != 2 || len(timeline.Subtitles) != 1 || timeline.TrickplayURL != "" {
		t.Fatalf("timeline = %+v", timeline)
	}
	cue := timeline.Subtitles[0]
	if cue.StreamIndex != 2 || cue.Codec != "vtt" || !strings.HasPrefix(cue.URL, "/media/v1/blobs/"+env.subBlobKey+"?") {
		t.Fatalf("subtitle = %+v", cue)
	}
	blob := httptest.NewRecorder()
	env.mux.ServeHTTP(blob, httptest.NewRequest(http.MethodGet, cue.URL, nil))
	if blob.Code != http.StatusOK || blob.Body.String() != string(env.subBytes) {
		t.Fatalf("signed subtitle status=%d body=%q", blob.Code, blob.Body.String())
	}
	if alt := read(base + "?version_id=1002&asset_id=502"); len(alt.Subtitles) != 0 || len(alt.Markers) != 0 {
		t.Fatalf("alternate asset inherited another asset's metadata: %+v", alt)
	}
	for _, tc := range []struct {
		path string
		code int
	}{
		{base + "?version_id=1001&asset_id=502", http.StatusNotFound},
		{base + "?version_id=1001&asset_id=501&part_index=-1", http.StatusBadRequest},
		{base + "?version_id=1001&asset_id=501&asset_id=502", http.StatusBadRequest},
		{"/api/v1/items/301/media-timeline?version_id=1001&asset_id=501", http.StatusForbidden},
	} {
		if rec := doJSON(t, env.mux, http.MethodGet, tc.path, login.AccessToken, nil); rec.Code != tc.code {
			t.Errorf("%s status=%d want %d body=%s", tc.path, rec.Code, tc.code, rec.Body.String())
		}
	}
}
