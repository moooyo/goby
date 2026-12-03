package library

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestThemeScanSealedAndOwnerScopedDirectorySnapshots(t *testing.T) {
	dir := t.TempDir()
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	ts := &themeScan{}
	ts.recordDirectory(".", info)
	for i := 0; i < 200; i++ {
		owner := fmt.Sprintf("Movie-%03d", i)
		ts.recordDirectory(owner, info)
		if i == 7 {
			ts.recordDirectory(owner+"/theme-music", info)
			ts.recordDirectory(owner+"/featurettes", info)
			ts.recordDirectory(owner+"/ordinary-subdir", info)
		}
	}

	// Owner-scoped snapshot must contain only ".", the owner, and its theme/extra subdirs.
	scoped := ts.snapshotDirectoriesForOwners(map[string]bool{"Movie-007": true})
	if len(scoped) != 4 {
		t.Fatalf("owner-scoped snapshot size = %d, want 4 (got keys: %v)", len(scoped), scoped)
	}
	for _, want := range []string{".", "Movie-007", "Movie-007/theme-music", "Movie-007/featurettes"} {
		if scoped[want] != info {
			t.Fatalf("owner-scoped snapshot missing %q", want)
		}
	}
	if _, leaked := scoped["Movie-007/ordinary-subdir"]; leaked {
		t.Fatal("owner-scoped snapshot included non-auxiliary subdir")
	}
	if _, leaked := scoped["Movie-001"]; leaked {
		t.Fatal("owner-scoped snapshot included unrelated owner directory")
	}

	// Once walkComplete is set, sealDirectories returns the same shared map instance.
	ts.walkComplete = true
	first := ts.sealDirectories()
	second := ts.sealDirectories()
	if len(first) != len(ts.directories) {
		t.Fatalf("sealed snapshot len = %d, want %d", len(first), len(ts.directories))
	}
	if reflect.ValueOf(first).Pointer() != reflect.ValueOf(second).Pointer() {
		t.Fatal("sealDirectories cloned map repeatedly after walkComplete")
	}
}

func TestScanWalkContextCachesEmptySidecarChecks(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Film.mp4"), []byte("video"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	w := &scanWalkContext{
		activeDirs: map[string]*scannedDirectoryLease{
			"Movies": {
				key:           "Movies",
				info:          info,
				walkSubtitles: newSubtitleDirectoryIndex(entries, "movies", info),
				walkImages:    newImageDirectoryIndexFromEntries(entries, info),
			},
		},
	}
	if !w.cacheWalkSubtitlesAbsent("Movies", info, "Movies/Film.mp4") {
		t.Fatal("expected clean directory to prove no disk subtitles")
	}
	if !w.cacheWalkImagesAbsent("Movies", info, "Movie", "Movies/Film.mp4", false) {
		t.Fatal("expected clean directory to prove no disk images")
	}
	if w.subtitleDirectories["Movies"] == nil || w.imageDirectories["Movies"] == nil {
		t.Fatal("walk sidecar indexes were not cached on scanWalkContext")
	}
}
