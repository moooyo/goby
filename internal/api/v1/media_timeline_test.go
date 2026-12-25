package apiv1

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
)

func TestMediaTimelineAlignsSourceAndPresentationClocks(t *testing.T) {
	detail := &catalog.ItemDetail{
		ItemSummary: catalog.ItemSummary{UserState: catalog.UserItemSummary{PositionMS: 95_000}},
		Versions: []catalog.MediaVersion{{ID: 1, Assets: []catalog.MediaAsset{
			{ID: 21, LibraryID: 1, DurationMS: 120_000},
			{ID: 22, LibraryID: 2, DurationMS: 60_000},
		}, Segments: []catalog.PlayableSegment{
			{VersionID: 1, AssetID: 21, PartIndex: 1, StartMS: 80_000, EndMS: 120_000},
			{VersionID: 1, AssetID: 21, PartIndex: 0, StartMS: 10_000, EndMS: 70_000},
		}}},
		Markers: []catalog.MediaMarker{
			{AssetID: 21, Kind: "chapter", StartMS: 78_000, Title: "Earlier chapter"},
			{AssetID: 21, Kind: "chapter", StartMS: 90_000, Title: "Source chapter"},
			{AssetID: 21, Kind: "intro", StartMS: 74_000, EndMS: 83_000},
			{AssetID: 21, Kind: "credits", StartMS: 118_000, EndMS: 122_000},
			{AssetID: 0, Kind: "chapter", StartMS: 61_000, Title: "Presentation chapter"},
			{AssetID: 22, Kind: "chapter", StartMS: 85_000, Title: "Different asset"},
		},
	}
	access := catalog.UserAccess{AllowedLibraries: map[int64]struct{}{1: {}}}
	part, ok := selectTimelinePart(detail, access, 1, 21, 1)
	if !ok || part.duration != 40_000 || part.sourceStart != 80_000 || part.presentation != 60_000 || part.total != 100_000 {
		t.Fatalf("part = %+v, %v", part, ok)
	}
	actual := buildMediaTimeline(detail, part)
	if actual.ResumeMS == nil || *actual.ResumeMS != 35_000 || len(actual.Markers) != 4 {
		t.Fatalf("timeline = %+v", actual)
	}
	want := []MediaTimelineMarker{
		{Kind: "intro", StartMS: 0, EndMS: 3_000},
		{Kind: "chapter", StartMS: 1_000, Title: "Presentation chapter"},
		{Kind: "chapter", StartMS: 10_000, Title: "Source chapter"},
		{Kind: "credits", StartMS: 38_000, EndMS: 40_000},
	}
	for i, m := range want {
		if got := actual.Markers[i]; got != m {
			t.Errorf("marker %d = %+v, want %+v", i, got, m)
		}
	}
	if _, ok := selectTimelinePart(detail, access, 1, 22, -1); ok {
		t.Error("an asset outside the current version and library must not be signed")
	}
	if _, ok := selectTimelinePart(detail, access, 9, 21, 1); ok {
		t.Error("an asset may not be requested through a different version")
	}
	first, ok := selectTimelinePart(detail, access, 1, 21, 0)
	if !ok || buildMediaTimeline(detail, first).ResumeMS != nil {
		t.Error("resume outside the part must not be shown locally")
	}
}

func TestHandleEventsExpiresAtDeadlineTeardown(t *testing.T) {
	h := NewHandler(Config{})
	defer func() { _ = h.Close() }()

	// Already-expired principal is rejected immediately with 401.
	expiredRec := httptest.NewRecorder()
	expiredReq := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
	h.handleEvents(expiredRec, expiredReq, identity.Principal{
		User:      identity.User{ID: 7, Username: "alice", Role: identity.RoleUser},
		SessionID: 11,
		ExpiresAt: time.Now().UTC().Add(-time.Second),
	})
	if expiredRec.Code != http.StatusUnauthorized {
		t.Fatalf("already-expired SSE status = %d, want 401", expiredRec.Code)
	}

	// Short-lived principal starts streaming 200 OK and terminates automatically on ExpiresAt.
	done := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
		h.handleEvents(rec, req, identity.Principal{
			User:      identity.User{ID: 7, Username: "alice", Role: identity.RoleUser},
			SessionID: 12,
			ExpiresAt: time.Now().UTC().Add(40 * time.Millisecond),
		})
		done <- rec.Code
	}()
	select {
	case code := <-done:
		if code != http.StatusOK {
			t.Fatalf("expiring SSE status = %d, want 200", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected SSE stream to terminate automatically upon Principal.ExpiresAt")
	}
}

type writeDeadlineRecorder struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
}

func (w *writeDeadlineRecorder) SetWriteDeadline(t time.Time) error {
	w.deadlines = append(w.deadlines, t)
	return nil
}

func TestV13HandleEventsRevocationTOCTOUAndWriteDeadline(t *testing.T) {
	now := time.Now().UTC()
	idSvc := identity.NewService(nil, identity.WithClock(func() time.Time { return now }))
	defer idSvc.Close()

	h := NewHandler(Config{
		Identity: idSvc,
		Now:      func() time.Time { return now },
	})
	defer func() { _ = h.Close() }()

	// Record session revocation in RevocationCache before handleEvents runs (TOCTOU window).
	idSvc.RevocationCache().Record(identity.RevocationEntry{
		Scope:     identity.RevocationSession,
		TargetID:  99,
		UserID:    7,
		ExpiresAt: now.Add(time.Hour),
	})

	revRec := httptest.NewRecorder()
	revReq := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
	h.handleEvents(revRec, revReq, identity.Principal{
		User:      identity.User{ID: 7, Username: "alice", Role: identity.RoleUser, AuthGen: 1, PolicyVersion: 1},
		SessionID: 99,
		ExpiresAt: now.Add(time.Hour),
	})
	if revRec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked SSE TOCTOU status = %d, want 401", revRec.Code)
	}
	h.events.mu.Lock()
	leaked := len(h.events.clients)
	h.events.mu.Unlock()
	if leaked != 0 {
		t.Fatalf("revoked SSE left %d leaked hub clients, want 0", leaked)
	}

	// Verify writeSSEFrame sets a bounded write deadline and clears it after flush.
	wRec := &writeDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	rc := http.NewResponseController(wRec)
	before := time.Now()
	if err := writeSSEFrame(rc, wRec, wRec, ": ping\n\n"); err != nil {
		t.Fatalf("writeSSEFrame err=%v", err)
	}
	if len(wRec.deadlines) != 2 {
		t.Fatalf("expected 2 SetWriteDeadline calls (set + clear), got %d", len(wRec.deadlines))
	}
	if wRec.deadlines[0].Before(before.Add(sseWriteTimeout - time.Second)) {
		t.Fatalf("write deadline %v too early (before=%v)", wRec.deadlines[0], before)
	}
	if !wRec.deadlines[1].IsZero() {
		t.Fatalf("expected second SetWriteDeadline to clear deadline, got %v", wRec.deadlines[1])
	}
}
