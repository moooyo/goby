package library

import "testing"

func TestWatcherManagedSidecarSubdir(t *testing.T) {
	ignored := [][2]string{
		{"/media/Movie/backdrops", "goby"},
		{"/media/Movie/backdrops", "goby-waveforms"},
		{"/media/Movie/backdrops", "goby-subtitle-timelines"},
		{"/media/Movie/Backdrops", "goby"},
	}
	for _, tc := range ignored {
		if !watcherManagedSidecarSubdir(tc[0], tc[1]) {
			t.Fatalf("expected managed sidecar subdir (%q, %q) to be ignored", tc[0], tc[1])
		}
	}

	watched := [][2]string{
		{"/media/Movie/backdrops", "Theme.mp4"},
		{"/media/Movie/backdrops", "custom"},
		{"/media/Movie", "backdrops"},
		{"/media/Movie", "goby"},
		{"/media/Movie/other", "goby-waveforms"},
		{"/media/Movie/backdrops", ""},
	}
	for _, tc := range watched {
		if watcherManagedSidecarSubdir(tc[0], tc[1]) {
			t.Fatalf("expected non-managed path (%q, %q) to remain watched", tc[0], tc[1])
		}
	}
}
