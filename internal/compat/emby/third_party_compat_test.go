package emby

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/kernel/idcodec"
)

func TestThirdPartyEmbyClientCompat(t *testing.T) {
	env := newP4EmbyEnv(t)
	h := env.handler
	ctx := context.Background()

	// Grant Alice preferences + AllowDownload=true to verify User.Configuration & CanDownload.
	allowDL := true
	if _, err := env.identitySvc.UpdateUserPolicy(ctx, env.alicePrincipal.User.ID, identity.PolicyUpdate{
		AllowDownload: &allowDL,
		UIPrefs: map[string]any{
			"preferred_audio_lang": "jpn",
			"preferred_sub_lang":   "zho",
			"auto_play_next":       false,
		},
	}); err != nil {
		t.Fatalf("UpdateUserPolicy alice: %v", err)
	}

	// 1. Login with query-string client identification (Infuse / VidHub / Yamby pattern).
	loginBody, _ := json.Marshal(map[string]string{
		"Username": "alice",
		"Pw":       "pass123",
	})
	loginReq := httptest.NewRequest(
		http.MethodPost,
		"/Users/AuthenticateByName?X-Emby-Client=Infuse&X-Emby-Device-Name=AppleTV&X-Emby-Device-Id=atv-01&X-Emby-Client-Version=7.8",
		bytes.NewReader(loginBody),
	)
	loginRec := httptest.NewRecorder()
	h.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("AuthenticateByName status=%d body=%s", loginRec.Code, loginRec.Body.String())
	}
	var authRes authenticationResultDto
	if err := json.Unmarshal(loginRec.Body.Bytes(), &authRes); err != nil {
		t.Fatalf("unmarshal authRes: %v", err)
	}
	if authRes.SessionInfo.Client != "Infuse" || authRes.SessionInfo.DeviceName != "AppleTV" || authRes.SessionInfo.DeviceID != "atv-01" {
		t.Fatalf("query client headers not parsed: %+v", authRes.SessionInfo)
	}
	if authRes.User.Configuration.AudioLanguagePreference != "jpn" ||
		authRes.User.Configuration.SubtitleLanguagePreference != "zho" ||
		authRes.User.Configuration.EnableNextEpisodeAutoPlay != false ||
		authRes.User.Configuration.SubtitleMode != "Default" {
		t.Fatalf("unexpected User.Configuration: %+v", authRes.User.Configuration)
	}
	tok := authRes.AccessToken
	userHex := idcodec.EncodeHex32(env.alicePrincipal.User.ID)
	movieHex := idcodec.EncodeHex32(101)

	// 2. X-Emby-Token in query param + bare /Items/{itemId} route (Fileball / SenPlayer / VidHub).
	itemReq := httptest.NewRequest(http.MethodGet, "/Items/"+movieHex+"?X-Emby-Token="+tok, nil)
	itemRec := httptest.NewRecorder()
	h.ServeHTTP(itemRec, itemReq)
	if itemRec.Code != http.StatusOK {
		t.Fatalf("GET /Items/{id} with query X-Emby-Token status=%d body=%s", itemRec.Code, itemRec.Body.String())
	}
	var itemDto baseItemDto
	if err := json.Unmarshal(itemRec.Body.Bytes(), &itemDto); err != nil {
		t.Fatalf("unmarshal itemDto: %v", err)
	}
	if !itemDto.CanDownload {
		t.Fatalf("expected CanDownload=true for user with AllowDownload=true")
	}

	// 3. GET & HEAD /emby/Videos/{id}/original.mp4 (Infuse / SenPlayer / Fileball direct play).
	for _, method := range []string{http.MethodHead, http.MethodGet} {
		origReq := httptest.NewRequest(method, "/emby/Videos/"+movieHex+"/original.mp4?Static=true&X-Emby-Token="+tok, nil)
		origRec := httptest.NewRecorder()
		h.ServeHTTP(origRec, origReq)
		if origRec.Code != http.StatusOK {
			t.Fatalf("%s /Videos/{id}/original.mp4 status=%d body=%s", method, origRec.Code, origRec.Body.String())
		}
		if method == http.MethodGet && origRec.Body.Len() == 0 {
			t.Fatalf("GET /original.mp4 returned empty body")
		}
	}

	// 4. Emby pre-roll / detail lifecycle endpoints (Intros, SpecialFeatures, LocalTrailers, Similar, DisplayPreferences).
	introsReq := httptest.NewRequest(http.MethodGet, "/emby/Users/"+userHex+"/Items/"+movieHex+"/Intros", nil)
	introsReq.Header.Set("X-Emby-Token", tok)
	introsRec := httptest.NewRecorder()
	h.ServeHTTP(introsRec, introsReq)
	if introsRec.Code != http.StatusOK {
		t.Fatalf("GET /Intros status=%d body=%s", introsRec.Code, introsRec.Body.String())
	}

	for _, suffix := range []string{"/SpecialFeatures", "/LocalTrailers"} {
		req := httptest.NewRequest(http.MethodGet, "/emby/Users/"+userHex+"/Items/"+movieHex+suffix, nil)
		req.Header.Set("X-Emby-Token", tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || bytes.TrimSpace(rec.Body.Bytes())[0] != '[' {
			t.Fatalf("GET %s status=%d body=%s, want 200 JSON array", suffix, rec.Code, rec.Body.String())
		}
	}

	simReq := httptest.NewRequest(http.MethodGet, "/emby/Items/"+movieHex+"/Similar?Limit=6", nil)
	simReq.Header.Set("X-Emby-Token", tok)
	simRec := httptest.NewRecorder()
	h.ServeHTTP(simRec, simReq)
	if simRec.Code != http.StatusOK {
		t.Fatalf("GET /Similar status=%d body=%s", simRec.Code, simRec.Body.String())
	}
	var simRes itemsResultDto
	if err := json.Unmarshal(simRec.Body.Bytes(), &simRes); err != nil {
		t.Fatalf("unmarshal Similar: %v", err)
	}
	for _, it := range simRes.Items {
		if it.ID == movieHex {
			t.Fatalf("Similar must not include the source item itself")
		}
	}

	dpGet := httptest.NewRequest(http.MethodGet, "/emby/DisplayPreferences/usersettings?client=emby&userId="+userHex, nil)
	dpGet.Header.Set("X-Emby-Token", tok)
	dpGetRec := httptest.NewRecorder()
	h.ServeHTTP(dpGetRec, dpGet)
	if dpGetRec.Code != http.StatusOK {
		t.Fatalf("GET /DisplayPreferences status=%d body=%s", dpGetRec.Code, dpGetRec.Body.String())
	}

	dpPost := httptest.NewRequest(http.MethodPost, "/emby/DisplayPreferences/usersettings?client=emby&userId="+userHex, bytes.NewReader([]byte(`{}`)))
	dpPost.Header.Set("X-Emby-Token", tok)
	dpPostRec := httptest.NewRecorder()
	h.ServeHTTP(dpPostRec, dpPost)
	if dpPostRec.Code != http.StatusNoContent {
		t.Fatalf("POST /DisplayPreferences status=%d, want 204", dpPostRec.Code)
	}
}
