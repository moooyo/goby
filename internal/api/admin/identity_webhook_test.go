package adminapi

import (
	"slices"
	"testing"
)

func TestResolveWebhookTargetDeltaPathsAndFallback(t *testing.T) {
	libs := []LibrarySummary{
		{ID: 1, Name: "Movies", Kind: "movie", StorageURI: "file:///media/movies"},
		{ID: 2, Name: "TV", Kind: "tv", StorageURI: "/media/tv"},
	}

	// 1. Radarr Download with movieFile -> populates changed_paths for ScanDelta.
	changed, deleted, err := extractWebhookRawPaths(WebhookIngestRequest{
		EventType: "Download",
		Movie:     &webhookFolderRef{FolderPath: "/media/movies/Dune (2021)"},
		MovieFile: &webhookFileRef{RelativePath: "Dune (2021).mkv"},
	})
	if err != nil {
		t.Fatalf("extract Radarr Download: %v", err)
	}
	libID, prefixes, deltas, st, _, msg := resolveWebhookTarget(0, changed, deleted, libs)
	if st != 0 || libID != 1 {
		t.Fatalf("resolve Radarr Download = (lib=%d st=%d msg=%s)", libID, st, msg)
	}
	if !slices.Equal(prefixes, []string{"Dune (2021)"}) {
		t.Fatalf("prefixes = %v, want [Dune (2021)]", prefixes)
	}
	if !slices.Equal(deltas["Dune (2021)"].changedPaths, []string{"Dune (2021)/Dune (2021).mkv"}) || len(deltas["Dune (2021)"].deletedPaths) != 0 {
		t.Fatalf("unexpected Radarr delta: %+v", deltas["Dune (2021)"])
	}

	// 2. Sonarr Upgrade with episodeFiles + deletedFiles -> populates both changed_paths and deleted_paths.
	changed, deleted, err = extractWebhookRawPaths(WebhookIngestRequest{
		EventType: "Download",
		Series:    &webhookPathRef{Path: "/media/tv/Andor (2022)"},
		EpisodeFiles: []webhookFileRef{
			{RelativePath: "Season 01/Andor - S01E01 - 2160p.mkv"},
		},
		DeletedFiles: []webhookFileRef{
			{RelativePath: "Season 01/Andor - S01E01 - 1080p.mkv"},
		},
	})
	if err != nil {
		t.Fatalf("extract Sonarr Upgrade: %v", err)
	}
	libID, prefixes, deltas, st, _, msg = resolveWebhookTarget(0, changed, deleted, libs)
	if st != 0 || libID != 2 {
		t.Fatalf("resolve Sonarr Upgrade = (lib=%d st=%d msg=%s)", libID, st, msg)
	}
	d := deltas["Andor (2022)/Season 01"]
	if !slices.Equal(d.changedPaths, []string{"Andor (2022)/Season 01/Andor - S01E01 - 2160p.mkv"}) ||
		!slices.Equal(d.deletedPaths, []string{"Andor (2022)/Season 01/Andor - S01E01 - 1080p.mkv"}) {
		t.Fatalf("unexpected Sonarr Upgrade delta: %+v", d)
	}

	// 3. Sonarr EpisodeFileDelete -> populates deleted_paths only.
	changed, deleted, err = extractWebhookRawPaths(WebhookIngestRequest{
		EventType:   "EpisodeFileDelete",
		Series:      &webhookPathRef{Path: "/media/tv/Andor (2022)"},
		EpisodeFile: &webhookFileRef{RelativePath: "Season 01/Andor - S01E02.mkv"},
	})
	if err != nil {
		t.Fatalf("extract EpisodeFileDelete: %v", err)
	}
	libID, prefixes, deltas, st, _, msg = resolveWebhookTarget(0, changed, deleted, libs)
	if st != 0 || libID != 2 || len(prefixes) != 1 {
		t.Fatalf("resolve EpisodeFileDelete = (lib=%d prefixes=%v st=%d msg=%s)", libID, prefixes, st, msg)
	}
	d = deltas["Andor (2022)/Season 01"]
	if len(d.changedPaths) != 0 || !slices.Equal(d.deletedPaths, []string{"Andor (2022)/Season 01/Andor - S01E02.mkv"}) {
		t.Fatalf("unexpected EpisodeFileDelete delta: %+v", d)
	}

	// 4. Folder-only webhook (no specific file) -> leaves delta empty so handler falls back to ScanLibrary(prefix).
	changed, deleted, err = extractWebhookRawPaths(WebhookIngestRequest{
		EventType: "Rename",
		Movie:     &webhookFolderRef{FolderPath: "/media/movies/Arrival (2016)"},
	})
	if err != nil {
		t.Fatalf("extract folder-only Rename: %v", err)
	}
	libID, prefixes, deltas, st, _, msg = resolveWebhookTarget(0, changed, deleted, libs)
	if st != 0 || libID != 1 || !slices.Equal(prefixes, []string{"Arrival (2016)"}) {
		t.Fatalf("resolve folder-only = (lib=%d prefixes=%v st=%d msg=%s)", libID, prefixes, st, msg)
	}
	if d := deltas["Arrival (2016)"]; len(d.changedPaths) != 0 || len(d.deletedPaths) != 0 {
		t.Fatalf("expected empty delta for folder-only fallback, got %+v", d)
	}

	// 5. Native payload with both paths and deleted_paths.
	changed, deleted, err = extractWebhookRawPaths(WebhookIngestRequest{
		LibraryID:    1,
		Paths:        []string{"Dune (2021)/Dune.2160p.mkv"},
		DeletedPaths: []string{"Dune (2021)/Dune.1080p.mkv"},
	})
	if err != nil {
		t.Fatalf("extract native delta: %v", err)
	}
	libID, prefixes, deltas, st, _, msg = resolveWebhookTarget(1, changed, deleted, libs)
	if st != 0 || libID != 1 || !slices.Equal(prefixes, []string{"Dune (2021)"}) {
		t.Fatalf("resolve native delta = (lib=%d prefixes=%v st=%d msg=%s)", libID, prefixes, st, msg)
	}
	d = deltas["Dune (2021)"]
	if !slices.Equal(d.changedPaths, []string{"Dune (2021)/Dune.2160p.mkv"}) ||
		!slices.Equal(d.deletedPaths, []string{"Dune (2021)/Dune.1080p.mkv"}) {
		t.Fatalf("unexpected native delta: %+v", d)
	}
}
