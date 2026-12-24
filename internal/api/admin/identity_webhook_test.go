package adminapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/api/httpedge"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
)

func TestResolveWebhookTargetDeltaPathsAndFallback(t *testing.T) {
	libs := []LibrarySummary{
		{ID: 1, Name: "Movies", Kind: "movie", StorageURI: "file:///media/movies"},
		{ID: 2, Name: "TV", Kind: "tv", StorageURI: "/media/tv"},
	}

	for _, tc := range []struct {
		name     string
		request  WebhookIngestRequest
		prefixes []string
		want     webhookScanPayload
	}{
		{
			name: "Radarr download",
			request: WebhookIngestRequest{
				EventType: "Download",
				Movie:     &webhookFolderRef{FolderPath: "/media/movies/Dune (2021)"},
				MovieFile: &webhookFileRef{RelativePath: "Dune (2021).mkv"},
			},
			prefixes: []string{"Dune (2021)"},
			want:     webhookScanPayload{LibraryID: 1, ChangedPaths: []string{"Dune (2021)/Dune (2021).mkv"}},
		},
		{
			name: "Sonarr upgrade across directories",
			request: WebhookIngestRequest{
				EventType:    "Download",
				Series:       &webhookPathRef{Path: "/media/tv/Andor (2022)"},
				EpisodeFiles: []webhookFileRef{{RelativePath: "Season 01/Andor - S01E01.mkv"}},
				DeletedFiles: []webhookFileRef{{RelativePath: "Old/Andor - S01E01.mkv"}},
			},
			prefixes: []string{"Andor (2022)/Old", "Andor (2022)/Season 01"},
			want: webhookScanPayload{
				LibraryID:    2,
				ChangedPaths: []string{"Andor (2022)/Season 01/Andor - S01E01.mkv"},
				DeletedPaths: []string{"Andor (2022)/Old/Andor - S01E01.mkv"},
			},
		},
		{
			name: "Sonarr episode deletion",
			request: WebhookIngestRequest{
				EventType:   "EpisodeFileDelete",
				Series:      &webhookPathRef{Path: "/media/tv/Andor (2022)"},
				EpisodeFile: &webhookFileRef{RelativePath: "Season 01/Andor - S01E02.mkv"},
			},
			prefixes: []string{"Andor (2022)/Season 01"},
			want:     webhookScanPayload{LibraryID: 2, DeletedPaths: []string{"Andor (2022)/Season 01/Andor - S01E02.mkv"}},
		},
		{
			name: "folder-only notification",
			request: WebhookIngestRequest{
				EventType: "Rename",
				Movie:     &webhookFolderRef{FolderPath: "/media/movies/Arrival (2016)"},
			},
			prefixes: []string{"Arrival (2016)"},
			want:     webhookScanPayload{LibraryID: 1, Prefix: "Arrival (2016)"},
		},
		{
			name: "native delta",
			request: WebhookIngestRequest{
				LibraryID:    1,
				Paths:        []string{"Dune (2021)/Dune.2160p.mkv"},
				DeletedPaths: []string{"Dune (2021)/Dune.1080p.mkv"},
			},
			prefixes: []string{"Dune (2021)"},
			want: webhookScanPayload{
				LibraryID:    1,
				ChangedPaths: []string{"Dune (2021)/Dune.2160p.mkv"},
				DeletedPaths: []string{"Dune (2021)/Dune.1080p.mkv"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed, deleted, err := extractWebhookRawPaths(tc.request)
			if err != nil {
				t.Fatal(err)
			}
			target, err := resolveWebhookTarget(tc.request.LibraryID, changed, deleted, libs)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(target.prefixes, tc.prefixes) {
				t.Fatalf("prefixes = %v, want %v", target.prefixes, tc.prefixes)
			}
			reqs := target.scanJobs()
			if len(reqs) != 1 {
				t.Fatalf("scan jobs = %d, want 1", len(reqs))
			}
			got := reqs[0].Payload.(webhookScanPayload)
			want := tc.want
			if got.LibraryID != want.LibraryID || got.Prefix != want.Prefix ||
				!slices.Equal(got.ChangedPaths, want.ChangedPaths) || !slices.Equal(got.DeletedPaths, want.DeletedPaths) {
				t.Fatalf("scan payload = %+v, want %+v", got, want)
			}
		})
	}
}

func TestWebhookScanJobsDeduplicateOnlyEquivalentIntents(t *testing.T) {
	key := func(changed, deleted []string) string {
		t.Helper()
		target, err := resolveWebhookTarget(1, changed, deleted, nil)
		if err != nil {
			t.Fatal(err)
		}
		return target.scanJobs()[0].ResourceKey
	}
	if key(nil, []string{"Season/A.mkv"}) == key(nil, []string{"Season/B.mkv"}) {
		t.Fatal("different deletions in the same folder must have different keys")
	}
	if key([]string{"Season/A.mkv"}, nil) == key(nil, []string{"Season/A.mkv"}) {
		t.Fatal("add and delete intents for the same path must have different keys")
	}
	if key([]string{"Season"}, nil) == key(nil, []string{"Season/A.mkv"}) {
		t.Fatal("a prefix scan must not subsume an explicit deletion")
	}
	if key(nil, []string{"Season/A.mkv", "Season/B.mkv"}) != key(nil, []string{"Season/B.mkv", "Season/./A.mkv", "Season/A.mkv"}) {
		t.Fatal("normalization, order, and duplicates must not change the key")
	}
}

func TestWebhookIngestKeepsDistinctQueuedDeltas(t *testing.T) {
	q := jobs.NewPGQueue(pgtest.Open(t))
	h := NewHandler(Config{Jobs: jobs.NewRunner(q, jobs.RunnerConfig{}), WebhookToken: "test-webhook"}).Routes()
	post := func(body string, wantJobs int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/admin/v1/webhooks/ingest", strings.NewReader(body))
		req.Header.Set("X-Webhook-Token", "test-webhook")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusAccepted {
			t.Fatalf("webhook response = %d: %s", rr.Code, rr.Body.String())
		}
		var res WebhookIngestResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil || res.JobsEnqueued != wantJobs {
			t.Fatalf("webhook response = %+v, err=%v; want %d jobs", res, err, wantJobs)
		}
	}

	post(`{"library_id":1,"paths":["Show/Season"]}`, 1)
	const firstDelete = `{"library_id":1,"deleted_paths":["Show/Season/A.mkv"]}`
	post(firstDelete, 1)
	post(`{"library_id":1,"deleted_paths":["Show/Season/B.mkv"]}`, 1)
	post(firstDelete, 0)

	const oldPath, newPath = "A/Old.mkv", "Z/New.mkv"
	post(`{"library_id":1,"paths":["Z/New.mkv"],"deleted_paths":["A/Old.mkv"]}`, 1)
	queued, err := q.ListRecent(t.Context(), 10, jobs.StateQueued, jobs.KindLibraryScan)
	if err != nil {
		t.Fatal(err)
	}
	if len(queued) != 4 {
		t.Fatalf("queued jobs = %d, want 4", len(queued))
	}
	seen := make(map[string]bool)
	for _, job := range queued {
		var payload webhookScanPayload
		if err := json.Unmarshal(job.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if len(payload.DeletedPaths) == 1 {
			deleted := payload.DeletedPaths[0]
			seen[deleted] = true
			if deleted == oldPath && !slices.Equal(payload.ChangedPaths, []string{newPath}) {
				t.Fatalf("cross-directory move was split: %+v", payload)
			}
		}
	}
	if !seen["Show/Season/A.mkv"] || !seen["Show/Season/B.mkv"] || !seen[oldPath] {
		t.Fatalf("missing deletion payloads: %v", seen)
	}
}

func TestResolveWebhookTargetPrefixCapAndZeroLibraries404(t *testing.T) {
	// 1. requestedLibraryID > 0 with zero configured libraries (non-nil empty slice) returns 404.
	_, err := resolveWebhookTarget(1, []string{"Movies/A.mkv"}, nil, []LibrarySummary{})
	var apiErr *httpedge.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("zero libraries with requestedLibraryID=1 err = %v, want 404 APIError", err)
	}

	// Same check via HTTP handler when h.libraries is configured and returns zero libraries.
	h := NewHandler(Config{
		Jobs:         jobs.NewRunner(nil, jobs.RunnerConfig{}),
		Libraries:    &memLibraryAdmin{},
		WebhookToken: "hook-tok",
	}).Routes()
	req := httptest.NewRequest(http.MethodPost, "/admin/v1/webhooks/ingest", strings.NewReader(`{"library_id":1,"paths":["Movies/A.mkv"]}`))
	req.Header.Set("X-Webhook-Token", "hook-tok")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("HTTP webhook with 0 libraries status = %d, want 404 (body=%s)", rec.Code, rec.Body.String())
	}

	// 2. Prefix fan-out cap: 256 unique prefixes allowed, 257 rejected with 400.
	libs := []LibrarySummary{{ID: 1, Name: "Movies", Kind: "movie", StorageURI: "/media/movies"}}
	paths256 := make([]string, maxWebhookPrefixes)
	for i := range paths256 {
		paths256[i] = fmt.Sprintf("dir-%03d/film.mkv", i)
	}
	if _, err := resolveWebhookTarget(1, paths256, nil, libs); err != nil {
		t.Fatalf("256 unique prefixes should succeed, got %v", err)
	}

	paths257 := append(append([]string(nil), paths256...), "dir-999/film.mkv")
	_, err = resolveWebhookTarget(1, paths257, nil, libs)
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
		t.Fatalf("257 unique prefixes err = %v, want 400 APIError", err)
	}
}
