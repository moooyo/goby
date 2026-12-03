//go:build linux

package library

import (
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestLocalWatcherSharedDirectoryNotifiesAllOwnersAndCapsDebounce(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	w := &localDirectoryWatcher{
		options: LocalDirectoryWatcherOptions{Debounce: 2 * time.Second, MaxWatches: 64},
		byWD: map[int32]watchedDirectory{
			7: {
				path: "/media/shared/sub",
				owners: []watchedLibraryRoot{
					{libraryID: "lib-a", rootPath: "/media/shared"},
					{libraryID: "lib-b", rootPath: "/media/shared"},
				},
			},
		},
		byPath:  map[string]int32{"/media/shared/sub": 7},
		pending: make(map[string]*libraryDebounceState),
	}

	w.handleEvent(7, unix.IN_CLOSE_WRITE, "movie.mkv", now)
	for _, libID := range []string{"lib-a", "lib-b"} {
		state := w.pending[libID]
		if state == nil {
			t.Fatalf("shared directory event did not mark %s dirty", libID)
		}
		if _, ok := state.dirty["/media/shared/sub"]; !ok {
			t.Fatalf("expected dirty dir for %s, got %+v", libID, state.dirty)
		}
		if !state.dueAt.Equal(now.Add(2 * time.Second)) {
			t.Fatalf("unexpected initial dueAt for %s: %v", libID, state.dueAt)
		}
	}

	// Continuous churn past maxDebounceWindow (10s) must cap dueAt instead of starving flush.
	later := now.Add(9 * time.Second)
	w.handleEvent(7, unix.IN_CLOSE_WRITE, "movie2.mkv", later)
	wantCap := now.Add(w.maxDebounceWindow())
	if got := w.pending["lib-a"].dueAt; !got.Equal(wantCap) {
		t.Fatalf("continuous churn pushed dueAt past max cap: got %v, want %v", got, wantCap)
	}
}
