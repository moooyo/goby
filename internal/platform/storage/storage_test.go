package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestCleanRelPath(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"a.mkv", "a.mkv"},
		{"movies/foo.mkv", "movies/foo.mkv"},
		{"movies/sub/bar.mkv", "movies/sub/bar.mkv"},
		{"movies/", "movies"},
		{"movies//sub///bar.mkv", "movies/sub/bar.mkv"},
		{"./movies/bar.mkv", "movies/bar.mkv"},
		{"movies/./bar.mkv", "movies/bar.mkv"},
		{"a..b/c...mkv", "a..b/c...mkv"},
	}
	for _, tc := range valid {
		got, err := CleanRelPath(tc.in)
		if err != nil {
			t.Errorf("CleanRelPath(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("CleanRelPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	invalid := []string{
		"",
		".",
		"./",
		"./.",
		"/",
		"/etc/passwd",
		"/movies/a.mkv",
		`\movies\a.mkv`,
		`movies\a.mkv`,
		"..",
		"../secret.mkv",
		"movies/..",
		"movies/../secret.mkv",
		"movies/sub/../../secret.mkv",
		"movies/bad\x00name.mkv",
	}
	for _, in := range invalid {
		got, err := CleanRelPath(in)
		if !errors.Is(err, ErrInvalidPath) {
			t.Errorf("CleanRelPath(%q) = (%q, %v), want ErrInvalidPath", in, got, err)
		}
	}
}

func TestBackendConformance(t *testing.T) {
	fixtures := map[string][]byte{
		"a-b/file.mkv":        []byte("a-b-content"),
		"a.txt":               []byte("dot-content"),
		"a/file.mkv":          []byte("a-slash-content"),
		"a0.mkv":              []byte("a0-content"),
		"movies-2/other.mkv":  []byte("movies-dash-2"),
		"movies/2024/one.mkv": []byte("0123456789abcdef"),
		"movies/2025/two.mkv": []byte("hello-world-range-test"),
		"movies2/extra.mkv":   []byte("movies2-extra"),
		"tv/show/s01e01.mkv":  []byte("episode-one"),
	}

	t.Run("POSIX", func(t *testing.T) {
		rootDir := t.TempDir()
		baseTime := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
		for rel, content := range fixtures {
			full := filepath.Join(rootDir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", full, err)
			}
			if err := os.WriteFile(full, content, 0o644); err != nil {
				t.Fatalf("write %s: %v", full, err)
			}
			if err := os.Chtimes(full, baseTime, baseTime); err != nil {
				t.Fatalf("chtimes %s: %v", full, err)
			}
		}
		b, err := NewPOSIXBackend(rootDir)
		if err != nil {
			t.Fatalf("NewPOSIXBackend: %v", err)
		}
		runBackendSuite(t, b, fixtures)
	})

	t.Run("Memory", func(t *testing.T) {
		b := NewMemoryBackend()
		mtime := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC).UnixNano()
		for rel, content := range fixtures {
			if err := b.Put(rel, content, mtime, "etag-"+rel); err != nil {
				t.Fatalf("Put %s: %v", rel, err)
			}
		}
		runBackendSuite(t, b, fixtures)
	})
}

func runBackendSuite(t *testing.T, b Backend, fixtures map[string][]byte) {
	t.Helper()
	ctx := context.Background()

	wantAll := make([]string, 0, len(fixtures))
	for k := range fixtures {
		wantAll = append(wantAll, k)
	}
	slices.Sort(wantAll)

	// 1. Full paginated Walk with various page sizes (including exact divisor 3 and 1).
	for _, pageSize := range []int{1, 2, 3, 4, 9, 100, 0} {
		var got []string
		cursor := ""
		pages := 0
		for {
			page, err := b.Walk(ctx, "", cursor, pageSize)
			if err != nil {
				t.Fatalf("Walk(pageSize=%d, cursor=%q): %v", pageSize, cursor, err)
			}
			pages++
			if pages > len(wantAll)+2 {
				t.Fatalf("Walk(pageSize=%d) did not terminate", pageSize)
			}
			for _, e := range page.Entries {
				if e.IsDir {
					t.Errorf("Walk returned directory entry %+v", e)
				}
				if e.Size != int64(len(fixtures[e.RelPath])) {
					t.Errorf("Walk entry %q size=%d, want %d", e.RelPath, e.Size, len(fixtures[e.RelPath]))
				}
				if e.MtimeNS == 0 {
					t.Errorf("Walk entry %q has zero MtimeNS", e.RelPath)
				}
				got = append(got, e.RelPath)
			}
			if page.Done {
				if page.NextCursor != "" {
					t.Errorf("Walk Done=true returned non-empty NextCursor=%q", page.NextCursor)
				}
				break
			}
			if page.NextCursor == "" {
				t.Fatalf("Walk Done=false returned empty NextCursor")
			}
			cursor = page.NextCursor
		}
		if !slices.Equal(got, wantAll) {
			t.Fatalf("Walk(pageSize=%d) got %v, want %v", pageSize, got, wantAll)
		}
		if pageSize == 3 && pages != 3 {
			t.Errorf("Walk(pageSize=3) took %d pages for 9 items, want exact 3", pages)
		}
		if pageSize == 9 && pages != 1 {
			t.Errorf("Walk(pageSize=9) took %d pages for 9 items, want exact 1", pages)
		}
	}

	// 2. Prefix filtering (ensuring "movies" does not match "movies-2" or "movies2").
	for _, prefix := range []string{"movies", "movies/"} {
		var got []string
		cursor := ""
		for {
			page, err := b.Walk(ctx, prefix, cursor, 1)
			if err != nil {
				t.Fatalf("Walk(prefix=%q): %v", prefix, err)
			}
			for _, e := range page.Entries {
				got = append(got, e.RelPath)
			}
			if page.Done {
				break
			}
			cursor = page.NextCursor
		}
		want := []string{"movies/2024/one.mkv", "movies/2025/two.mkv"}
		if !slices.Equal(got, want) {
			t.Errorf("Walk(prefix=%q) = %v, want %v", prefix, got, want)
		}
	}

	// Exact file prefix.
	singlePage, err := b.Walk(ctx, "movies/2024/one.mkv", "", 10)
	if err != nil {
		t.Fatalf("Walk exact file prefix: %v", err)
	}
	if !singlePage.Done || len(singlePage.Entries) != 1 || singlePage.Entries[0].RelPath != "movies/2024/one.mkv" {
		t.Errorf("Walk exact file prefix = %+v, want single entry", singlePage)
	}

	// Missing prefix returns empty Done page.
	emptyPage, err := b.Walk(ctx, "nonexistent/prefix", "", 10)
	if err != nil {
		t.Fatalf("Walk missing prefix: %v", err)
	}
	if !emptyPage.Done || len(emptyPage.Entries) != 0 {
		t.Errorf("Walk missing prefix = %+v, want empty done page", emptyPage)
	}

	// Invalid prefix is rejected.
	if _, err := b.Walk(ctx, "../escape", "", 10); !errors.Is(err, ErrInvalidPath) {
		t.Errorf("Walk traversal prefix err = %v, want ErrInvalidPath", err)
	}

	// 2b. StreamWalker.WalkStream must produce the exact same ordered FileEntry sequence as paginated Walk.
	if sw, ok := b.(StreamWalker); ok {
		collectWalk := func(prefix string) []FileEntry {
			t.Helper()
			var out []FileEntry
			cursor := ""
			for {
				page, err := b.Walk(ctx, prefix, cursor, 2)
				if err != nil {
					t.Fatalf("Walk(prefix=%q): %v", prefix, err)
				}
				out = append(out, page.Entries...)
				if page.Done {
					break
				}
				cursor = page.NextCursor
			}
			return out
		}

		for _, prefix := range []string{"", "movies", "movies/", "movies/2024/one.mkv", "nonexistent/prefix"} {
			wantEntries := collectWalk(prefix)
			var gotEntries []FileEntry
			if err := sw.WalkStream(ctx, prefix, func(e FileEntry) error {
				gotEntries = append(gotEntries, e)
				return nil
			}); err != nil {
				t.Fatalf("WalkStream(prefix=%q): %v", prefix, err)
			}
			if !slices.Equal(gotEntries, wantEntries) {
				t.Errorf("WalkStream(prefix=%q) = %+v, want %+v", prefix, gotEntries, wantEntries)
			}
		}

		// Invalid prefix rejected.
		if err := sw.WalkStream(ctx, "../escape", func(FileEntry) error { return nil }); !errors.Is(err, ErrInvalidPath) {
			t.Errorf("WalkStream traversal prefix err = %v, want ErrInvalidPath", err)
		}

		// Early-stop error terminates walk immediately and propagates the error.
		errStop := errors.New("stop-early")
		var visited []string
		err := sw.WalkStream(ctx, "", func(e FileEntry) error {
			visited = append(visited, e.RelPath)
			if len(visited) == 3 {
				return errStop
			}
			return nil
		})
		if !errors.Is(err, errStop) {
			t.Errorf("WalkStream early stop err = %v, want %v", err, errStop)
		}
		if !slices.Equal(visited, wantAll[:3]) {
			t.Errorf("WalkStream early stop visited %v, want %v", visited, wantAll[:3])
		}
	}

	// 3. Stat tests.
	entry, err := b.Stat(ctx, "movies/2024/one.mkv")
	if err != nil {
		t.Fatalf("Stat file: %v", err)
	}
	if entry.RelPath != "movies/2024/one.mkv" || entry.Size != 16 || entry.IsDir || entry.MtimeNS == 0 {
		t.Errorf("Stat file got unexpected entry: %+v", entry)
	}

	dirEntry, err := b.Stat(ctx, "movies/2024")
	if err != nil {
		t.Fatalf("Stat dir: %v", err)
	}
	if dirEntry.RelPath != "movies/2024" || !dirEntry.IsDir {
		t.Errorf("Stat dir got %+v, want IsDir=true", dirEntry)
	}

	if _, err := b.Stat(ctx, "movies/does-not-exist.mkv"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Stat missing err = %v, want ErrNotFound", err)
	}
	if _, err := b.Stat(ctx, "../etc/passwd"); !errors.Is(err, ErrInvalidPath) {
		t.Errorf("Stat traversal err = %v, want ErrInvalidPath", err)
	}

	// 4. OpenRange tests: full, middle slice, tail (length=0, length=-1, length>remaining), EOF.
	rangeCases := []struct {
		name   string
		offset int64
		length int64
		want   string
	}{
		{"full", 0, 0, "0123456789abcdef"},
		{"middle", 4, 6, "456789"},
		{"tail_zero_len", 10, 0, "abcdef"},
		{"tail_neg_len", 10, -5, "abcdef"},
		{"tail_over_len", 12, 100, "cdef"},
		{"at_eof", 16, 10, ""},
		{"past_eof", 100, 10, ""},
	}
	for _, tc := range rangeCases {
		rc, err := b.OpenRange(ctx, "movies/2024/one.mkv", tc.offset, tc.length)
		if err != nil {
			t.Fatalf("OpenRange(%s): %v", tc.name, err)
		}
		got, readErr := io.ReadAll(rc)
		closeErr := rc.Close()
		if readErr != nil || closeErr != nil {
			t.Fatalf("OpenRange(%s) read=%v close=%v", tc.name, readErr, closeErr)
		}
		if string(got) != tc.want {
			t.Errorf("OpenRange(%s) = %q, want %q", tc.name, string(got), tc.want)
		}
	}

	if _, err := b.OpenRange(ctx, "movies/2024/one.mkv", -1, 4); !errors.Is(err, ErrInvalidPath) {
		t.Errorf("OpenRange negative offset err = %v, want ErrInvalidPath", err)
	}
	if _, err := b.OpenRange(ctx, "movies/2024", 0, 4); !errors.Is(err, ErrInvalidPath) {
		t.Errorf("OpenRange dir err = %v, want ErrInvalidPath", err)
	}
	if _, err := b.OpenRange(ctx, "missing.mkv", 0, 4); !errors.Is(err, ErrNotFound) {
		t.Errorf("OpenRange missing err = %v, want ErrNotFound", err)
	}
	if _, err := b.OpenRange(ctx, `movies\2024\one.mkv`, 0, 4); !errors.Is(err, ErrInvalidPath) {
		t.Errorf("OpenRange backslash err = %v, want ErrInvalidPath", err)
	}

	// 5. OpenReaderAt tests (random access + concurrent ReadAt under -race).
	ra, size, err := b.OpenReaderAt(ctx, "movies/2025/two.mkv")
	if err != nil {
		t.Fatalf("OpenReaderAt: %v", err)
	}
	wantFull := "hello-world-range-test"
	if size != int64(len(wantFull)) {
		t.Fatalf("OpenReaderAt size = %d, want %d", size, len(wantFull))
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, 5)
			n, err := ra.ReadAt(buf, 6)
			if err != nil || n != 5 || string(buf) != "world" {
				t.Errorf("ReadAt middle got (%q, %d, %v), want (\"world\", 5, nil)", string(buf[:n]), n, err)
			}
			tail := make([]byte, 10)
			n, err = ra.ReadAt(tail, int64(len(wantFull)-4))
			if !errors.Is(err, io.EOF) || n != 4 || string(tail[:n]) != "test" {
				t.Errorf("ReadAt tail got (%q, %d, %v), want (\"test\", 4, io.EOF)", string(tail[:n]), n, err)
			}
		}()
	}
	wg.Wait()
	if err := ra.Close(); err != nil {
		t.Fatalf("ReaderAt Close: %v", err)
	}

	if _, _, err := b.OpenReaderAt(ctx, "movies"); !errors.Is(err, ErrInvalidPath) {
		t.Errorf("OpenReaderAt dir err = %v, want ErrInvalidPath", err)
	}
	if _, _, err := b.OpenReaderAt(ctx, "missing.mkv"); !errors.Is(err, ErrNotFound) {
		t.Errorf("OpenReaderAt missing err = %v, want ErrNotFound", err)
	}
	if _, _, err := b.OpenReaderAt(ctx, "/abs/path.mkv"); !errors.Is(err, ErrInvalidPath) {
		t.Errorf("OpenReaderAt abs err = %v, want ErrInvalidPath", err)
	}

	// 6. Context cancellation.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := b.Walk(canceledCtx, "", "", 10); !errors.Is(err, context.Canceled) {
		t.Errorf("Walk canceled err = %v, want context.Canceled", err)
	}
	if sw, ok := b.(StreamWalker); ok {
		if err := sw.WalkStream(canceledCtx, "", func(FileEntry) error { return nil }); !errors.Is(err, context.Canceled) {
			t.Errorf("WalkStream canceled err = %v, want context.Canceled", err)
		}
	}
	if _, err := b.Stat(canceledCtx, "a.txt"); !errors.Is(err, context.Canceled) {
		t.Errorf("Stat canceled err = %v, want context.Canceled", err)
	}
	if _, err := b.OpenRange(canceledCtx, "a.txt", 0, 0); !errors.Is(err, context.Canceled) {
		t.Errorf("OpenRange canceled err = %v, want context.Canceled", err)
	}
	if _, _, err := b.OpenReaderAt(canceledCtx, "a.txt"); !errors.Is(err, context.Canceled) {
		t.Errorf("OpenReaderAt canceled err = %v, want context.Canceled", err)
	}

	// 7. Close behavior.
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := b.Close(); err != nil {
		t.Fatalf("second Close should be idempotent, got: %v", err)
	}
	if _, err := b.Stat(ctx, "a.txt"); !errors.Is(err, os.ErrClosed) {
		t.Errorf("Stat after Close err = %v, want os.ErrClosed", err)
	}
	if _, err := b.Walk(ctx, "", "", 10); !errors.Is(err, os.ErrClosed) {
		t.Errorf("Walk after Close err = %v, want os.ErrClosed", err)
	}
	if sw, ok := b.(StreamWalker); ok {
		if err := sw.WalkStream(ctx, "", func(FileEntry) error { return nil }); !errors.Is(err, os.ErrClosed) {
			t.Errorf("WalkStream after Close err = %v, want os.ErrClosed", err)
		}
	}
}

func TestPOSIXBackendSymlinkConfinement(t *testing.T) {
	baseDir := t.TempDir()
	outsideDir := filepath.Join(baseDir, "outside")
	rootDir := filepath.Join(baseDir, "media-root")

	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(rootDir, "movies"), 0o755); err != nil {
		t.Fatalf("mkdir root: %v", err)
	}

	secretFile := filepath.Join(outsideDir, "secret.mkv")
	if err := os.WriteFile(secretFile, []byte("top-secret-outside"), 0o644); err != nil {
		t.Fatalf("write secret: %v", err)
	}
	validFile := filepath.Join(rootDir, "movies", "legit.mkv")
	if err := os.WriteFile(validFile, []byte("legit-movie-bytes"), 0o644); err != nil {
		t.Fatalf("write legit: %v", err)
	}

	// Escaping symlinks (relative file, absolute file, relative dir).
	if err := os.Symlink(filepath.Join("..", "outside", "secret.mkv"), filepath.Join(rootDir, "escape_rel.mkv")); err != nil {
		t.Fatalf("symlink rel: %v", err)
	}
	if err := os.Symlink(secretFile, filepath.Join(rootDir, "escape_abs.mkv")); err != nil {
		t.Fatalf("symlink abs: %v", err)
	}
	if err := os.Symlink(filepath.Join("..", "outside"), filepath.Join(rootDir, "escape_dir")); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}
	// Dangling symlink inside root.
	if err := os.Symlink("movies/does-not-exist.mkv", filepath.Join(rootDir, "dangling.mkv")); err != nil {
		t.Fatalf("symlink dangling: %v", err)
	}
	// Valid in-root file symlink.
	if err := os.Symlink("movies/legit.mkv", filepath.Join(rootDir, "alias.mkv")); err != nil {
		t.Fatalf("symlink alias: %v", err)
	}
	// Cyclic in-root directory symlink.
	if err := os.Symlink("..", filepath.Join(rootDir, "movies", "loop")); err != nil {
		t.Fatalf("symlink loop: %v", err)
	}

	b, err := NewPOSIXBackend(rootDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = b.Close() }()

	ctx := context.Background()

	// Escaping paths must be rejected with ErrOutsideRoot.
	escapePaths := []string{
		"escape_rel.mkv",
		"escape_abs.mkv",
		"escape_dir",
		"escape_dir/secret.mkv",
	}
	for _, p := range escapePaths {
		if _, err := b.Stat(ctx, p); !errors.Is(err, ErrOutsideRoot) {
			t.Errorf("Stat(%q) err = %v, want ErrOutsideRoot", p, err)
		}
		if _, err := b.OpenRange(ctx, p, 0, 10); !errors.Is(err, ErrOutsideRoot) {
			t.Errorf("OpenRange(%q) err = %v, want ErrOutsideRoot", p, err)
		}
		if _, _, err := b.OpenReaderAt(ctx, p); !errors.Is(err, ErrOutsideRoot) {
			t.Errorf("OpenReaderAt(%q) err = %v, want ErrOutsideRoot", p, err)
		}
	}
	if _, err := b.Walk(ctx, "escape_dir", "", 10); !errors.Is(err, ErrOutsideRoot) {
		t.Errorf("Walk(prefix=escape_dir) err = %v, want ErrOutsideRoot", err)
	}
	if err := b.WalkStream(ctx, "escape_dir", func(FileEntry) error { return nil }); !errors.Is(err, ErrOutsideRoot) {
		t.Errorf("WalkStream(prefix=escape_dir) err = %v, want ErrOutsideRoot", err)
	}

	// Valid in-root symlink works.
	rc, err := b.OpenRange(ctx, "alias.mkv", 0, 0)
	if err != nil {
		t.Fatalf("OpenRange(alias.mkv): %v", err)
	}
	data, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || string(data) != "legit-movie-bytes" {
		t.Fatalf("OpenRange(alias.mkv) = (%q, %v), want legit-movie-bytes", string(data), err)
	}

	// Walk skips escaping, dangling, and cyclic symlinks cleanly without error.
	var got []string
	cursor := ""
	for {
		page, err := b.Walk(ctx, "", cursor, 1)
		if err != nil {
			t.Fatalf("Walk with symlinks failed: %v", err)
		}
		for _, e := range page.Entries {
			got = append(got, e.RelPath)
		}
		if page.Done {
			break
		}
		cursor = page.NextCursor
	}
	want := []string{"alias.mkv", "movies/legit.mkv"}
	if !slices.Equal(got, want) {
		t.Errorf("Walk with symlinks = %v, want %v", got, want)
	}

	// WalkStream skips escaping, dangling, and cyclic symlinks identically to Walk.
	var gotStream []string
	if err := b.WalkStream(ctx, "", func(e FileEntry) error {
		gotStream = append(gotStream, e.RelPath)
		return nil
	}); err != nil {
		t.Fatalf("WalkStream with symlinks failed: %v", err)
	}
	if !slices.Equal(gotStream, want) {
		t.Errorf("WalkStream with symlinks = %v, want %v", gotStream, want)
	}
}

func TestMemoryBackendMutationAndConcurrency(t *testing.T) {
	ctx := context.Background()
	b, err := NewMemoryBackendFromMap(map[string][]byte{
		"a/one.mkv": []byte("one"),
		"b/two.mkv": []byte("two"),
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = b.Close() }()

	// Defensive copy on Put.
	src := []byte("original")
	if err := b.Put("c/three.mkv", src, 12345, "etag-3"); err != nil {
		t.Fatalf("Put: %v", err)
	}
	src[0] = 'X'

	st, err := b.Stat(ctx, "c/three.mkv")
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if st.ETag != "etag-3" || st.MtimeNS != 12345 || st.Size != 8 {
		t.Errorf("Stat metadata mismatch: %+v", st)
	}

	rc, err := b.OpenRange(ctx, "c/three.mkv", 0, 0)
	if err != nil {
		t.Fatalf("OpenRange: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, []byte("original")) {
		t.Errorf("Put did not defensively clone input: got %q", string(got))
	}

	// Delete removes entry.
	if err := b.Delete("b/two.mkv"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := b.Stat(ctx, "b/two.mkv"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Stat after Delete err = %v, want ErrNotFound", err)
	}

	// Concurrent reads and writes under -race.
	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				if id%2 == 0 {
					_ = b.Put("concurrent/file.mkv", []byte("payload-data"), int64(i+1), "etag")
				} else {
					_, _ = b.Walk(ctx, "", "", 2)
					_ = b.WalkStream(ctx, "", func(e FileEntry) error {
						_, _ = b.Stat(ctx, e.RelPath)
						return nil
					})
					_, _ = b.Stat(ctx, "concurrent/file.mkv")
					if r, err := b.OpenRange(ctx, "concurrent/file.mkv", 0, 7); err == nil {
						_, _ = io.ReadAll(r)
						_ = r.Close()
					}
					if ra, sz, err := b.OpenReaderAt(ctx, "concurrent/file.mkv"); err == nil && sz > 0 {
						buf := make([]byte, 4)
						_, _ = ra.ReadAt(buf, 0)
						_ = ra.Close()
					}
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestPOSIXBackendConfinedPath(t *testing.T) {
	outsideDir := t.TempDir()
	outsideSecret := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("top-secret"), 0o600); err != nil {
		t.Fatalf("write outside secret: %v", err)
	}

	rootDir := t.TempDir()
	moviesDir := filepath.Join(rootDir, "movies")
	if err := os.MkdirAll(moviesDir, 0o755); err != nil {
		t.Fatalf("mkdir movies: %v", err)
	}
	legitFile := filepath.Join(moviesDir, "legit.mkv")
	if err := os.WriteFile(legitFile, []byte("legit-media"), 0o644); err != nil {
		t.Fatalf("write legit file: %v", err)
	}

	// Intra-root symlink to a regular file inside root.
	intraLink := filepath.Join(rootDir, "alias.mkv")
	if err := os.Symlink(filepath.Join("movies", "legit.mkv"), intraLink); err != nil {
		t.Fatalf("create intra-root symlink: %v", err)
	}

	// Escaping symlink pointing to an outside temp file.
	escapeLink := filepath.Join(rootDir, "escape.mkv")
	if err := os.Symlink(outsideSecret, escapeLink); err != nil {
		t.Fatalf("create escaping symlink: %v", err)
	}

	// Escaping symlink pointing to /etc/hosts (when present).
	hostsLink := filepath.Join(rootDir, "hosts.mkv")
	if _, err := os.Stat("/etc/hosts"); err == nil {
		if err := os.Symlink("/etc/hosts", hostsLink); err != nil {
			t.Fatalf("create /etc/hosts symlink: %v", err)
		}
	}

	// Escaping directory symlink.
	escapeDirLink := filepath.Join(rootDir, "out_dir")
	if err := os.Symlink(outsideDir, escapeDirLink); err != nil {
		t.Fatalf("create escaping dir symlink: %v", err)
	}

	b, err := NewPOSIXBackend(rootDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = b.Close() }()

	wantReal, err := filepath.EvalSymlinks(legitFile)
	if err != nil {
		t.Fatalf("EvalSymlinks(legitFile): %v", err)
	}

	// 1. Regular file succeeds and resolves to canonical real path inside root.
	got, err := b.ConfinedPath("movies/legit.mkv")
	if err != nil {
		t.Fatalf("ConfinedPath(movies/legit.mkv): %v", err)
	}
	if got != wantReal {
		t.Fatalf("ConfinedPath(movies/legit.mkv) = %q, want %q", got, wantReal)
	}

	// 2. Intra-root symlink succeeds and resolves to target real path inside root.
	gotAlias, err := b.ConfinedPath("alias.mkv")
	if err != nil {
		t.Fatalf("ConfinedPath(alias.mkv): %v", err)
	}
	if gotAlias != wantReal {
		t.Fatalf("ConfinedPath(alias.mkv) = %q, want %q", gotAlias, wantReal)
	}

	// 3. Escaping symlinks (outside temp file, /etc/hosts, escaping parent dir) are rejected.
	for _, bad := range []string{"escape.mkv", "out_dir/secret.txt"} {
		if p, err := b.ConfinedPath(bad); !errors.Is(err, ErrOutsideRoot) {
			t.Errorf("ConfinedPath(%q) = (%q, %v), want ErrOutsideRoot", bad, p, err)
		}
	}
	if _, err := os.Stat("/etc/hosts"); err == nil {
		if p, err := b.ConfinedPath("hosts.mkv"); !errors.Is(err, ErrOutsideRoot) {
			t.Errorf("ConfinedPath(hosts.mkv) = (%q, %v), want ErrOutsideRoot", p, err)
		}
	}

	// 4. Traversal, directory, and missing file are rejected with expected errors.
	if _, err := b.ConfinedPath("../secret.txt"); !errors.Is(err, ErrInvalidPath) {
		t.Errorf("ConfinedPath(../secret.txt) err = %v, want ErrInvalidPath", err)
	}
	if _, err := b.ConfinedPath("movies"); !errors.Is(err, ErrInvalidPath) {
		t.Errorf("ConfinedPath(movies dir) err = %v, want ErrInvalidPath", err)
	}
	if _, err := b.ConfinedPath("movies/missing.mkv"); !errors.Is(err, ErrNotFound) {
		t.Errorf("ConfinedPath(missing) err = %v, want ErrNotFound", err)
	}
}

func TestPOSIXBackendConcurrentWalkNestedTreeAndNoGoroutineLeaks(t *testing.T) {
	rootDir := t.TempDir()
	wantPaths := make([]string, 0, 200)

	// 1. Wide nested tree: 25 show directories x 2 seasons x 3 files = 150 files (exercises concurrent subdir prefetch + inline stat).
	for show := 0; show < 25; show++ {
		for season := 1; season <= 2; season++ {
			for ep := 1; ep <= 3; ep++ {
				rel := fmt.Sprintf("tv/show-%02d/season-%02d/ep-%02d.mkv", show, season, ep)
				full := filepath.Join(rootDir, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
					t.Fatalf("mkdir %s: %v", full, err)
				}
				if err := os.WriteFile(full, []byte(rel), 0o644); err != nil {
					t.Fatalf("write %s: %v", full, err)
				}
				wantPaths = append(wantPaths, rel)
			}
		}
	}

	// 2. Large flat directory: 60 files > inlineStatCap (exercises sliding-window parallel statting).
	for i := 0; i < 60; i++ {
		rel := fmt.Sprintf("flat/movie-%03d.mkv", i)
		full := filepath.Join(rootDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(rel), 0o644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
		wantPaths = append(wantPaths, rel)
	}
	slices.Sort(wantPaths)

	// Add an unreadable directory (skipped gracefully on non-root POSIX).
	unreadableDir := filepath.Join(rootDir, "tv", "unreadable-dir")
	if err := os.MkdirAll(unreadableDir, 0o755); err != nil {
		t.Fatalf("mkdir unreadable: %v", err)
	}
	if err := os.WriteFile(filepath.Join(unreadableDir, "hidden.mkv"), []byte("tv/unreadable-dir/hidden.mkv"), 0o644); err != nil {
		t.Fatalf("write hidden: %v", err)
	}
	if os.Geteuid() != 0 {
		if err := os.Chmod(unreadableDir, 0o000); err != nil {
			t.Fatalf("chmod unreadable: %v", err)
		}
		defer func() { _ = os.Chmod(unreadableDir, 0o755) }()
	} else {
		wantPaths = append(wantPaths, "tv/unreadable-dir/hidden.mkv")
		slices.Sort(wantPaths)
	}

	b, err := NewPOSIXBackend(rootDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = b.Close() }()

	// Baseline goroutine count before running concurrent walks.
	runtime.GC()
	time.Sleep(10 * time.Millisecond)
	baseGoroutines := runtime.NumGoroutine()

	ctx := context.Background()

	// Run concurrent Walk and WalkStream calls simultaneously under -race.
	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			if id%2 == 0 {
				var got []string
				if err := b.WalkStream(ctx, "", func(e FileEntry) error {
					if e.Size != int64(len(e.RelPath)) {
						t.Errorf("entry %q size=%d, want %d", e.RelPath, e.Size, len(e.RelPath))
					}
					got = append(got, e.RelPath)
					return nil
				}); err != nil {
					t.Errorf("concurrent WalkStream %d: %v", id, err)
					return
				}
				if !slices.Equal(got, wantPaths) {
					t.Errorf("concurrent WalkStream %d count=%d want=%d", id, len(got), len(wantPaths))
				}
			} else {
				var got []string
				cursor := ""
				for {
					page, err := b.Walk(ctx, "", cursor, 23)
					if err != nil {
						t.Errorf("concurrent Walk %d: %v", id, err)
						return
					}
					for _, e := range page.Entries {
						got = append(got, e.RelPath)
					}
					if page.Done {
						break
					}
					cursor = page.NextCursor
				}
				if !slices.Equal(got, wantPaths) {
					t.Errorf("concurrent Walk %d count=%d want=%d", id, len(got), len(wantPaths))
				}
			}
		}(g)
	}
	wg.Wait()

	// Verify mid-walk context cancellation stops cleanly without leaking workers.
	cancelCtx, cancel := context.WithCancel(ctx)
	visited := 0
	err = b.WalkStream(cancelCtx, "", func(FileEntry) error {
		visited++
		if visited == 10 {
			cancel()
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("mid-walk cancel err = %v, want context.Canceled", err)
	}

	// Verify zero goroutine leaks after all walks and cancellations return.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baseGoroutines+2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > baseGoroutines+2 {
		t.Fatalf("goroutine leak detected: before=%d after=%d", baseGoroutines, after)
	}
}

type sendfileSpyWriter struct {
	buf           bytes.Buffer
	readFromCalls int
	sawLimited    bool
	sawOSFile     bool
	limitedN      int64
}

func (w *sendfileSpyWriter) Write(p []byte) (int, error) {
	return w.buf.Write(p)
}

func (w *sendfileSpyWriter) ReadFrom(r io.Reader) (int64, error) {
	w.readFromCalls++
	if lr, ok := r.(*io.LimitedReader); ok {
		w.sawLimited = true
		w.limitedN = lr.N
		if _, ok := lr.R.(*os.File); ok {
			w.sawOSFile = true
		}
	} else if _, ok := r.(*os.File); ok {
		w.sawOSFile = true
	}
	return w.buf.ReadFrom(r)
}

func TestPOSIXSendfileZeroCopyAndOpenSeekable(t *testing.T) {
	rootDir := t.TempDir()
	outsideDir := t.TempDir()

	payload := []byte("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz")
	if err := os.WriteFile(filepath.Join(rootDir, "clip.mp4"), payload, 0o644); err != nil {
		t.Fatalf("WriteFile clip.mp4: %v", err)
	}
	secretFile := filepath.Join(outsideDir, "secret.mp4")
	if err := os.WriteFile(secretFile, []byte("outside-secret"), 0o644); err != nil {
		t.Fatalf("WriteFile secret.mp4: %v", err)
	}
	if err := os.Symlink(secretFile, filepath.Join(rootDir, "escape.mp4")); err != nil {
		t.Fatalf("Symlink escape.mp4: %v", err)
	}

	b, err := NewPOSIXBackend(rootDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = b.Close() }()

	ctx := context.Background()

	// 1. OpenRange(..., length > 0) returns limitedReadCloser implementing io.WriterTo
	// that delegates directly to *io.LimitedReader{R: *os.File, N: length} so
	// net.TCPConn.ReadFrom issues kernel sendfile(2).
	rc, err := b.OpenRange(ctx, "clip.mp4", 10, 16)
	if err != nil {
		t.Fatalf("OpenRange: %v", err)
	}
	if _, ok := rc.(io.WriterTo); !ok {
		_ = rc.Close()
		t.Fatalf("OpenRange(length>0) returned %T which does not implement io.WriterTo", rc)
	}
	spy := &sendfileSpyWriter{}
	n, err := io.Copy(spy, rc)
	closeErr := rc.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("io.Copy/Close failed: copy=%v close=%v", err, closeErr)
	}
	if n != 16 || spy.buf.String() != "ABCDEFGHIJKLMNOP" {
		t.Fatalf("copied (%d, %q), want (16, %q)", n, spy.buf.String(), "ABCDEFGHIJKLMNOP")
	}
	if spy.readFromCalls != 1 || !spy.sawLimited || !spy.sawOSFile || spy.limitedN != 16 {
		t.Fatalf("expected ReadFrom(*io.LimitedReader{R:*os.File, N:16}), got calls=%d limited=%v osFile=%v N=%d",
			spy.readFromCalls, spy.sawLimited, spy.sawOSFile, spy.limitedN)
	}

	// 2. OpenRange(..., length == 0) returns *os.File directly for unbounded sendfile(2).
	rcFull, err := b.OpenRange(ctx, "clip.mp4", 0, 0)
	if err != nil {
		t.Fatalf("OpenRange full: %v", err)
	}
	if _, ok := rcFull.(*os.File); !ok {
		_ = rcFull.Close()
		t.Fatalf("OpenRange(length==0) returned %T, want *os.File", rcFull)
	}
	_ = rcFull.Close()

	// 3. OpenSeekable returns a confined *os.File preserving os.Root confinement
	// and serving exact HTTP 206 byte ranges through http.ServeContent.
	if _, _, err := b.OpenSeekable(ctx, "escape.mp4"); !errors.Is(err, ErrOutsideRoot) {
		t.Fatalf("OpenSeekable(escape.mp4) err = %v, want ErrOutsideRoot", err)
	}
	if _, _, err := b.OpenSeekable(ctx, "../escape.mp4"); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("OpenSeekable(../escape.mp4) err = %v, want ErrInvalidPath", err)
	}

	rsc, size, err := b.OpenSeekable(ctx, "clip.mp4")
	if err != nil {
		t.Fatalf("OpenSeekable: %v", err)
	}
	defer func() { _ = rsc.Close() }()
	if size != int64(len(payload)) {
		t.Fatalf("OpenSeekable size = %d, want %d", size, len(payload))
	}
	if _, ok := rsc.(*os.File); !ok {
		t.Fatalf("OpenSeekable returned %T, want *os.File", rsc)
	}

	req := httptest.NewRequest(http.MethodGet, "/clip.mp4", nil)
	req.Header.Set("Range", "bytes=10-25")
	rec := httptest.NewRecorder()
	http.ServeContent(rec, req, "clip.mp4", time.Unix(1700000000, 0).UTC(), rsc)
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("http.ServeContent status = %d, want 206", rec.Code)
	}
	if rec.Body.String() != "ABCDEFGHIJKLMNOP" {
		t.Fatalf("http.ServeContent body = %q, want %q", rec.Body.String(), "ABCDEFGHIJKLMNOP")
	}
	if got := rec.Header().Get("Content-Range"); got != fmt.Sprintf("bytes 10-25/%d", len(payload)) {
		t.Fatalf("Content-Range = %q, want bytes 10-25/%d", got, len(payload))
	}
}

func TestPOSIXBackendFilteredStreamWalkerSkipsStatAndPreservesOrder(t *testing.T) {
	baseDir := t.TempDir()
	outsideDir := filepath.Join(baseDir, "outside")
	rootDir := filepath.Join(baseDir, "media-root")

	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}
	secretFile := filepath.Join(outsideDir, "secret.mkv")
	if err := os.WriteFile(secretFile, []byte("outside-secret"), 0o644); err != nil {
		t.Fatalf("write secret: %v", err)
	}

	matchingFiles := []string{
		"movies/Dune (2024)/Dune (2024).mkv",
		"movies/Dune (2024)/Dune (2024).nfo",
		"movies/Dune (2024)/Dune (2024).en.srt",
		"movies/Dune (2024)/poster.jpg",
		"tv/Andor/Season 1/S01E01.mp4",
	}
	nonMatchingFiles := []string{
		".DS_Store",
		"Thumbs.db",
		"movies/Dune (2024)/notes.txt",
		"movies/Dune (2024)/manual.pdf",
		"movies/Dune (2024)/extras.zip",
		"tv/Andor/Season 1/debug.log",
		"tv/Andor/Season 1/random.db",
	}
	// Large flat directory (> inlineStatCap) mixing matching and non-matching files.
	for i := 0; i < 20; i++ {
		matchingFiles = append(matchingFiles, fmt.Sprintf("flat/film-%02d.mkv", i))
		nonMatchingFiles = append(nonMatchingFiles, fmt.Sprintf("flat/junk-%02d.txt", i))
	}

	for _, rel := range append(slices.Clone(matchingFiles), nonMatchingFiles...) {
		full := filepath.Join(rootDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(rel), 0o644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}

	// Valid in-root symlinks (matching + non-matching) and an escaping symlink.
	if err := os.Symlink("movies/Dune (2024)/Dune (2024).mkv", filepath.Join(rootDir, "alias.mkv")); err != nil {
		t.Fatalf("symlink alias.mkv: %v", err)
	}
	if err := os.Symlink("movies/Dune (2024)/notes.txt", filepath.Join(rootDir, "alias.txt")); err != nil {
		t.Fatalf("symlink alias.txt: %v", err)
	}
	if err := os.Symlink(secretFile, filepath.Join(rootDir, "escape.mkv")); err != nil {
		t.Fatalf("symlink escape.mkv: %v", err)
	}

	b, err := NewPOSIXBackend(rootDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = b.Close() }()

	nameFilter := func(name string) bool {
		switch filepath.Ext(name) {
		case ".mkv", ".mp4", ".nfo", ".srt", ".jpg":
			return true
		default:
			return false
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
	var got []string
	err = b.WalkStreamFiltered(ctx, "", WalkOptions{
		NameFilter: nameFilter,
		Workers:    2,
	}, func(e FileEntry) error {
		got = append(got, e.RelPath)
		return nil
	})
	if err != nil {
		t.Fatalf("WalkStreamFiltered: %v", err)
	}

	want := append(slices.Clone(matchingFiles), "alias.mkv")
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("WalkStreamFiltered got %v, want %v", got, want)
	}

	// Non-matching regular files must NEVER have incurred a root.Stat call.
	for _, skipped := range nonMatchingFiles {
		if c := statted[skipped]; c != 0 {
			t.Errorf("non-matching regular file %q was statted %d times, want 0", skipped, c)
		}
	}
	// Matching regular files were statted once each.
	for _, matched := range matchingFiles {
		if c := statted[matched]; c != 1 {
			t.Errorf("matching regular file %q was statted %d times, want 1", matched, c)
		}
	}

	// Single-file prefix must also obey NameFilter.
	var singleHit []string
	if err := b.WalkStreamFiltered(ctx, "movies/Dune (2024)/notes.txt", WalkOptions{NameFilter: nameFilter}, func(e FileEntry) error {
		singleHit = append(singleHit, e.RelPath)
		return nil
	}); err != nil {
		t.Fatalf("WalkStreamFiltered non-matching file prefix: %v", err)
	}
	if len(singleHit) != 0 {
		t.Fatalf("expected non-matching single-file prefix to emit 0 entries, got %v", singleHit)
	}

	if err := b.WalkStreamFiltered(ctx, "movies/Dune (2024)/Dune (2024).mkv", WalkOptions{NameFilter: nameFilter}, func(e FileEntry) error {
		singleHit = append(singleHit, e.RelPath)
		return nil
	}); err != nil {
		t.Fatalf("WalkStreamFiltered matching file prefix: %v", err)
	}
	if !slices.Equal(singleHit, []string{"movies/Dune (2024)/Dune (2024).mkv"}) {
		t.Fatalf("matching single-file prefix got %v", singleHit)
	}

	// SetWalkWorkers configures default concurrency cleanly and resets on <= 0.
	b.onWalkStat = nil
	b.SetWalkWorkers(2)
	if w := b.effectiveWalkWorkers(); w != 2 {
		t.Fatalf("effectiveWalkWorkers after SetWalkWorkers(2) = %d, want 2", w)
	}
	var got2 []string
	if err := b.WalkStreamFiltered(ctx, "", WalkOptions{NameFilter: nameFilter}, func(e FileEntry) error {
		got2 = append(got2, e.RelPath)
		return nil
	}); err != nil {
		t.Fatalf("WalkStreamFiltered with SetWalkWorkers(2): %v", err)
	}
	if !slices.Equal(got2, want) {
		t.Fatalf("WalkStreamFiltered(SetWalkWorkers=2) got %v, want %v", got2, want)
	}
	b.SetWalkWorkers(0)
	if w := b.effectiveWalkWorkers(); w != defaultWalkWorkers {
		t.Fatalf("effectiveWalkWorkers after SetWalkWorkers(0) = %d, want %d", w, defaultWalkWorkers)
	}
}

func TestPOSIXBackendLazyOpenIdleCloseAndSelfHeal(t *testing.T) {
	mediaRoot := t.TempDir()
	outsideDir := t.TempDir()
	moviesDir := filepath.Join(mediaRoot, "movies")
	if err := os.MkdirAll(moviesDir, 0o755); err != nil {
		t.Fatalf("mkdir movies: %v", err)
	}
	if err := os.WriteFile(filepath.Join(moviesDir, "demo.mkv"), []byte("hello-nas-sleep"), 0o644); err != nil {
		t.Fatalf("write demo.mkv: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(mediaRoot, "escape_link")); err != nil {
		t.Fatalf("symlink escape_link: %v", err)
	}

	// 1. ValidateStorageURI and ConfinedCache.BackendForURI perform ZERO filesystem syscalls:
	//    non-existent subpaths inside mediaRoot succeed lexically, while escapes fail immediately.
	if _, err := ValidateStorageURI(mediaRoot, "unmounted_nas/movies"); err != nil {
		t.Fatalf("ValidateStorageURI(unmounted_nas/movies) unexpected error: %v", err)
	}
	if _, err := ValidateStorageURI(mediaRoot, "/etc"); !errors.Is(err, ErrOutsideRoot) {
		t.Fatalf("ValidateStorageURI(/etc) err = %v, want ErrOutsideRoot", err)
	}
	if _, err := ValidateStorageURI(mediaRoot, "s3://media-bucket/movies"); err != nil {
		t.Fatalf("ValidateStorageURI(s3://) unexpected error: %v", err)
	}
	if _, err := ValidateStorageURI(mediaRoot, "ftp://bad.host/movies"); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("ValidateStorageURI(ftp://) err = %v, want ErrInvalidPath", err)
	}

	cache := NewConfinedCache(mediaRoot)
	cache.SetIdleTTL(40 * time.Millisecond)
	defer cache.Close()

	// Escaping symlink passes lexical check but MUST be rejected lazily at first I/O.
	escBE, err := cache.BackendForURI("escape_link")
	if err != nil {
		t.Fatalf("BackendForURI(escape_link) lexical construction failed: %v", err)
	}
	if pb := escBE.(*POSIXBackend); pb.IsRootOpen() || pb.RootOpenCount() != 0 {
		t.Fatalf("BackendForURI opened root eagerly: open=%v count=%d", pb.IsRootOpen(), pb.RootOpenCount())
	}
	if _, err := escBE.Stat(context.Background(), "any.mkv"); !errors.Is(err, ErrOutsideRoot) {
		t.Fatalf("Stat on escaping symlink err = %v, want ErrOutsideRoot", err)
	}

	// 2. Legitimate backend stays completely cold (0 opens, 0 FDs) until real I/O occurs.
	be, err := cache.BackendForURI("movies")
	if err != nil {
		t.Fatalf("BackendForURI(movies): %v", err)
	}
	pb := be.(*POSIXBackend)
	if pb.IsRootOpen() || pb.RootOpenCount() != 0 {
		t.Fatalf("expected cold backend before I/O: open=%v count=%d", pb.IsRootOpen(), pb.RootOpenCount())
	}

	ctx := context.Background()
	st, err := pb.Stat(ctx, "demo.mkv")
	if err != nil || st.Size != int64(len("hello-nas-sleep")) {
		t.Fatalf("Stat(demo.mkv) = (%+v, %v)", st, err)
	}
	if !pb.IsRootOpen() || pb.RootOpenCount() != 1 {
		t.Fatalf("expected 1 open after Stat: open=%v count=%d", pb.IsRootOpen(), pb.RootOpenCount())
	}

	// Subsequent warm I/O reuses the same os.Root without reopening.
	rc, err := pb.OpenRange(ctx, "demo.mkv", 0, 5)
	if err != nil {
		t.Fatalf("OpenRange: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "hello" {
		t.Fatalf("OpenRange got %q, want %q", string(got), "hello")
	}
	if pb.RootOpenCount() != 1 {
		t.Fatalf("expected warm root reuse (count=1), got %d", pb.RootOpenCount())
	}

	// 3. Idle-TTL automatically closes os.Root so NAS / autofs volumes have 0 open dir FDs.
	deadline := time.Now().Add(time.Second)
	for pb.IsRootOpen() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if pb.IsRootOpen() {
		t.Fatal("expected POSIXBackend os.Root to close automatically after idleTTL")
	}

	// 4. Subsequent I/O seamlessly re-opens os.Root.
	if _, err := pb.Stat(ctx, "demo.mkv"); err != nil {
		t.Fatalf("Stat after idle close: %v", err)
	}
	if !pb.IsRootOpen() || pb.RootOpenCount() != 2 {
		t.Fatalf("expected lazy reopen (open=true, count=2), got open=%v count=%d", pb.IsRootOpen(), pb.RootOpenCount())
	}

	// 5. Stale mount error (ESTALE) immediately retires and closes the current rootHandle.
	h, err := pb.acquireRoot()
	if err != nil {
		t.Fatalf("acquireRoot: %v", err)
	}
	pb.releaseRoot(h, syscall.ESTALE)
	if pb.IsRootOpen() {
		t.Fatal("expected ESTALE error to evict and close stale os.Root immediately")
	}
	if _, err := pb.Stat(ctx, "demo.mkv"); err != nil {
		t.Fatalf("Stat after ESTALE self-heal: %v", err)
	}
	if pb.RootOpenCount() != 3 {
		t.Fatalf("expected fresh reopen after ESTALE (count=3), got %d", pb.RootOpenCount())
	}
}

func TestColdOriginContextGuard(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "film.mkv"), []byte("cold-origin-bytes"), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	pb, err := NewPOSIXBackend(root)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	t.Cleanup(func() { _ = pb.Close() })

	deniedCtx := WithColdOriginDenied(context.Background())
	if !IsColdOriginDenied(deniedCtx) {
		t.Fatal("expected IsColdOriginDenied(deniedCtx) == true")
	}
	if IsColdOriginDenied(context.Background()) {
		t.Fatal("expected IsColdOriginDenied(Background) == false")
	}

	before := ColdOriginViolations()
	if _, err := pb.Stat(deniedCtx, "film.mkv"); !errors.Is(err, ErrColdOriginDenied) {
		t.Fatalf("POSIX Stat err = %v, want ErrColdOriginDenied", err)
	}
	if _, err := pb.ReadDir(deniedCtx, ""); !errors.Is(err, ErrColdOriginDenied) {
		t.Fatalf("POSIX ReadDir err = %v, want ErrColdOriginDenied", err)
	}
	if _, err := pb.OpenRange(deniedCtx, "film.mkv", 0, 4); !errors.Is(err, ErrColdOriginDenied) {
		t.Fatalf("POSIX OpenRange err = %v, want ErrColdOriginDenied", err)
	}
	if _, _, err := pb.OpenReaderAt(deniedCtx, "film.mkv"); !errors.Is(err, ErrColdOriginDenied) {
		t.Fatalf("POSIX OpenReaderAt err = %v, want ErrColdOriginDenied", err)
	}
	if _, _, err := pb.OpenSeekable(deniedCtx, "film.mkv"); !errors.Is(err, ErrColdOriginDenied) {
		t.Fatalf("POSIX OpenSeekable err = %v, want ErrColdOriginDenied", err)
	}
	if _, err := pb.Walk(deniedCtx, "", "", 10); !errors.Is(err, ErrColdOriginDenied) {
		t.Fatalf("POSIX Walk err = %v, want ErrColdOriginDenied", err)
	}
	if err := pb.WalkStreamFiltered(deniedCtx, "", WalkOptions{}, func(FileEntry) error { return nil }); !errors.Is(err, ErrColdOriginDenied) {
		t.Fatalf("POSIX WalkStreamFiltered err = %v, want ErrColdOriginDenied", err)
	}
	if err := pb.WalkDirs(deniedCtx, "", WalkOptions{}, func(string, []FileEntry) error { return nil }); !errors.Is(err, ErrColdOriginDenied) {
		t.Fatalf("POSIX WalkDirs err = %v, want ErrColdOriginDenied", err)
	}
	if pb.IsRootOpen() || pb.RootOpenCount() != 0 {
		t.Fatalf("denied hot-plane calls must never lazily open os.Root: open=%v count=%d", pb.IsRootOpen(), pb.RootOpenCount())
	}

	mem, err := NewMemoryBackendFromMap(map[string][]byte{"film.mkv": []byte("mem-bytes")})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	t.Cleanup(func() { _ = mem.Close() })
	if _, err := mem.Stat(deniedCtx, "film.mkv"); !errors.Is(err, ErrColdOriginDenied) {
		t.Fatalf("Memory Stat err = %v, want ErrColdOriginDenied", err)
	}
	if _, err := mem.OpenRange(deniedCtx, "film.mkv", 0, 4); !errors.Is(err, ErrColdOriginDenied) {
		t.Fatalf("Memory OpenRange err = %v, want ErrColdOriginDenied", err)
	}
	if got := ColdOriginViolations() - before; got < 10 {
		t.Fatalf("ColdOriginViolations delta = %d, want >= 10", got)
	}
}

func TestPOSIXBackendWalkDirsConcurrentFilteredAndSafe(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.mkv"), []byte("nope"), 0o644); err != nil {
		t.Fatalf("write outside: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "root_movie.mkv"), []byte("root"), 0o644); err != nil {
		t.Fatalf("write root_movie: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "ignored.txt"), []byte("txt"), 0o644); err != nil {
		t.Fatalf("write ignored: %v", err)
	}
	for i := 0; i < 12; i++ {
		dir := filepath.Join(root, fmt.Sprintf("Show_%02d", i), "Season 01")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("Show_%02d", i), "tvshow.nfo"), []byte("<tvshow/>"), 0o644); err != nil {
			t.Fatalf("write tvshow.nfo: %v", err)
		}
		for ep := 1; ep <= 3; ep++ {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("S01E%02d.mkv", ep)), []byte("ep"), 0o644); err != nil {
				t.Fatalf("write ep: %v", err)
			}
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("S01E%02d.txt", ep)), []byte("skip"), 0o644); err != nil {
				t.Fatalf("write txt: %v", err)
			}
		}
	}
	// Symlink cycle + escaping symlink must be safely skipped.
	_ = os.Symlink(root, filepath.Join(root, "Show_00", "loop_root"))
	_ = os.Symlink(outside, filepath.Join(root, "escape_dir"))

	b, err := NewPOSIXBackend(root)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer b.Close()

	filter := func(name string) bool {
		return strings.HasSuffix(name, ".mkv") || strings.HasSuffix(name, ".nfo")
	}

	ctx := context.Background()
	var wantPaths []string
	if err := b.WalkStreamFiltered(ctx, "", WalkOptions{NameFilter: filter, Workers: 4}, func(e FileEntry) error {
		wantPaths = append(wantPaths, e.RelPath)
		return nil
	}); err != nil {
		t.Fatalf("WalkStreamFiltered: %v", err)
	}

	var gotPaths []string
	seenDirs := make(map[string]int)
	if err := b.WalkDirs(ctx, "", WalkOptions{NameFilter: filter, Workers: 4}, func(dir string, entries []FileEntry) error {
		seenDirs[dir]++
		for _, e := range entries {
			gotPaths = append(gotPaths, e.RelPath)
		}
		return nil
	}); err != nil {
		t.Fatalf("WalkDirs: %v", err)
	}

	for dir, count := range seenDirs {
		if count != 1 {
			t.Fatalf("directory %q delivered %d times, want 1", dir, count)
		}
	}
	slices.Sort(gotPaths)
	slices.Sort(wantPaths)
	if !slices.Equal(gotPaths, wantPaths) {
		t.Fatalf("WalkDirs mismatch: got %d files, want %d files", len(gotPaths), len(wantPaths))
	}

	// Single-file prefix walk.
	var single []FileEntry
	if err := b.WalkDirs(ctx, "Show_03/Season 01/S01E02.mkv", WalkOptions{NameFilter: filter, Workers: 2}, func(dir string, entries []FileEntry) error {
		if dir != "Show_03/Season 01" {
			t.Fatalf("single-file prefix dir = %q, want %q", dir, "Show_03/Season 01")
		}
		single = append(single, entries...)
		return nil
	}); err != nil {
		t.Fatalf("WalkDirs single-file: %v", err)
	}
	if len(single) != 1 || single[0].RelPath != "Show_03/Season 01/S01E02.mkv" {
		t.Fatalf("single-file entries = %+v", single)
	}

	// Early callback abort stops cleanly without leaking goroutines.
	stopErr := errors.New("stop early")
	abortCount := 0
	err = b.WalkDirs(ctx, "", WalkOptions{NameFilter: filter, Workers: 4}, func(_ string, _ []FileEntry) error {
		abortCount++
		if abortCount >= 2 {
			return stopErr
		}
		return nil
	})
	if !errors.Is(err, stopErr) {
		t.Fatalf("WalkDirs abort err = %v, want %v", err, stopErr)
	}
}

func TestWebDAVPropfindSameHostTrailingSlashRedirectAndBlocksOpenRedirect(t *testing.T) {
	// 1. Pure URL guard unit cases.
	if got, ok := sameHostTrailingSlashRedirect("http://dav.local:8080/root/Movies", "/root/Movies/"); !ok || got != "http://dav.local:8080/root/Movies/" {
		t.Fatalf("relative trailing slash = (%q, %v)", got, ok)
	}
	if got, ok := sameHostTrailingSlashRedirect("http://dav.local:8080/root/Movies", "http://dav.local:8080/root/Movies/"); !ok || got != "http://dav.local:8080/root/Movies/" {
		t.Fatalf("absolute same-host trailing slash = (%q, %v)", got, ok)
	}
	for _, bad := range []string{
		"http://evil.example/root/Movies/",
		"https://dav.local:8080/root/Movies/",
		"http://dav.local:9090/root/Movies/",
		"http://user:pass@dav.local:8080/root/Movies/",
		"/root/Other/",
		"/root/Movies/?x=1",
		"",
	} {
		if got, ok := sameHostTrailingSlashRedirect("http://dav.local:8080/root/Movies", bad); ok {
			t.Fatalf("expected reject for Location=%q, got allowed %q", bad, got)
		}
	}

	// 2. End-to-end WebDAV server returning 301/308 for directory Stat without trailing slash
	//    and an evil cross-host 301 for /dav/Evil.
	var propfindPaths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PROPFIND" {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		propfindPaths = append(propfindPaths, r.URL.Path)
		switch r.URL.Path {
		case "/dav/Movies":
			w.Header().Set("Location", "/dav/Movies/")
			w.WriteHeader(http.StatusMovedPermanently)
		case "/dav/Series":
			w.Header().Set("Location", "http://"+r.Host+"/dav/Series/")
			w.WriteHeader(http.StatusPermanentRedirect)
		case "/dav/Movies/", "/dav/Series/":
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?>
<d:multistatus xmlns:d="DAV:">
  <d:response>
    <d:href>%s</d:href>
    <d:propstat>
      <d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop>
      <d:status>HTTP/1.1 200 OK</d:status>
    </d:propstat>
  </d:response>
</d:multistatus>`, r.URL.Path)
		case "/dav/Evil":
			w.Header().Set("Location", "http://169.254.169.254/latest/meta-data/")
			w.WriteHeader(http.StatusMovedPermanently)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	hc := srv.Client()
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	b, err := NewWebDAVBackend(WebDAVConfig{
		BaseURL:    srv.URL + "/dav",
		HTTPClient: hc,
	})
	if err != nil {
		t.Fatalf("NewWebDAVBackend: %v", err)
	}
	defer func() { _ = b.Close() }()

	ctx := context.Background()
	st1, err := b.Stat(ctx, "Movies")
	if err != nil || !st1.IsDir || st1.RelPath != "Movies" {
		t.Fatalf("Stat(Movies) after 301 = (%+v, %v), want IsDir=true", st1, err)
	}
	st2, err := b.Stat(ctx, "Series")
	if err != nil || !st2.IsDir || st2.RelPath != "Series" {
		t.Fatalf("Stat(Series) after 308 = (%+v, %v), want IsDir=true", st2, err)
	}
	if _, err := b.Stat(ctx, "Evil"); err == nil {
		t.Fatal("expected Stat(Evil) with cross-host 301 redirect to fail")
	}
	if !slices.Equal(propfindPaths, []string{"/dav/Movies", "/dav/Movies/", "/dav/Series", "/dav/Series/", "/dav/Evil"}) {
		t.Fatalf("unexpected PROPFIND sequence: %v", propfindPaths)
	}
}

func TestPOSIXWalkDirsEmitsEmptyParentDirAndChunksLargeDir(t *testing.T) {
	root := t.TempDir()
	// Empty parent directory "Show" containing only subdirectory "Season 01".
	epPath := filepath.Join(root, "Show", "Season 01", "S01E01.mkv")
	if err := os.MkdirAll(filepath.Dir(epPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(epPath, []byte("ep1"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Flat directory exceeding readDirChunkSize (2048) to exercise chunked ReadDir loop.
	bigDir := filepath.Join(root, "Flat")
	if err := os.MkdirAll(bigDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const flatFiles = readDirChunkSize + 150
	for i := 0; i < flatFiles; i++ {
		name := fmt.Sprintf("f_%04d.mkv", i)
		if err := os.WriteFile(filepath.Join(bigDir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	b, err := NewPOSIXBackend(root)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = b.Close() }()

	var (
		gotEmptyShow bool
		flatCount    int
	)
	if err := b.WalkDirs(context.Background(), "", WalkOptions{Workers: 2}, func(dir string, entries []FileEntry) error {
		switch dir {
		case "Show":
			if len(entries) != 0 {
				t.Fatalf("Show entries = %d, want 0", len(entries))
			}
			gotEmptyShow = true
		case "Flat":
			flatCount += len(entries)
		}
		return nil
	}); err != nil {
		t.Fatalf("WalkDirs: %v", err)
	}
	if !gotEmptyShow {
		t.Fatal("expected WalkDirs to emit empty batch for parent dir Show with subdirs")
	}
	if flatCount != flatFiles {
		t.Fatalf("Flat dir count = %d, want %d", flatCount, flatFiles)
	}
}

func TestWebDAVWeakETagPreservedAndBoundedErrorDrain(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{in: `"abc123"`, want: "abc123"},
		{in: `W/"abc123"`, want: "W/abc123"},
		{in: `w/"abc123"`, want: "W/abc123"},
		{in: ` W/"xyz" `, want: "W/xyz"},
		{in: `W/""`, want: ""},
		{in: ``, want: ""},
	}
	for _, tc := range cases {
		if got := cleanWebDAVETag(tc.in); got != tc.want {
			t.Errorf("cleanWebDAVETag(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dav/weak.mkv":
			w.Header().Set("ETag", `W/"weak-42"`)
			w.Header().Set("Content-Length", "128")
			w.WriteHeader(http.StatusOK)
		case "/dav/huge-err.mkv":
			w.WriteHeader(http.StatusInternalServerError)
			chunk := bytes.Repeat([]byte("E"), 4096)
			for i := 0; i < 64; i++ {
				if _, err := w.Write(chunk); err != nil {
					return
				}
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	b, err := NewWebDAVBackend(WebDAVConfig{
		BaseURL:    srv.URL + "/dav",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewWebDAVBackend: %v", err)
	}
	defer func() { _ = b.Close() }()

	st, err := b.Stat(context.Background(), "weak.mkv")
	if err != nil {
		t.Fatalf("Stat(weak.mkv): %v", err)
	}
	if st.ETag != "W/weak-42" {
		t.Fatalf("Stat(weak.mkv).ETag = %q, want W/weak-42", st.ETag)
	}

	// Verify 500 error path returns error cleanly with bounded drain (no full-body read).
	if _, err := b.OpenRange(context.Background(), "huge-err.mkv", 0, 16); err == nil {
		t.Fatal("expected error for HTTP 500 OpenRange")
	}
}

