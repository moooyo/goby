package apiv1_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	apiv1 "github.com/moooyo/goby/internal/api/v1"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
)

type stubMediaCurator struct {
	mu      sync.Mutex
	repo    *stubCatalogRepo
	catSvc  *catalog.Service
	uploads int
}

func newStubMediaCurator(repo *stubCatalogRepo, catSvc *catalog.Service) *stubMediaCurator {
	return &stubMediaCurator{repo: repo, catSvc: catSvc}
}

func (c *stubMediaCurator) UpsertManualMarker(ctx context.Context, itemID, libraryID, assetID int64, marker catalog.MediaMarker) (catalog.MediaMarker, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.repo.mu.Lock()
	if det, ok := c.repo.details[itemID]; ok {
		kept := make([]catalog.MediaMarker, 0, len(det.Markers)+1)
		for _, m := range det.Markers {
			if m.AssetID == assetID && m.Kind == marker.Kind {
				continue
			}
			kept = append(kept, m)
		}
		marker.AssetID = assetID
		marker.Source = "manual"
		det.Markers = append(kept, marker)
	}
	c.repo.mu.Unlock()
	c.catSvc.InvalidateDetail(itemID)
	return marker, nil
}

func (c *stubMediaCurator) DeleteMarker(ctx context.Context, itemID, libraryID, assetID int64, kind string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.repo.mu.Lock()
	if det, ok := c.repo.details[itemID]; ok {
		kept := make([]catalog.MediaMarker, 0, len(det.Markers))
		for _, m := range det.Markers {
			if m.AssetID == assetID && m.Kind == kind {
				continue
			}
			kept = append(kept, m)
		}
		det.Markers = kept
	}
	c.repo.mu.Unlock()
	c.catSvc.InvalidateDetail(itemID)
	return nil
}

func (c *stubMediaCurator) AddExternalSubtitle(ctx context.Context, itemID, libraryID, assetID int64, upload apiv1.ExternalSubtitleUpload) (catalog.MediaStream, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.uploads++
	stream := catalog.MediaStream{
		AssetID:     assetID,
		StreamIndex: int32(100 + c.uploads),
		Kind:        "subtitle",
		Codec:       upload.Codec,
		Language:    upload.Language,
		Title:       upload.Title,
		IsDefault:   upload.IsDefault,
		IsForced:    upload.IsForced,
		IsExternal:  true,
		BlobKey:     "blob-sub-uploaded",
	}
	c.repo.mu.Lock()
	if det, ok := c.repo.details[itemID]; ok {
		for vi := range det.Versions {
			for ai := range det.Versions[vi].Assets {
				if det.Versions[vi].Assets[ai].ID == assetID {
					det.Versions[vi].Assets[ai].Streams = append(det.Versions[vi].Assets[ai].Streams, stream)
				}
			}
		}
	}
	c.repo.mu.Unlock()
	c.catSvc.InvalidateDetail(itemID)
	return stream, nil
}

func TestAdminOnlyMarkersAndExternalSubtitleUpload(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	// Create an admin user alongside non-admin alice.
	_, err := env.idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "rootadmin",
		Password: "admin-password-1",
		Role:     identity.RoleAdmin,
	})
	if err != nil {
		t.Fatalf("create admin user: %v", err)
	}
	adminTok, _, err := env.idSvc.Authenticate(ctx, "rootadmin", "admin-password-1", "web", "adm-1", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("auth admin: %v", err)
	}
	aliceTok, _, err := env.idSvc.Authenticate(ctx, "alice", "secret123", "web", "u-1", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("auth alice: %v", err)
	}

	// 1. Standard non-admin user MUST receive 403 on all 3 curation endpoints.
	if rec := doJSON(t, env.mux, http.MethodPut, "/api/v1/items/101/markers", aliceTok, map[string]any{
		"kind": "intro", "start_ms": 12000, "end_ms": 50000,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin PUT markers status=%d, want 403", rec.Code)
	}
	if rec := doJSON(t, env.mux, http.MethodDelete, "/api/v1/items/101/markers/intro", aliceTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin DELETE markers status=%d, want 403", rec.Code)
	}
	vttB64 := base64.StdEncoding.EncodeToString([]byte("WEBVTT\n\n00:00:01.000 --> 00:00:03.000\nHello\n"))
	if rec := doJSON(t, env.mux, http.MethodPost, "/api/v1/items/101/subtitles", aliceTok, map[string]any{
		"codec": "vtt", "language": "zho", "title": "Chinese", "content_base64": vttB64,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin POST subtitles status=%d, want 403", rec.Code)
	}

	// 2. Admin upserts manual intro marker -> 200 with source='manual'.
	putRec := doJSON(t, env.mux, http.MethodPut, "/api/v1/items/101/markers", adminTok, map[string]any{
		"kind": "intro", "start_ms": 15000, "end_ms": 65000, "title": "Custom Opening",
	})
	if putRec.Code != http.StatusOK {
		t.Fatalf("admin PUT markers status=%d body=%s", putRec.Code, putRec.Body.String())
	}
	var savedMarker catalog.MediaMarker
	if err := json.Unmarshal(putRec.Body.Bytes(), &savedMarker); err != nil {
		t.Fatalf("unmarshal marker: %v", err)
	}
	if savedMarker.Source != "manual" || savedMarker.StartMS != 15000 || savedMarker.EndMS != 65000 {
		t.Fatalf("unexpected savedMarker: %+v", savedMarker)
	}

	// Invalid marker bounds rejected with 400.
	if badRec := doJSON(t, env.mux, http.MethodPut, "/api/v1/items/101/markers", adminTok, map[string]any{
		"kind": "intro", "start_ms": 50000, "end_ms": 10000,
	}); badRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid bounds status=%d, want 400", badRec.Code)
	}

	// 3. Admin deletes intro marker -> 204.
	if delRec := doJSON(t, env.mux, http.MethodDelete, "/api/v1/items/101/markers/intro", adminTok, nil); delRec.Code != http.StatusNoContent {
		t.Fatalf("admin DELETE marker status=%d body=%s", delRec.Code, delRec.Body.String())
	}

	// 4. Admin uploads external .sup (normalized to pgs) & .vtt subtitles -> 201.
	subRec := doJSON(t, env.mux, http.MethodPost, "/api/v1/items/101/subtitles", adminTok, map[string]any{
		"codec":          "sup",
		"language":       "eng",
		"title":          "Blu-ray PGS",
		"is_default":     true,
		"content_base64": vttB64,
	})
	if subRec.Code != http.StatusCreated {
		t.Fatalf("admin POST subtitle status=%d body=%s", subRec.Code, subRec.Body.String())
	}
	var uploaded catalog.MediaStream
	if err := json.Unmarshal(subRec.Body.Bytes(), &uploaded); err != nil {
		t.Fatalf("unmarshal uploaded stream: %v", err)
	}
	if uploaded.Codec != "pgs" || !uploaded.IsExternal || uploaded.BlobKey == "" {
		t.Fatalf("unexpected uploaded stream: %+v", uploaded)
	}

	// Unsupported codec rejected with 400.
	if badSub := doJSON(t, env.mux, http.MethodPost, "/api/v1/items/101/subtitles", adminTok, map[string]any{
		"codec": "exe", "content_base64": vttB64,
	}); badSub.Code != http.StatusBadRequest {
		t.Fatalf("unsupported codec status=%d, want 400", badSub.Code)
	}
}

func TestAdminCurationRoutesEmitAuditRecords(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	_, err := env.idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "auditadmin",
		Password: "admin-password-audit",
		Role:     identity.RoleAdmin,
	})
	if err != nil {
		t.Fatalf("create auditadmin: %v", err)
	}
	adminTok, _, err := env.idSvc.Authenticate(ctx, "auditadmin", "admin-password-audit", "web", "aud-1", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("auth auditadmin: %v", err)
	}

	type auditEvent struct {
		actor  string
		action string
		target string
		status int
	}
	var events []auditEvent
	h := apiv1.NewHandler(apiv1.Config{
		Identity: env.idSvc,
		Catalog:  env.catSvc,
		Curator:  newStubMediaCurator(env.catRepo, env.catSvc),
		Auditor: func(_ http.ResponseWriter, _ *http.Request, p identity.Principal, action, target string, status int) {
			events = append(events, auditEvent{actor: p.User.Username, action: action, target: target, status: status})
		},
	})
	t.Cleanup(func() { _ = h.Close() })
	mux := h.Routes()

	if rec := doJSON(t, mux, http.MethodPut, "/api/v1/items/101/markers", adminTok, map[string]any{
		"kind": "intro", "start_ms": 1000, "end_ms": 5000,
	}); rec.Code != http.StatusOK {
		t.Fatalf("PUT marker status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doJSON(t, mux, http.MethodDelete, "/api/v1/items/101/markers/intro", adminTok, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE marker status=%d body=%s", rec.Code, rec.Body.String())
	}
	vttB64 := base64.StdEncoding.EncodeToString([]byte("WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nHi\n"))
	if rec := doJSON(t, mux, http.MethodPost, "/api/v1/items/101/subtitles", adminTok, map[string]any{
		"codec": "vtt", "language": "eng", "content_base64": vttB64,
	}); rec.Code != http.StatusCreated {
		t.Fatalf("POST subtitle status=%d body=%s", rec.Code, rec.Body.String())
	}

	want := []auditEvent{
		{actor: "auditadmin", action: "item.marker_upsert", target: "item:101:marker:intro", status: http.StatusOK},
		{actor: "auditadmin", action: "item.marker_delete", target: "item:101:marker:intro", status: http.StatusNoContent},
		{actor: "auditadmin", action: "item.subtitle_upload", target: "item:101:subtitle:vtt", status: http.StatusCreated},
	}
	if len(events) != len(want) {
		t.Fatalf("got %d audit events %+v, want %d", len(events), events, len(want))
	}
	for i := range want {
		if events[i] != want[i] {
			t.Fatalf("audit[%d] = %+v, want %+v", i, events[i], want[i])
		}
	}
}

func TestAdminOnlySSETelemetrySignals(t *testing.T) {
	env := setupTestEnv(t)
	srv := httptest.NewServer(env.mux)
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := env.idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "opsadmin",
		Password: "admin-password-2",
		Role:     identity.RoleAdmin,
	})
	if err != nil {
		t.Fatalf("create opsadmin: %v", err)
	}
	adminTok, _, err := env.idSvc.Authenticate(ctx, "opsadmin", "admin-password-2", "admin-web", "a1", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("auth opsadmin: %v", err)
	}
	aliceTok, _, err := env.idSvc.Authenticate(ctx, "alice", "secret123", "player-web", "u1", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("auth alice: %v", err)
	}

	adminR := dialSSE(t, srv.URL+"/api/v1/events?access_token="+adminTok, "")
	userR := dialSSE(t, srv.URL+"/api/v1/events?access_token="+aliceTok, "")

	_ = adminR.next(t, 2*time.Second)
	_ = userR.next(t, 2*time.Second)

	// Emit telemetry signals: admin receives all, standard user receives NONE.
	env.handler.NotifyLiveSessionsChanged()
	env.handler.NotifyJobsChanged()
	env.handler.NotifyJobsChangedWithReason("failed")

	ev0 := adminR.next(t, 2*time.Second)
	ev1 := adminR.next(t, 2*time.Second)
	ev2 := adminR.next(t, 2*time.Second)
	if ev0.Type != apiv1.EventTypeLiveSessionsChanged || ev1.Type != apiv1.EventTypeJobsChanged || ev2.Type != apiv1.EventTypeJobsChanged {
		t.Fatalf("admin telemetry events = %+v, %+v, %+v", ev0, ev1, ev2)
	}
	if ev1.Reason != "completed" {
		t.Fatalf("default NotifyJobsChanged Reason = %q, want completed", ev1.Reason)
	}
	if ev2.Reason != "failed" {
		t.Fatalf("NotifyJobsChangedWithReason(failed) Reason = %q, want failed", ev2.Reason)
	}
	userR.expectNone(t, 150*time.Millisecond)
}
