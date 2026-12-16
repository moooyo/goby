package apiv1_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	apiv1 "github.com/moooyo/goby/internal/api/v1"
	"github.com/moooyo/goby/internal/core/catalog"
)

func TestBrowseLibraryKeysetCursorParamsAndValidation(t *testing.T) {
	env := setupTestEnv(t)
	tok, _, err := env.idSvc.Authenticate(context.Background(), "alice", "secret123", "Web", "dev-cursor", "native", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate(alice): %v", err)
	}

	allItems := []catalog.ItemSummary{
		{ID: 10, LibraryID: 1, Kind: catalog.KindMovie, Title: "Alpha", SortTitle: "alpha", AddedAtUnix: 1000},
		{ID: 20, LibraryID: 1, Kind: catalog.KindMovie, Title: "Bravo", SortTitle: "bravo", AddedAtUnix: 2000},
		{ID: 30, LibraryID: 1, Kind: catalog.KindMovie, Title: "Charlie", SortTitle: "charlie", AddedAtUnix: 3000},
	}

	env.catRepo.longTailFn = func(_ catalog.UserAccess, filter catalog.LongTailFilter) ([]catalog.ItemSummary, int, error) {
		var matched []catalog.ItemSummary
		for _, it := range allItems {
			if filter.AfterID > 0 {
				if it.SortTitle < filter.AfterSortKey || (it.SortTitle == filter.AfterSortKey && it.ID <= filter.AfterID) {
					continue
				}
			}
			matched = append(matched, it)
		}
		if filter.Limit > 0 && len(matched) > filter.Limit {
			matched = matched[:filter.Limit]
		}
		total := len(allItems)
		if filter.SkipTotal {
			total = -1
		}
		return matched, total, nil
	}

	// 1. First page with skip_total=true -> returns 2 items, total=-1, and non-empty next_cursor.
	rec := doJSON(t, env.mux, http.MethodGet, "/api/v1/libraries/1/items?sort_by=sort_title&limit=2&skip_total=true", tok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("page 1 status=%d body=%s", rec.Code, rec.Body.String())
	}
	var p1 apiv1.ItemPageResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &p1); err != nil {
		t.Fatalf("decode page 1: %v", err)
	}
	if len(p1.Items) != 2 || p1.Items[0].ID != 10 || p1.Items[1].ID != 20 || p1.Total != -1 || p1.NextCursor == "" {
		t.Fatalf("unexpected page 1 response: %+v", p1)
	}
	if !env.catRepo.lastLongTail.SkipTotal || env.catRepo.lastLongTail.Limit != 3 {
		t.Fatalf("expected SkipTotal=true and overfetch Limit=3, got %+v", env.catRepo.lastLongTail)
	}

	// 2. Second page via cursor -> returns remaining 1 item and empty next_cursor.
	rec2 := doJSON(t, env.mux, http.MethodGet, "/api/v1/libraries/1/items?sort_by=sort_title&limit=2&skip_total=true&cursor="+p1.NextCursor, tok, nil)
	if rec2.Code != http.StatusOK {
		t.Fatalf("page 2 status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	var p2 apiv1.ItemPageResponse
	if err := json.Unmarshal(rec2.Body.Bytes(), &p2); err != nil {
		t.Fatalf("decode page 2: %v", err)
	}
	if len(p2.Items) != 1 || p2.Items[0].ID != 30 || p2.NextCursor != "" {
		t.Fatalf("unexpected page 2 response: %+v", p2)
	}
	if env.catRepo.lastLongTail.AfterID != 20 || env.catRepo.lastLongTail.AfterSortKey != "bravo" {
		t.Fatalf("expected decoded AfterID=20 AfterSortKey=bravo, got %+v", env.catRepo.lastLongTail)
	}

	// 3. Explicit after_sort_key + after_id also works.
	rec3 := doJSON(t, env.mux, http.MethodGet, "/api/v1/libraries/1/items?sort_by=sort_title&limit=2&after_sort_key=alpha&after_id=10", tok, nil)
	if rec3.Code != http.StatusOK {
		t.Fatalf("explicit after_id status=%d body=%s", rec3.Code, rec3.Body.String())
	}
	var p3 apiv1.ItemPageResponse
	if err := json.Unmarshal(rec3.Body.Bytes(), &p3); err != nil {
		t.Fatalf("decode page 3: %v", err)
	}
	if len(p3.Items) != 2 || p3.Items[0].ID != 20 || p3.Items[1].ID != 30 || p3.Total != 3 || p3.NextCursor != "" {
		t.Fatalf("unexpected page 3 response: %+v", p3)
	}

	// 4. Invalid cursor parameter combinations return 400.
	for _, bad := range []string{
		"/api/v1/libraries/1/items?cursor=!!!",
		"/api/v1/libraries/1/items?after_id=0",
		"/api/v1/libraries/1/items?after_sort_key=alpha",
		"/api/v1/libraries/1/items?cursor=" + p1.NextCursor + "&after_id=10",
		"/api/v1/libraries/1/items?sort_by=added_at&after_id=10&after_sort_key=not-a-timestamp",
		"/api/v1/libraries/1/items?skip_total=maybe",
	} {
		w := doJSON(t, env.mux, http.MethodGet, bad, tok, nil)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("GET %s: status=%d, want 400 (body=%s)", bad, w.Code, w.Body.String())
		}
	}
}
