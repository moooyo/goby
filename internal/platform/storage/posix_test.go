package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestPOSIXBackendDirFilterPrunesSubtreesWithoutStatting(t *testing.T) {
	root := t.TempDir()

	wantFiles := []string{
		"movies/Arrival/Arrival.mkv",
		"movies/Arrival/Arrival.en.srt",
		"tv/Andor/Season 01/S01E01.mkv",
	}
	prunedFiles := []string{
		"@eaDir/thumb.mkv",
		"movies/@eaDir/Arrival.mkv/SYNOFILE_THUMB_M.mkv",
		"movies/Arrival/#recycle/deleted.mkv",
		"movies/Arrival/BDMV/STREAM/00001.mkv",
		"tv/Andor/BDMV/index.mkv",
	}

	for _, rel := range append(slices.Clone(wantFiles), prunedFiles...) {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(rel), 0o644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}

	// Symlink directory whose name is pruned by DirFilter must also be skipped without descending.
	if err := os.Symlink(filepath.Join(root, "movies/Arrival"), filepath.Join(root, "tv", "@eaDir")); err != nil {
		t.Fatalf("symlink pruned dir: %v", err)
	}

	b, err := NewPOSIXBackend(root)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = b.Close() }()

	dirFilter := func(name string) bool {
		switch name {
		case "@eaDir", "#recycle", "BDMV":
			return false
		default:
			return true
		}
	}

	var statMu sync.Mutex
	statted := make(map[string]int)
	b.onWalkStat = func(relPath string) {
		statMu.Lock()
		statted[relPath]++
		statMu.Unlock()
	}

	ctx := context.Background()
	var gotStream []string
	if err := b.WalkStreamFiltered(ctx, "", WalkOptions{DirFilter: dirFilter, Workers: 2}, func(e FileEntry) error {
		gotStream = append(gotStream, e.RelPath)
		return nil
	}); err != nil {
		t.Fatalf("WalkStreamFiltered: %v", err)
	}
	slices.Sort(wantFiles)
	if !slices.Equal(gotStream, wantFiles) {
		t.Fatalf("WalkStreamFiltered got %v, want %v", gotStream, wantFiles)
	}
	for _, pruned := range prunedFiles {
		if c := statted[pruned]; c != 0 {
			t.Errorf("WalkStreamFiltered statted pruned file %q %d times, want 0", pruned, c)
		}
	}

	clear(statted)
	var gotDirs []string
	var deliveredDirs []string
	if err := b.WalkDirs(ctx, "", WalkOptions{DirFilter: dirFilter, Workers: 2}, func(dir string, entries []FileEntry) error {
		deliveredDirs = append(deliveredDirs, dir)
		for _, e := range entries {
			gotDirs = append(gotDirs, e.RelPath)
		}
		return nil
	}); err != nil {
		t.Fatalf("WalkDirs: %v", err)
	}
	slices.Sort(gotDirs)
	if !slices.Equal(gotDirs, wantFiles) {
		t.Fatalf("WalkDirs got %v, want %v", gotDirs, wantFiles)
	}
	for _, pruned := range prunedFiles {
		if c := statted[pruned]; c != 0 {
			t.Errorf("WalkDirs statted pruned file %q %d times, want 0", pruned, c)
		}
	}
	for _, d := range deliveredDirs {
		if strings.Contains(d, "@eaDir") || strings.Contains(d, "#recycle") || strings.Contains(d, "BDMV") {
			t.Errorf("WalkDirs delivered pruned directory %q", d)
		}
	}
}

func TestPOSIXBackendDirRelativeLstatSymlinkParityAndReadDir(t *testing.T) {
	base := t.TempDir()
	rootDir := filepath.Join(base, "root")
	outsideDir := filepath.Join(base, "outside")
	if err := os.MkdirAll(filepath.Join(rootDir, "a/b/c"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}

	outsideSecret := filepath.Join(outsideDir, "secret.mkv")
	if err := os.WriteFile(outsideSecret, []byte("secret-payload"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Populate nested dir with > inlineStatCap regular files to exercise both inline
	// and prefetched statFuture dirRoot.Lstat paths.
	const nestedFiles = 24
	for i := 0; i < nestedFiles; i++ {
		p := filepath.Join(rootDir, "a/b/c", fmt.Sprintf("ep_%02d.mkv", i))
		if err := os.WriteFile(p, []byte(fmt.Sprintf("payload-%02d", i)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// In-root symlink and escaping symlink inside nested dir.
	if err := os.Symlink("ep_00.mkv", filepath.Join(rootDir, "a/b/c/alias_in_root.mkv")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideSecret, filepath.Join(rootDir, "a/b/c/escape_file.mkv")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(rootDir, "escape_dir")); err != nil {
		t.Fatal(err)
	}

	b, err := NewPOSIXBackend(rootDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = b.Close() }()

	ctx := context.Background()

	// 1. ReadDir on nested directory uses dir-relative Lstat for regular files,
	//    resolves in-root symlinks, and skips escaping symlinks.
	entries, err := b.ReadDir(ctx, "a/b/c")
	if err != nil {
		t.Fatalf("ReadDir(a/b/c): %v", err)
	}
	if len(entries) != nestedFiles+1 {
		t.Fatalf("ReadDir(a/b/c) len = %d, want %d (regular + in-root symlink)", len(entries), nestedFiles+1)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.RelPath, "escape_file.mkv") {
			t.Fatalf("escaping symlink leaked into ReadDir: %+v", e)
		}
		if e.Size == 0 {
			t.Fatalf("unexpected zero size for %+v", e)
		}
	}

	// 2. ReadDir on a regular file returns ErrInvalidPath.
	if _, err := b.ReadDir(ctx, "a/b/c/ep_00.mkv"); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("ReadDir(regular file) err = %v, want ErrInvalidPath", err)
	}

	// 3. ReadDir on an escaping symlink directory returns ErrOutsideRoot.
	if _, err := b.ReadDir(ctx, "escape_dir"); !errors.Is(err, ErrOutsideRoot) {
		t.Fatalf("ReadDir(escape_dir) err = %v, want ErrOutsideRoot", err)
	}

	// 4. Direct test of lstatRegularInDir symlink-replacement race fallback:
	//    - in-root symlink falls back to root.Stat and returns target regular FileInfo
	//    - escaping symlink falls back to root.Stat and returns path-escape error (mapped to ErrOutsideRoot)
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	dirRoot, err := root.OpenRoot("a/b/c")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dirRoot.Close() }()

	inRootInfo, err := lstatRegularInDir(root, dirRoot, "a/b/c/alias_in_root.mkv", "alias_in_root.mkv")
	if err != nil || !inRootInfo.Mode().IsRegular() || inRootInfo.Size() != int64(len("payload-00")) {
		t.Fatalf("lstatRegularInDir(in-root symlink) = (%v, %v), want regular target", inRootInfo, err)
	}
	if _, err := lstatRegularInDir(root, dirRoot, "a/b/c/escape_file.mkv", "escape_file.mkv"); !errors.Is(mapPOSIXError(err), ErrOutsideRoot) {
		t.Fatalf("lstatRegularInDir(escaping symlink) err = %v, want ErrOutsideRoot", err)
	}

	// 5. WalkStreamFiltered and WalkDirs both return exact same set with escaping entries excluded.
	var streamPaths, dirPaths []string
	if err := b.WalkStreamFiltered(ctx, "", WalkOptions{Workers: 2}, func(e FileEntry) error {
		streamPaths = append(streamPaths, e.RelPath)
		return nil
	}); err != nil {
		t.Fatalf("WalkStreamFiltered: %v", err)
	}
	if err := b.WalkDirs(ctx, "", WalkOptions{Workers: 2}, func(_ string, ents []FileEntry) error {
		for _, e := range ents {
			dirPaths = append(dirPaths, e.RelPath)
		}
		return nil
	}); err != nil {
		t.Fatalf("WalkDirs: %v", err)
	}
	slices.Sort(dirPaths)
	if !slices.Equal(streamPaths, dirPaths) || len(streamPaths) != nestedFiles+1 {
		t.Fatalf("walk parity mismatch: stream=%d dirs=%d want=%d", len(streamPaths), len(dirPaths), nestedFiles+1)
	}
}
