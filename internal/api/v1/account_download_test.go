package apiv1_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	apiv1 "github.com/moooyo/goby/internal/api/v1"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/kernel/ticket"
)

func TestSelfServicePreferencesSessionsAndPasswordChange(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	// Authenticate Alice on two devices + directonly (Bob) on one device.
	aliceTok1, aliceP1, err := env.idSvc.Authenticate(ctx, "alice", "secret123", "web-mac", "dev-1", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("auth alice 1: %v", err)
	}
	aliceTok2, aliceP2, err := env.idSvc.Authenticate(ctx, "alice", "secret123", "web-ios", "dev-2", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("auth alice 2: %v", err)
	}
	bobTok, bobP, err := env.idSvc.Authenticate(ctx, "directonly", "secret123", "web-bob", "dev-b", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("auth bob: %v", err)
	}

	// 1. Update playback/subtitle preferences via PATCH /api/v1/auth/me/preferences.
	prefRec := doJSON(t, env.mux, http.MethodPatch, "/api/v1/auth/me/preferences", aliceTok1, map[string]any{
		"ui_prefs": map[string]any{
			"preferred_audio_lang": "jpn",
			"parallel_downloads":   3,
			"preferred_sub_lang":   "zho",
			"auto_skip_intro":      true,
			"subtitle_font_scale":  1.25,
		},
	})
	if prefRec.Code != http.StatusOK {
		t.Fatalf("PATCH preferences status=%d body=%s", prefRec.Code, prefRec.Body.String())
	}
	var meResp apiv1.MeResponse
	if err := json.Unmarshal(prefRec.Body.Bytes(), &meResp); err != nil {
		t.Fatalf("unmarshal me: %v", err)
	}
	if meResp.User.UIPrefs["preferred_audio_lang"] != "jpn" || meResp.User.UIPrefs["auto_skip_intro"] != true {
		t.Fatalf("unexpected ui_prefs: %+v", meResp.User.UIPrefs)
	}

	// GET /api/v1/auth/me reflects persisted preferences immediately.
	meRec := doJSON(t, env.mux, http.MethodGet, "/api/v1/auth/me", aliceTok1, nil)
	if meRec.Code != http.StatusOK {
		t.Fatalf("GET /auth/me status=%d body=%s", meRec.Code, meRec.Body.String())
	}
	var meAfter apiv1.MeResponse
	if err := json.Unmarshal(meRec.Body.Bytes(), &meAfter); err != nil {
		t.Fatalf("unmarshal meAfter: %v", err)
	}
	if meAfter.User.UIPrefs["preferred_sub_lang"] != "zho" || meAfter.User.UIPrefs["parallel_downloads"] != float64(3) {
		t.Fatalf("GET /auth/me did not return updated ui_prefs: %+v", meAfter.User.UIPrefs)
	}

	// 2. List own sessions: Alice sees exactly her 2 sessions, with session 1 marked is_current=true.
	sessRec := doJSON(t, env.mux, http.MethodGet, "/api/v1/auth/me/sessions", aliceTok1, nil)
	if sessRec.Code != http.StatusOK {
		t.Fatalf("GET sessions status=%d body=%s", sessRec.Code, sessRec.Body.String())
	}
	var sessResp apiv1.UserSessionsResponse
	if err := json.Unmarshal(sessRec.Body.Bytes(), &sessResp); err != nil {
		t.Fatalf("unmarshal sessions: %v", err)
	}
	if len(sessResp.Sessions) != 2 || sessResp.CurrentSessionID != aliceP1.SessionID {
		t.Fatalf("unexpected sessions response: %+v", sessResp)
	}

	// 3. Cross-user IDOR guard: Alice MUST NOT be able to revoke Bob's session.
	idorRec := doJSON(t, env.mux, http.MethodDelete, "/api/v1/auth/me/sessions/"+strconv.FormatInt(bobP.SessionID, 10), aliceTok1, nil)
	if idorRec.Code != http.StatusNotFound {
		t.Fatalf("revoking another user's session status=%d, want 404", idorRec.Code)
	}
	// Bob's token must still work.
	if bobMe := doJSON(t, env.mux, http.MethodGet, "/api/v1/auth/me", bobTok, nil); bobMe.Code != http.StatusOK {
		t.Fatalf("bob token unexpectedly invalidated: %d", bobMe.Code)
	}

	// 4. Alice revokes her own second device session.
	revRec := doJSON(t, env.mux, http.MethodDelete, "/api/v1/auth/me/sessions/"+strconv.FormatInt(aliceP2.SessionID, 10), aliceTok1, nil)
	if revRec.Code != http.StatusNoContent {
		t.Fatalf("revoke own session status=%d body=%s", revRec.Code, revRec.Body.String())
	}
	if gone := doJSON(t, env.mux, http.MethodGet, "/api/v1/auth/me", aliceTok2, nil); gone.Code != http.StatusUnauthorized {
		t.Fatalf("revoked alice2 token status=%d, want 401", gone.Code)
	}

	// 5. Wrong current password -> 401.
	badPw := doJSON(t, env.mux, http.MethodPost, "/api/v1/auth/me/password", aliceTok1, map[string]string{
		"current_password": "wrong-password",
		"new_password":     "new-secret-456",
	})
	if badPw.Code != http.StatusUnauthorized {
		t.Fatalf("wrong current_password status=%d, want 401", badPw.Code)
	}

	// 6. Valid password change -> returns fresh replacement session, invalidates old token.
	okPw := doJSON(t, env.mux, http.MethodPost, "/api/v1/auth/me/password", aliceTok1, map[string]string{
		"current_password": "secret123",
		"new_password":     "new-secret-456",
	})
	if okPw.Code != http.StatusOK {
		t.Fatalf("change password status=%d body=%s", okPw.Code, okPw.Body.String())
	}
	var newLogin apiv1.LoginResponse
	if err := json.Unmarshal(okPw.Body.Bytes(), &newLogin); err != nil {
		t.Fatalf("unmarshal newLogin: %v", err)
	}
	if newLogin.AccessToken == "" || newLogin.AccessToken == aliceTok1 {
		t.Fatalf("expected fresh replacement access token")
	}
	if oldRec := doJSON(t, env.mux, http.MethodGet, "/api/v1/auth/me", aliceTok1, nil); oldRec.Code != http.StatusUnauthorized {
		t.Fatalf("old token after password change status=%d, want 401", oldRec.Code)
	}
	if newRec := doJSON(t, env.mux, http.MethodGet, "/api/v1/auth/me", newLogin.AccessToken, nil); newRec.Code != http.StatusOK {
		t.Fatalf("replacement token status=%d, want 200", newRec.Code)
	}
}

func TestAuthorizedOriginalFileDownload(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	aliceTok, aliceP, err := env.idSvc.Authenticate(ctx, "alice", "secret123", "web", "d1", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("auth alice: %v", err)
	}

	// 1. Default Alice has allow_download=false -> 403 download_forbidden.
	denied := doJSON(t, env.mux, http.MethodGet, "/api/v1/items/101/download", aliceTok, nil)
	if denied.Code != http.StatusForbidden {
		t.Fatalf("download without allow_download status=%d, want 403", denied.Code)
	}

	// 2. Direct playback ticket (AllowDownload=false) MUST be rejected by /media/v1/assets/{id}/download!
	noDLTok, _, err := env.mpSvc.MintAssetTicket(ticket.Claims{
		UserID:        aliceP.User.ID,
		SessionID:     aliceP.SessionID,
		AssetID:       501,
		MediaRevision: 2,
		PolicyVersion: aliceP.User.PolicyVersion,
		AuthGen:       aliceP.User.AuthGen,
		AllowDirect:   true,
		AllowDownload: false,
	}, time.Hour)
	if err != nil {
		t.Fatalf("MintTicket: %v", err)
	}
	reqNoDL := httptest.NewRequest(http.MethodGet, "/media/v1/assets/501/download?ticket="+noDLTok, nil)
	recNoDL := httptest.NewRecorder()
	env.mux.ServeHTTP(recNoDL, reqNoDL)
	if recNoDL.Code != http.StatusForbidden {
		t.Fatalf("/download with AllowDownload=false ticket status=%d, want 403", recNoDL.Code)
	}

	// 3. Grant allow_download=true to Alice -> /api/v1/items/101/download mints signed attachment URL.
	allowDL := true
	if _, err := env.idSvc.UpdateUserPolicy(ctx, aliceP.User.ID, identity.PolicyUpdate{
		AllowDownload: &allowDL,
	}); err != nil {
		t.Fatalf("grant allow_download: %v", err)
	}

	dlMetaRec := doJSON(t, env.mux, http.MethodGet, "/api/v1/items/101/download", aliceTok, nil)
	if dlMetaRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/items/101/download status=%d body=%s", dlMetaRec.Code, dlMetaRec.Body.String())
	}
	var dlMeta apiv1.ItemDownloadResponse
	if err := json.Unmarshal(dlMetaRec.Body.Bytes(), &dlMeta); err != nil {
		t.Fatalf("unmarshal dlMeta: %v", err)
	}
	if dlMeta.AssetID != 501 || dlMeta.Filename != "arrival.mp4" || !strings.HasPrefix(dlMeta.DownloadURL, "/media/v1/assets/501/download?ticket=") {
		t.Fatalf("unexpected ItemDownloadResponse: %+v", dlMeta)
	}
	dlClaims, err := env.mpSvc.AuthorizeRequest(httptest.NewRequest(http.MethodGet, dlMeta.DownloadURL, nil))
	if err != nil {
		t.Fatalf("AuthorizeRequest(downloadURL): %v", err)
	}
	if !dlClaims.HasDirectRoute(501) ||
		dlClaims.LibraryID != 1 ||
		dlClaims.RelPath != "movies/arrival.mp4" ||
		dlClaims.FileSize != int64(len(env.movieBytes)) ||
		dlClaims.ETag != ticket.DirectETag(501, 2, int64(len(env.movieBytes))) ||
		dlClaims.Container != "mp4" ||
		dlClaims.MediaRevision != 2 {
		t.Fatalf("download ticket missing stateless route claims: %+v", dlClaims)
	}

	// 4. Download the signed URL -> 200 OK with Content-Disposition: attachment + exact original bytes.
	reqDL := httptest.NewRequest(http.MethodGet, dlMeta.DownloadURL, nil)
	recDL := httptest.NewRecorder()
	env.mux.ServeHTTP(recDL, reqDL)
	if recDL.Code != http.StatusOK {
		t.Fatalf("GET signed download URL status=%d body=%s", recDL.Code, recDL.Body.String())
	}
	cd := recDL.Header().Get("Content-Disposition")
	if !strings.HasPrefix(cd, `attachment; filename="arrival.mp4"`) {
		t.Fatalf("Content-Disposition = %q, want attachment filename=arrival.mp4", cd)
	}
	if !bytes.Equal(recDL.Body.Bytes(), env.movieBytes) {
		t.Fatalf("downloaded body len=%d, want %d exact bytes", recDL.Body.Len(), len(env.movieBytes))
	}

	if !strings.HasPrefix(dlMeta.PlaybackURL, "/media/v1/assets/501/direct?ticket=") || dlMetaRec.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("expected a private, signed original playback link")
	}
	inline := httptest.NewRecorder()
	inlineReq := httptest.NewRequest(http.MethodGet, dlMeta.PlaybackURL, nil)
	inlineReq.Header.Set("Range", "bytes=0-15")
	env.mux.ServeHTTP(inline, inlineReq)
	if inline.Code != http.StatusPartialContent || inline.Header().Get("Content-Disposition") != "" || !bytes.Equal(inline.Body.Bytes(), env.movieBytes[:16]) {
		t.Fatalf("inline playback did not return the original byte range: %d", inline.Code)
	}

	// 5. Supports resumable HTTP Range requests (206 Partial Content).
	reqRange := httptest.NewRequest(http.MethodGet, dlMeta.DownloadURL, nil)
	reqRange.Header.Set("Range", "bytes=0-15")
	recRange := httptest.NewRecorder()
	env.mux.ServeHTTP(recRange, reqRange)
	if recRange.Code != http.StatusPartialContent || !bytes.Equal(recRange.Body.Bytes(), env.movieBytes[:16]) {
		t.Fatalf("range download status=%d len=%d, want 206 + 16 bytes", recRange.Code, recRange.Body.Len())
	}

	// 6. Revoking allow_download immediately invalidates previously minted download URL (policy_version bump!).
	denyDL := false
	if _, err := env.idSvc.UpdateUserPolicy(ctx, aliceP.User.ID, identity.PolicyUpdate{
		AllowDownload: &denyDL,
	}); err != nil {
		t.Fatalf("revoke allow_download: %v", err)
	}
	reqRevoked := httptest.NewRequest(http.MethodGet, dlMeta.DownloadURL, nil)
	recRevoked := httptest.NewRecorder()
	env.mux.ServeHTTP(recRevoked, reqRevoked)
	if recRevoked.Code != http.StatusUnauthorized && recRevoked.Code != http.StatusForbidden {
		t.Fatalf("revoked download URL status=%d, want 401/403", recRevoked.Code)
	}
	inlineRevoked := httptest.NewRecorder()
	env.mux.ServeHTTP(inlineRevoked, httptest.NewRequest(http.MethodGet, dlMeta.PlaybackURL, nil))
	if inlineRevoked.Code != http.StatusUnauthorized && inlineRevoked.Code != http.StatusForbidden {
		t.Fatalf("revoked inline playback URL status=%d, want 401/403", inlineRevoked.Code)
	}
}
