//go:build linux

package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/library"
)

// TestHTTPItemDetailSkipsMediaOpenWithoutDetections verifies that single-item
// detail reads for an episode without auto-published intro/credits detections
// do not acquire primaryio media-read capacity or stall behind active readers,
// while preserving restricted-account visibility and series metadata fields.
func TestHTTPItemDetailSkipsMediaOpenWithoutDetections(t *testing.T) {
	f, accounts := newClientSessionHTTPAccounts(t)
	root := t.TempDir()
	probe, _, ffmpeg, _ := fastIngestFixtureTools(t, t.TempDir())
	cfg := f.cfg
	cfg.MediaRoots, cfg.FFprobePath, cfg.FFmpegPath = []string{root}, probe, ffmpeg
	cfg.FastLibraryIngest = true
	fastIngestReopen(t, f, cfg)

	showDir := filepath.Join(root, "Fastpath Show", "Season 01")
	if err := os.MkdirAll(showDir, 0700); err != nil {
		t.Fatal(err)
	}
	writeFastIngestFile(t, filepath.Join(root, "Fastpath Show", "tvshow.nfo"),
		[]byte("<tvshow><title>Fastpath Show</title><mpaa>TV-PG</mpaa><tag>family</tag></tvshow>"), 0600)
	epAllowed := filepath.Join(showDir, "Fastpath Show S01E01.mp4")
	writeFastIngestFile(t, epAllowed, []byte("owned fastpath allowed episode"), 0600)
	writeFastIngestFile(t, filepath.Join(showDir, "Fastpath Show S01E01.nfo"),
		[]byte("<episodedetails><title>Allowed</title><mpaa>TV-PG</mpaa><tag>family</tag></episodedetails>"), 0600)
	epDenied := filepath.Join(showDir, "Fastpath Show S01E02.mp4")
	writeFastIngestFile(t, epDenied, []byte("owned fastpath denied episode"), 0600)
	writeFastIngestFile(t, filepath.Join(showDir, "Fastpath Show S01E02.nfo"),
		[]byte("<episodedetails><title>Denied</title><mpaa>TV-MA</mpaa><tag>restricted-tag</tag></episodedetails>"), 0600)

	lib, err := f.app.library.CreateLibrary(f.ctx, "TV Fastpath", "tvshows", []string{root})
	if err != nil {
		t.Fatal(err)
	}
	(&streamHTTPFixture{f: f}).rescan(t, lib.ID)
	scheduledTaskHTTPWait(t, &scheduledTaskHTTPFixture{serverFixture: f}, "nfo imported", func() bool {
		var pending int
		return f.pool.QueryRow(f.ctx, `SELECT count(*) FROM local_metadata_ingest WHERE import_nfo`).Scan(&pending) == nil && pending == 0
	})

	policyRes := f.request(t, http.MethodPost, "/emby/Users/"+accounts.other.userID+"/Policy", map[string]any{
		"EnableAllFolders":    false,
		"EnabledFolders":      []string{lib.ID},
		"MaxParentalRating":   5,
		"BlockedTags":         []string{"restricted-tag"},
		"BlockUnratedItems":   []string{"Movie", "Series"},
		"EnableMediaPlayback": true,
	}, accounts.admin.headers)
	if policyRes.Code != http.StatusOK {
		t.Fatalf("policy update status=%d body=%s", policyRes.Code, policyRes.Body.String())
	}

	var seriesID, allowedID, deniedID string
	if err := f.pool.QueryRow(f.ctx, `SELECT id FROM items WHERE library_id=$1 AND type='Series'`, lib.ID).Scan(&seriesID); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(f.ctx, `SELECT id FROM items WHERE library_id=$1 AND path=$2`, lib.ID, epAllowed).Scan(&allowedID); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(f.ctx, `SELECT id FROM items WHERE library_id=$1 AND path=$2`, lib.ID, epDenied).Scan(&deniedID); err != nil {
		t.Fatal(err)
	}

	// Saturate all three root/domain foreground read leases on the media root.
	file, source, err := f.app.library.OpenMedia(f.ctx, accounts.other.userID, allowedID, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	readers := make([]*library.MediaSourceReadIO, 0, 3)
	for range 3 {
		reader, err := f.app.library.PrepareMediaSourceIO(f.ctx, source)
		if err != nil {
			t.Fatal(err)
		}
		readers = append(readers, reader)
		t.Cleanup(func() { _ = reader.Close() })
	}
	release := holdSeekPublicationLane(t, f.ctx, readers)
	defer release()

	// Episode detail must complete promptly without needing a primaryio lease.
	start := time.Now()
	epRes := f.request(t, http.MethodGet, "/emby/Users/"+accounts.other.userID+"/Items/"+allowedID, nil, accounts.other.headers)
	if epRes.Code != http.StatusOK {
		t.Fatalf("allowed episode detail status=%d body=%s", epRes.Code, epRes.Body.String())
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("allowed episode detail stalled under saturated primaryio: %v", elapsed)
	}
	var epDTO map[string]any
	if err := json.Unmarshal(epRes.Body.Bytes(), &epDTO); err != nil {
		t.Fatal(err)
	}
	if epDTO["Id"] != allowedID || epDTO["Type"] != "Episode" {
		t.Fatalf("unexpected episode detail DTO: %v", epDTO)
	}

	// Denied episode must remain hidden.
	deniedRes := f.request(t, http.MethodGet, "/emby/Users/"+accounts.other.userID+"/Items/"+deniedID, nil, accounts.other.headers)
	if deniedRes.Code != http.StatusNotFound {
		t.Fatalf("denied episode detail status=%d, want 404", deniedRes.Code)
	}

	// Series detail must preserve restricted unplayed count (1 allowed, 0 leaked)
	// and false delete/download capabilities.
	seriesRes := f.request(t, http.MethodGet, "/emby/Users/"+accounts.other.userID+"/Items/"+seriesID, nil, accounts.other.headers)
	if seriesRes.Code != http.StatusOK {
		t.Fatalf("series detail status=%d body=%s", seriesRes.Code, seriesRes.Body.String())
	}
	var seriesDTO map[string]any
	if err := json.Unmarshal(seriesRes.Body.Bytes(), &seriesDTO); err != nil {
		t.Fatal(err)
	}
	userData, _ := seriesDTO["UserData"].(map[string]any)
	if seriesDTO["Id"] != seriesID || seriesDTO["CanDelete"] != false || seriesDTO["CanDownload"] != false ||
		userData == nil || userData["UnplayedItemCount"] != float64(1) {
		t.Fatalf("unexpected restricted series detail DTO: %v", seriesDTO)
	}
}
