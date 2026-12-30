package adminapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/moooyo/goby/internal/api/httpedge"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/media"
)

type stubAutoMediaBackfiller struct {
	wakes        atomic.Int64
	lastLibID    int64
	lastPosters  bool
	lastPreviews bool
	lastForce    bool
	postersReset int
	previewsReset int
	err          error
}

func (s *stubAutoMediaBackfiller) BackfillLibrary(_ context.Context, libraryID int64, posters, previews, force bool) (int, int, error) {
	s.lastLibID = libraryID
	s.lastPosters = posters
	s.lastPreviews = previews
	s.lastForce = force
	if s.err != nil {
		return 0, 0, s.err
	}
	return s.postersReset, s.previewsReset, nil
}

func (s *stubAutoMediaBackfiller) Wake() {
	s.wakes.Add(1)
}

func TestLibraryAutoMediaTogglesAndBackfillRoute(t *testing.T) {
	memLibs := &memLibraryAdmin{}
	backfiller := &stubAutoMediaBackfiller{postersReset: 12, previewsReset: 7}
	h := NewHandler(Config{
		Libraries: memLibs,
		AutoMedia: backfiller,
	})
	principal := identity.Principal{
		User: identity.User{ID: 1, Username: "admin", Role: identity.RoleAdmin},
	}

	// 1. Create library with auto_poster_enabled=true.
	created, err := h.handleCreateLibrary(
		httptest.NewRecorder(),
		httptest.NewRequest(http.MethodPost, "/admin/v1/libraries", nil),
		principal,
		CreateLibraryInput{
			Name:              "Personal",
			Kind:              catalog.LibraryKindMovie,
			StorageURI:        "/media/personal",
			AutoPosterEnabled: true,
		},
		&httpedge.AuditScope{},
	)
	if err != nil {
		t.Fatalf("handleCreateLibrary: %v", err)
	}
	if !created.AutoPosterEnabled || created.AutoPreviewEnabled {
		t.Fatalf("unexpected auto flags after create: %+v", created)
	}

	// 2. Patch library enabling auto_preview_enabled wakes AutoMediaSweeper.
	enablePreview := true
	reqPatch := httptest.NewRequest(http.MethodPatch, "/admin/v1/libraries/1", nil)
	reqPatch.SetPathValue("libraryId", "1")
	updated, err := h.handleUpdateLibrary(
		httptest.NewRecorder(),
		reqPatch,
		principal,
		UpdateLibraryInput{AutoPreviewEnabled: &enablePreview},
		&httpedge.AuditScope{},
	)
	if err != nil {
		t.Fatalf("handleUpdateLibrary: %v", err)
	}
	if !updated.AutoPreviewEnabled || !updated.AutoPosterEnabled {
		t.Fatalf("unexpected auto flags after update: %+v", updated)
	}
	if backfiller.wakes.Load() != 1 {
		t.Fatalf("expected 1 sweeper wake after enabling auto_preview_enabled, got %d", backfiller.wakes.Load())
	}

	// 3. Backfill endpoint accepts posters/previews and maps domain errors cleanly.
	reqBackfill := httptest.NewRequest(http.MethodPost, "/admin/v1/libraries/1/backfill-media", nil)
	reqBackfill.SetPathValue("libraryId", "1")
	resp, err := h.handleBackfillLibraryMedia(
		httptest.NewRecorder(),
		reqBackfill,
		principal,
		BackfillLibraryMediaRequest{Posters: true, Previews: true, Force: true},
		&httpedge.AuditScope{},
	)
	if err != nil {
		t.Fatalf("handleBackfillLibraryMedia: %v", err)
	}
	if resp.LibraryID != 1 || resp.PostersReset != 12 || resp.PreviewsReset != 7 {
		t.Fatalf("unexpected backfill response: %+v", resp)
	}
	if backfiller.lastLibID != 1 || !backfiller.lastPosters || !backfiller.lastPreviews || !backfiller.lastForce {
		t.Fatalf("unexpected backfill call args: %+v", backfiller)
	}

	// 4. Error mapping: empty selection -> 400; disabled -> 409; music -> 400; missing -> 404.
	if _, err := h.handleBackfillLibraryMedia(
		httptest.NewRecorder(),
		reqBackfill,
		principal,
		BackfillLibraryMediaRequest{},
		&httpedge.AuditScope{},
	); err == nil {
		t.Fatal("expected error when neither posters nor previews requested")
	}

	for _, tc := range []struct {
		name       string
		stubErr    error
		wantStatus int
	}{
		{"disabled", media.ErrAutoMediaDisabled, http.StatusConflict},
		{"music", media.ErrAutoMediaNotApplicable, http.StatusBadRequest},
		{"not_found", catalog.ErrLibraryNotFound, http.StatusNotFound},
	} {
		backfiller.err = tc.stubErr
		_, err := h.handleBackfillLibraryMedia(
			httptest.NewRecorder(),
			reqBackfill,
			principal,
			BackfillLibraryMediaRequest{Posters: true},
			&httpedge.AuditScope{},
		)
		var httpErr *httpedge.APIError
		if !errors.As(err, &httpErr) || httpErr.Status != tc.wantStatus {
			t.Fatalf("%s: got err=%v, want HTTP %d", tc.name, err, tc.wantStatus)
		}
	}

	// 5. Verify JSON round-trip on DTO fields.
	raw, err := json.Marshal(updated)
	if err != nil {
		t.Fatalf("marshal LibrarySummary: %v", err)
	}
	if !bytes.Contains(raw, []byte(`"auto_poster_enabled":true`)) || !bytes.Contains(raw, []byte(`"auto_preview_enabled":true`)) {
		t.Fatalf("expected auto flags in JSON: %s", raw)
	}
}
