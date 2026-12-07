package storagepaths

import (
	"errors"
	"strings"
	"sync"
	"testing"
)

func TestWithinAndOverlap(t *testing.T) {
	cases := []struct {
		parent  string
		child   string
		within  bool
		overlap bool
	}{
		{"/media", "/media", true, true},
		{"/media", "/media/movies", true, true},
		{"/media", "/media/movies/nested/file.mkv", true, true},
		{"/media", "/media-extra", false, false},
		{"/media/movies", "/media", false, true},
		{"/media/movies", "/media/tv", false, false},
		{"/", "/media", true, true},
	}
	for _, tc := range cases {
		if got := Within(tc.parent, tc.child); got != tc.within {
			t.Errorf("Within(%q, %q) = %v, want %v", tc.parent, tc.child, got, tc.within)
		}
		if got := Overlap(tc.parent, tc.child); got != tc.overlap {
			t.Errorf("Overlap(%q, %q) = %v, want %v", tc.parent, tc.child, got, tc.overlap)
		}
		if got := Overlap(tc.child, tc.parent); got != tc.overlap {
			t.Errorf("Overlap(%q, %q) symmetry = %v, want %v", tc.child, tc.parent, got, tc.overlap)
		}
	}
}

func TestHasTraversal(t *testing.T) {
	yes := []string{"..", "../a", "a/../b", "a/..", `a\..\b`, `..\x`, `/media/../etc`}
	for _, p := range yes {
		if !HasTraversal(p) {
			t.Errorf("HasTraversal(%q) = false, want true", p)
		}
	}
	no := []string{"", ".", "./a", "/media/movies", "a..b", "..hidden", "dir/file...mkv", `a\b`}
	for _, p := range no {
		if HasTraversal(p) {
			t.Errorf("HasTraversal(%q) = true, want false", p)
		}
	}
}

func TestValidAbsoluteAndStorageDirectoryPaths(t *testing.T) {
	tooLong := "/" + strings.Repeat("a", MaxPathBytes)
	validAbs := []string{"/", "/media", "/media/movies", "/media/movies/"}
	for _, p := range validAbs {
		if !ValidAbsoluteMediaPath(p) {
			t.Errorf("ValidAbsoluteMediaPath(%q) = false, want true", p)
		}
	}
	invalidAbs := []string{"", "   ", "relative/path", "/media/../etc", "/media/bad\x00path", tooLong}
	for _, p := range invalidAbs {
		if ValidAbsoluteMediaPath(p) {
			t.Errorf("ValidAbsoluteMediaPath(%q) = true, want false", p)
		}
	}

	validStorage := []string{"/", "/media", "/media/movies"}
	for _, p := range validStorage {
		if !ValidStorageDirectoryPath(p) {
			t.Errorf("ValidStorageDirectoryPath(%q) = false, want true", p)
		}
	}
	invalidStorage := []string{"", "media/movies", "/media/movies/", "/media//movies", "/media/./movies", "/media/../etc", "/media/\x00", tooLong}
	for _, p := range invalidStorage {
		if ValidStorageDirectoryPath(p) {
			t.Errorf("ValidStorageDirectoryPath(%q) = true, want false", p)
		}
	}
}

func TestNormalizeRootRelative(t *testing.T) {
	if got := NormalizeRootRelative("/media", "/media", ""); got != "." {
		t.Fatalf("NormalizeRootRelative anchor empty = %q, want \".\"", got)
	}
	if got := NormalizeRootRelative("/media/movies", "/media", ""); got != "" {
		t.Fatalf("NormalizeRootRelative mismatched empty = %q, want \"\"", got)
	}
	if got := NormalizeRootRelative("/media/movies", "/media", "movies"); got != "movies" {
		t.Fatalf("NormalizeRootRelative normal = %q, want \"movies\"", got)
	}
}

func TestRelativeAndComponentValidators(t *testing.T) {
	if !ValidMediaSourceRelative("movies/Film.mkv") || !ValidMediaSourceRelative(".") {
		t.Fatal("ValidMediaSourceRelative rejected valid relative path")
	}
	for _, bad := range []string{"", "/abs", "../up", "a/../b", `a\b`, "a\x00b"} {
		if ValidMediaSourceRelative(bad) {
			t.Errorf("ValidMediaSourceRelative(%q) = true, want false", bad)
		}
	}

	if !ValidLibraryRootRelative(`literal\backslash`) || !ValidLibraryRootRelative("movies/sub") {
		t.Fatal("ValidLibraryRootRelative rejected valid Linux relative path")
	}
	for _, bad := range []string{"", "/abs", "../up", `a\..\b`, "a\x00b"} {
		if ValidLibraryRootRelative(bad) {
			t.Errorf("ValidLibraryRootRelative(%q) = true, want false", bad)
		}
	}

	if !ValidEntryName("Film.mp4") || !ValidEntryName(strings.Repeat("x", MaxEntryNameBytes)) {
		t.Fatal("ValidEntryName rejected valid name")
	}
	for _, bad := range []string{"", ".", "..", "a/b", `a\b`, "a\x00b", strings.Repeat("x", MaxEntryNameBytes+1)} {
		if ValidEntryName(bad) {
			t.Errorf("ValidEntryName(%q) = true, want false", bad)
		}
	}

	if !ValidRawName(`a\b`) || !ValidRawName("a\xff") || !ValidRawName("line\nbreak") {
		t.Fatal("ValidRawName rejected valid raw POSIX name")
	}
	for _, bad := range []string{"", ".", "..", "a/b", "a\x00b", strings.Repeat("x", MaxEntryNameBytes+1)} {
		if ValidRawName(bad) {
			t.Errorf("ValidRawName(%q) = true, want false", bad)
		}
	}
}

func TestCanonicalRelative(t *testing.T) {
	if rel, ok := CanonicalRelative(".", true, 0); !ok || rel != "." {
		t.Fatalf("CanonicalRelative('.', true) = (%q, %v), want ('.', true)", rel, ok)
	}
	if _, ok := CanonicalRelative(".", false, 0); ok {
		t.Fatal("CanonicalRelative('.', false) accepted root")
	}
	if rel, ok := CanonicalRelative("Shows/Season 1/Episode.mkv", false, 0); !ok || rel != "Shows/Season 1/Episode.mkv" {
		t.Fatalf("CanonicalRelative valid = (%q, %v)", rel, ok)
	}
	deep := strings.Repeat("a/", DefaultMaxRelativeComponents) + "file.mp4"
	if _, ok := CanonicalRelative(deep, false, 0); ok {
		t.Fatal("CanonicalRelative accepted path exceeding max component depth")
	}
	for _, bad := range []string{"", "/abs", "a//b", "a/./b", "../a", "a/../b", `a\b`, "a\x00b", "/" + strings.Repeat("a", MaxPathBytes)} {
		if _, ok := CanonicalRelative(bad, true, 0); ok {
			t.Errorf("CanonicalRelative(%q) accepted invalid path", bad)
		}
	}
}

func TestResolveSymlinkTarget(t *testing.T) {
	res, err := ResolveSymlinkTarget("/media", "movies/link", "../shows", []string{"s01"})
	if err != nil || !res.Inside || res.Relative != "shows" {
		t.Fatalf("relative inside symlink = (%+v, %v), want inside='shows'", res, err)
	}

	res, err = ResolveSymlinkTarget("/media", "movies/link", "/media/archive/2025", []string{"clip.mp4"})
	if err != nil || !res.Inside || res.Relative != "archive/2025" {
		t.Fatalf("absolute inside symlink = (%+v, %v), want inside='archive/2025'", res, err)
	}

	res, err = ResolveSymlinkTarget("/media", "movies/link", "/other/disk", []string{"clip.mp4"})
	if err != nil || res.Inside || res.Redirected != "/other/disk/clip.mp4" {
		t.Fatalf("absolute outside symlink = (%+v, %v), want redirected='/other/disk/clip.mp4'", res, err)
	}

	res, err = ResolveSymlinkTarget("/media", "movies/link", "../../outside", []string{"sub"})
	if err != nil || res.Inside || res.Redirected != "/outside/sub" {
		t.Fatalf("escaping relative symlink = (%+v, %v), want redirected='/outside/sub'", res, err)
	}

	if _, err := ResolveSymlinkTarget("/media", "link", "bad\x00target", nil); !errors.Is(err, ErrLinkTargetBudget) {
		t.Fatalf("NUL symlink target err = %v, want ErrLinkTargetBudget", err)
	}
	if _, err := ResolveSymlinkTarget("/media", "link", strings.Repeat("a", MaxPathBytes+1), nil); !errors.Is(err, ErrLinkTargetBudget) {
		t.Fatalf("oversized symlink target err = %v, want ErrLinkTargetBudget", err)
	}
}

func TestRelocatePath(t *testing.T) {
	if got, ok := RelocatePath("/old/root", "/new/root", "/old/root"); !ok || got != "/new/root" {
		t.Fatalf("RelocatePath exact root = (%q, %v), want ('/new/root', true)", got, ok)
	}
	if got, ok := RelocatePath("/old/root", "/new/root", "/old/root/Movies/Film.mkv"); !ok || got != "/new/root/Movies/Film.mkv" {
		t.Fatalf("RelocatePath nested = (%q, %v), want ('/new/root/Movies/Film.mkv', true)", got, ok)
	}
	if _, ok := RelocatePath("/old/root", "/new/root", "/old/root2/Film.mkv"); ok {
		t.Fatal("RelocatePath matched prefix-similar sibling")
	}
}

func TestStoragePathsConcurrentSafety(t *testing.T) {
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				if !Within("/media", "/media/movies/item.mkv") {
					t.Error("Within failed concurrently")
				}
				if HasTraversal("/media/movies/item.mkv") {
					t.Error("HasTraversal false positive")
				}
				if _, ok := CanonicalRelative("movies/sub/item.mkv", false, 0); !ok {
					t.Error("CanonicalRelative failed concurrently")
				}
				if _, err := ResolveSymlinkTarget("/media", "a/b", "../c", []string{"d"}); err != nil {
					t.Errorf("ResolveSymlinkTarget failed concurrently: %v", err)
				}
			}
		}()
	}
	wg.Wait()
}
