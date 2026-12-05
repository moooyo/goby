//go:build linux

package library

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image/color"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/activity"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/providers"
)

func TestRelocateLibraryRootPreservesItemIDUserStateCollectionsMetadataAndDetachedArtifacts(t *testing.T) {
	prober := mediaSourceTestProber{inner: detachedMetadataTestProber{}}
	ctx, pool, defaultStore, allowed, viewer := libraryIntegrationStore(t, prober)
	if err := defaultStore.Close(ctx); err != nil {
		t.Fatal(err)
	}

	metaDir := filepath.Join(t.TempDir(), "metadata")
	store, err := New(pool, prober, []string{allowed},
		WithMetadataDir(metaDir),
		WithBackgroundPreviewMetadataCache(time.Minute),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close(context.Background()) })

	actor := metadataEditTestActor(t, ctx, pool, "relocate-root-admin")
	viewerSubject := Subject{UserID: viewer}

	// Set up initial NAS mount directory /allowed/nas1/movies with media, NFO, and poster.
	oldRoot := filepath.Join(allowed, "nas1", "movies")
	movieRel := filepath.Join("Relocated (2025)", "Relocated (2025).mkv")
	moviePath := libraryIntegrationFile(t, allowed, filepath.Join("nas1", "movies", movieRel), "video:relocated-movie-bytes")
	libraryIntegrationFile(t, allowed, filepath.Join("nas1", "movies", "Relocated (2025)", "Relocated (2025).nfo"),
		`<movie><title>Original NFO Title</title><plot>Original NFO plot</plot></movie>`)
	posterBytes := detachedTestJPEG(t, color.RGBA{R: 40, G: 160, B: 210, A: 255})
	if err := os.WriteFile(filepath.Join(filepath.Dir(moviePath), "poster.jpg"), posterBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	posterDigest := sha256.Sum256(posterBytes)
	posterHash := hex.EncodeToString(posterDigest[:])

	lib := libraryIntegrationCreate(t, ctx, store, "NAS Movies", "movies", oldRoot)
	libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")

	roots, err := store.ListRegisteredRoots(ctx, actor, lib.ID)
	if err != nil || len(roots) != 1 {
		t.Fatalf("list registered roots: %+v %v", roots, err)
	}
	rootInfo := roots[0]

	item := nfoCatalogItem(t, ctx, store, viewer, lib.ID, moviePath)
	itemID := item.ID

	// 1. Seed watch history / favorites.
	userDataSeed(t, ctx, pool, viewer, UserData{
		ItemID:                itemID,
		PlaybackPositionTicks: 45 * media.TicksPerSecond,
		PlayCount:             4,
		Played:                true,
		IsFavorite:            true,
	})

	// 2. Seed collection membership (BoxSet & Playlist).
	box, err := store.CreateCollection(ctx, viewerSubject, BoxSetKind, CollectionInput{
		Name:    "Relocation Collection",
		ItemIDs: []string{itemID},
	})
	if err != nil {
		t.Fatalf("create collection: %v", err)
	}

	// 3. Seed manual metadata override and locked field.
	metaBefore := metadataEditTestDetail(t, ctx, store, actor, itemID)
	metaBefore = metadataEditTestUpdate(t, ctx, store, actor, metaBefore,
		map[string]json.RawMessage{"Name": metadataEditTestRaw(t, "Manual Relocated Title")},
		[]string{"Overview"})

	// 4. Generate all detached GOBY_METADATA_DIR artifacts (background clip, audio waveform,
	//    subtitle timeline, downloaded detached subtitle; artwork mirror already exists from scan).
	fence := AnalysisFence(func(OwnedTx) error { return nil })

	// 4a. Background clip
	if _, err := store.QueueBackgroundPreviews(ctx, actor, AnalysisSelection{ItemIDs: []string{itemID}}, "reloc-bg-1"); err != nil {
		t.Fatal(err)
	}
	bgJob, err := store.ClaimBackgroundPreview(ctx, fence, lib.ID, "reloc-bg-run", "reloc-bg-child")
	if err != nil || bgJob == nil {
		t.Fatalf("claim background preview: %+v %v", bgJob, err)
	}
	bgPayload := []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom-relocated-background-clip")
	if _, err := store.GenerateBackgroundClip(ctx, *bgJob, fence, func(_ context.Context, input *os.File, _ MediaFile, job BackgroundPreviewJob, output io.Writer) (media.BackgroundClipSummary, error) {
		if _, err := io.ReadAll(input); err != nil {
			return media.BackgroundClipSummary{}, err
		}
		n, err := output.Write(bgPayload)
		return media.BackgroundClipSummary{
			Profile:       "background-clip-v1",
			StartTicks:    job.StartTicks,
			DurationTicks: job.DurationTicks,
			Width:         job.Profile.MaxWidth,
			Height:        job.Profile.MaxWidth * 9 / 16,
			Bytes:         int64(n),
			FFmpegSHA256:  strings.Repeat("a", 64),
			FFprobeSHA256: strings.Repeat("b", 64),
		}, err
	}); err != nil {
		t.Fatalf("generate background clip: %v", err)
	}
	if err := store.CompleteBackgroundPreview(ctx, fence, *bgJob, BackgroundPreviewResult{}); err != nil {
		t.Fatal(err)
	}
	// Warm background preview cache on old root path.
	if _, err := store.GetBackgroundPreviewFor(ctx, viewerSubject, itemID); err != nil {
		t.Fatalf("warm background preview cache: %v", err)
	}

	// 4b. Audio waveform
	if _, err := store.QueueAudioWaveforms(ctx, actor, AnalysisSelection{ItemIDs: []string{itemID}}, "reloc-wf-1"); err != nil {
		t.Fatal(err)
	}
	wfJob, err := store.ClaimAudioWaveform(ctx, fence, lib.ID, "reloc-wf-run", "reloc-wf-child")
	if err != nil || wfJob == nil {
		t.Fatalf("claim audio waveform: %+v %v", wfJob, err)
	}
	wfData := audioWaveformTestData(1)
	wfData.DurationTicks = 120 * media.TicksPerSecond
	wfData.Tracks[0].CoverageEndTicks = 120 * media.TicksPerSecond
	wfBytes, err := media.MarshalAudioWaveforms(wfData)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.GenerateAudioWaveform(ctx, *wfJob, fence, func(_ context.Context, input *os.File, _ MediaFile, _ AudioWaveformJob, output io.Writer) (media.AudioWaveformSummary, error) {
		if _, err := io.ReadAll(input); err != nil {
			return media.AudioWaveformSummary{}, err
		}
		if _, err := output.Write(wfBytes); err != nil {
			return media.AudioWaveformSummary{}, err
		}
		return wfData.Summary(int64(len(wfBytes))), nil
	}); err != nil {
		t.Fatalf("generate audio waveform: %v", err)
	}
	if err := store.CompleteAudioWaveform(ctx, fence, *wfJob, AudioWaveformResult{}); err != nil {
		t.Fatal(err)
	}

	// 4c. Subtitle timeline
	if _, err := store.QueueSubtitleTimelines(ctx, actor, AnalysisSelection{ItemIDs: []string{itemID}}, "reloc-st-1"); err != nil {
		t.Fatal(err)
	}
	stJob, err := store.ClaimSubtitleTimeline(ctx, fence, lib.ID, "reloc-st-run", "reloc-st-child")
	if err != nil || stJob == nil {
		t.Fatalf("claim subtitle timeline: %+v %v", stJob, err)
	}
	stData := subtitleTimelineTestData(2)
	stData.DurationTicks = 120 * media.TicksPerSecond
	stData.Tracks[0].StreamIndex = 2
	stData.Tracks[1].StreamIndex = 3
	stData.Tracks[1].Codec = "dvd_subtitle"
	stBytes, err := media.MarshalSubtitleTimelines(stData)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.GenerateSubtitleTimeline(ctx, *stJob, fence, func(_ context.Context, input *os.File, _ MediaFile, _ SubtitleTimelineJob, output io.Writer) (media.SubtitleTimelineSummary, error) {
		if _, err := io.ReadAll(input); err != nil {
			return media.SubtitleTimelineSummary{}, err
		}
		if _, err := output.Write(stBytes); err != nil {
			return media.SubtitleTimelineSummary{}, err
		}
		return stData.Summary(int64(len(stBytes))), nil
	}); err != nil {
		t.Fatalf("generate subtitle timeline: %v", err)
	}
	if err := store.CompleteSubtitleTimeline(ctx, fence, *stJob, SubtitleTimelineResult{}); err != nil {
		t.Fatal(err)
	}

	// 4d. Detached downloaded subtitle
	sourceTag, err := store.CheckWritableSubtitleTarget(ctx, actor, itemID, "")
	if err != nil {
		t.Fatalf("check writable subtitle target: %v", err)
	}
	srtBytes := []byte("1\n00:00:02,000 --> 00:00:05,000\nRelocated subtitle line.\n")
	if err := store.RegisterDownloadedSubtitleForSource(ctx, actor, itemID, sourceTag, providers.SubtitleDownload{
		Provider: "opensubtitles",
		RemoteID: "reloc-sub-1",
		Language: "zh",
		Format:   "srt",
		Data:     srtBytes,
	}); err != nil {
		t.Fatalf("register detached subtitle: %v", err)
	}
	subIndex, err := store.DownloadedSubtitleIndex(ctx, actor, itemID, "reloc-sub-1")
	if err != nil || subIndex <= 0 {
		t.Fatalf("downloaded subtitle index: %d %v", subIndex, err)
	}

	// Warm s.rootHints for itemID on old root.
	openedBefore, sourceBefore, err := store.OpenMedia(ctx, viewer, itemID, "")
	if err != nil {
		t.Fatalf("open media before relocation: %v", err)
	}
	_ = openedBefore.Close()

	// Seed a pending targeted scan path under oldRoot to verify prefix rewriting.
	oldPendingSubdir := filepath.Join(oldRoot, "Relocated (2025)")
	encodedPending, err := json.Marshal([]string{oldPendingSubdir})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO scan_pending_targets (library_id, target_paths, force_probe, updated_at)
		VALUES ($1, $2::jsonb, false, clock_timestamp())`, lib.ID, string(encodedPending)); err != nil {
		t.Fatalf("seed scan_pending_targets: %v", err)
	}

	// Simulate NAS mount relocation: /allowed/nas1/movies -> /allowed/nas2/movies.
	newRoot := filepath.Join(allowed, "nas2", "movies")
	if err := os.MkdirAll(filepath.Dir(newRoot), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(oldRoot, newRoot); err != nil {
		t.Fatal(err)
	}
	newMoviePath := filepath.Join(newRoot, movieRel)

	// Step A: Preview relocation.
	preview, err := store.PreviewLibraryRootRelocation(ctx, actor, lib.ID, rootInfo.RootID, newRoot)
	if err != nil {
		t.Fatalf("PreviewLibraryRootRelocation: %v", err)
	}
	if preview.RootID != rootInfo.RootID || preview.LibraryID != lib.ID || preview.Revision != rootInfo.Revision ||
		preview.CurrentPath != oldRoot || preview.NewPath != newRoot || preview.NewAllowedPath != allowed ||
		preview.NewRelativePath != filepath.ToSlash(filepath.Join("nas2", "movies")) ||
		preview.ItemCount < 1 || preview.ImageCount < 1 || preview.SubtitleCount < 1 ||
		preview.DetachedSubtitleCount != 1 || !preview.DetachedMetadataEnabled || preview.Busy ||
		len(preview.OverlappingLibraries) != 0 {
		t.Fatalf("unexpected relocation preview: %+v", preview)
	}

	// Step B: Execute atomic relocation.
	relocated, err := store.RelocateLibraryRoot(ctx, actor, lib.ID, rootInfo.RootID, LibraryRootRelocationInput{
		Revision: preview.Revision,
		NewPath:  newRoot,
	})
	if err != nil {
		t.Fatalf("RelocateLibraryRoot: %v", err)
	}
	if relocated.Root.RootID != rootInfo.RootID || relocated.Root.Path != newRoot ||
		relocated.Root.AllowedPath != allowed || relocated.Root.Revision == rootInfo.Revision ||
		relocated.PreviousPath != oldRoot || relocated.RemappedItems < 1 || relocated.PreservedItems != preview.ItemCount ||
		!relocated.DetachedMetadataEnabled {
		t.Fatalf("unexpected relocation result: %+v", relocated)
	}

	// Verify in-memory caches were invalidated / updated.
	if _, stillCached := store.rootHints.get(itemID); stillCached {
		t.Fatal("stale rootHints entry survived relocation")
	}
	store.backgroundPreviewCache.mu.RLock()
	for k := range store.backgroundPreviewCache.entries {
		if k.rootPath == oldRoot {
			store.backgroundPreviewCache.mu.RUnlock()
			t.Fatal("stale backgroundPreviewCache entry for old root survived relocation")
		}
	}
	store.backgroundPreviewCache.mu.RUnlock()

	// Verify pending targeted scan path was rewritten to the new root prefix.
	var pendingRaw []byte
	if err := pool.QueryRow(ctx, `SELECT target_paths FROM scan_pending_targets WHERE library_id=$1`, lib.ID).Scan(&pendingRaw); err != nil {
		t.Fatalf("read rewritten scan_pending_targets: %v", err)
	}
	var rewrittenTargets []string
	if err := json.Unmarshal(pendingRaw, &rewrittenTargets); err != nil {
		t.Fatal(err)
	}
	wantPending := []string{filepath.Join(newRoot, "Relocated (2025)")}
	if !reflect.DeepEqual(rewrittenTargets, wantPending) {
		t.Fatalf("rewritten scan_pending_targets = %v, want %v", rewrittenTargets, wantPending)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM scan_pending_targets WHERE library_id=$1`, lib.ID); err != nil {
		t.Fatal(err)
	}

	// Verify catalog item identity, updated path, manual metadata, watch state, and collection membership.
	gotItem, err := store.GetItem(ctx, viewer, itemID)
	if err != nil || gotItem.ID != itemID || gotItem.Path != newMoviePath || gotItem.Name != "Manual Relocated Title" {
		t.Fatalf("item after relocation: %+v err=%v", gotItem, err)
	}
	gotUserData, err := store.GetUserData(ctx, viewer, itemID)
	if err != nil || !gotUserData.IsFavorite || !gotUserData.Played || gotUserData.PlayCount != 4 ||
		gotUserData.PlaybackPositionTicks != 45*media.TicksPerSecond {
		t.Fatalf("user data after relocation: %+v err=%v", gotUserData, err)
	}
	collectionItems, err := store.QueryItems(ctx, Query{UserID: viewer, ParentID: box.ID})
	if err != nil || len(collectionItems.Items) != 1 || collectionItems.Items[0].ID != itemID {
		t.Fatalf("collection membership after relocation: %+v err=%v", collectionItems, err)
	}
	metaAfter := metadataEditTestDetail(t, ctx, store, actor, itemID)
	if !reflect.DeepEqual(metaAfter.Overrides, metaBefore.Overrides) ||
		!reflect.DeepEqual(metaAfter.LockedValues, metaBefore.LockedValues) ||
		metaAfter.Revision == metaBefore.Revision {
		t.Fatalf("manual metadata after relocation: %+v", metaAfter)
	}

	// Verify media file opens seamlessly from the relocated path.
	mediaFile, sourceAfter, err := store.OpenMedia(ctx, viewer, itemID, sourceBefore.SourceID)
	if err != nil {
		t.Fatalf("OpenMedia after relocation: %v", err)
	}
	mediaBytes, readErr := io.ReadAll(mediaFile)
	_ = mediaFile.Close()
	if readErr != nil || string(mediaBytes) != "video:relocated-movie-bytes" || sourceAfter.SourceID != sourceBefore.SourceID {
		t.Fatalf("media bytes after relocation: %q err=%v", string(mediaBytes), readErr)
	}

	// Verify all 5 detached GOBY_METADATA_DIR artifacts remain seamlessly readable.
	rcImg, imgMeta, err := store.OpenImageContentFor(ctx, viewerSubject, itemID, "Primary", 0)
	if err != nil {
		t.Fatalf("OpenImageContentFor after relocation: %v", err)
	}
	gotPoster, _ := io.ReadAll(rcImg)
	_ = rcImg.Close()
	if !bytes.Equal(gotPoster, posterBytes) || imgMeta.Tag != posterHash {
		t.Fatalf("artwork after relocation mismatch: tag=%q len=%d", imgMeta.Tag, len(gotPoster))
	}

	bgFile, bgMeta, err := store.OpenBackgroundPreviewFor(ctx, viewerSubject, itemID)
	if err != nil || !bgMeta.Available {
		t.Fatalf("OpenBackgroundPreviewFor after relocation: %+v err=%v", bgMeta, err)
	}
	gotBG, _ := io.ReadAll(bgFile)
	_ = bgFile.Close()
	if !bytes.Equal(gotBG, bgPayload) {
		t.Fatal("background clip payload mismatch after relocation")
	}

	gotWFData, gotWFMeta, err := store.ReadAudioWaveformFor(ctx, viewerSubject, itemID)
	if err != nil || !gotWFMeta.Available || len(gotWFData.Tracks) != 1 {
		t.Fatalf("ReadAudioWaveformFor after relocation: %+v err=%v", gotWFMeta, err)
	}

	gotSTData, gotSTMeta, err := store.ReadSubtitleTimelineFor(ctx, viewerSubject, itemID)
	if err != nil || !gotSTMeta.Available || len(gotSTData.Tracks) != 2 {
		t.Fatalf("ReadSubtitleTimelineFor after relocation: %+v err=%v", gotSTMeta, err)
	}

	gotSub, err := store.ReadSubtitleFor(ctx, viewerSubject, itemID, media.SourceID(itemID), subIndex)
	if err != nil || !bytes.Equal(gotSub.Data, srtBytes) || !gotSub.Info.Detached {
		t.Fatalf("ReadSubtitleFor after relocation: detached=%t len=%d err=%v", gotSub.Info.Detached, len(gotSub.Data), err)
	}

	// Verify rescan produces zero duplicates, preserves item_id, overrides, and detached subtitles.
	rescanJob := libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
	if rescanJob.Added != 0 {
		t.Fatalf("rescan after relocation unexpectedly added %d items", rescanJob.Added)
	}
	var totalMovies int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM items WHERE library_id=$1 AND type='Movie'`, lib.ID).Scan(&totalMovies); err != nil {
		t.Fatal(err)
	}
	if totalMovies != 1 {
		t.Fatalf("expected exactly 1 movie after relocation rescan, got %d", totalMovies)
	}
	rescanned := nfoCatalogItem(t, ctx, store, viewer, lib.ID, newMoviePath)
	if rescanned.ID != itemID || rescanned.Name != "Manual Relocated Title" {
		t.Fatalf("rescan after relocation altered item identity or manual title: %+v", rescanned)
	}
	if idxAfterRescan, err := store.DownloadedSubtitleIndex(ctx, actor, itemID, "reloc-sub-1"); err != nil || idxAfterRescan != subIndex {
		t.Fatalf("rescan after relocation lost detached subtitle: before=%d after=%d err=%v", subIndex, idxAfterRescan, err)
	}

	// Verify audit log recorded library.updated without leaking private paths.
	auditEntry := catalogAuditOnlyFact(t, ctx, pool, activity.ActionLibraryUpdated, lib.ID)
	if strings.Contains(auditEntry.raw, allowed) || strings.Contains(auditEntry.raw, "nas1") || strings.Contains(auditEntry.raw, "nas2") {
		t.Fatal("relocation audit entry leaked private filesystem path")
	}
	catalogAuditAssertActor(t, auditEntry, actor, activity.SourceNative, activity.ResourceLibrary)
}

func TestRelocateLibraryRootValidationConflictOverlapAndBusyGuards(t *testing.T) {
	ctx, pool, store, allowed, _ := libraryIntegrationStore(t, &libraryFixtureProber{})
	actor := metadataEditTestActor(t, ctx, pool, "relocate-guards-admin")

	rootA := filepath.Dir(libraryIntegrationFile(t, allowed, "libA/root1/A.mp4", "video:a"))
	rootA2 := filepath.Dir(libraryIntegrationFile(t, allowed, "libA/root2/A2.mp4", "video:a2"))
	rootB := filepath.Dir(libraryIntegrationFile(t, allowed, "libB/B.mp4", "video:b"))
	target := filepath.Join(allowed, "nas2", "libA-root1")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}

	libA, err := store.CreateLibrary(ctx, "Library A", "movies", []string{rootA, rootA2})
	if err != nil {
		t.Fatal(err)
	}
	libB, err := store.CreateLibrary(ctx, "Library B", "movies", []string{rootB})
	if err != nil {
		t.Fatal(err)
	}
	_ = libB

	roots, err := store.ListRegisteredRoots(ctx, actor, libA.ID)
	if err != nil || len(roots) != 2 {
		t.Fatalf("list roots for libA: %+v %v", roots, err)
	}
	var root1 RegisteredRootInfo
	for _, r := range roots {
		if r.Path == rootA {
			root1 = r
		}
	}

	// 1. Reject same path.
	if _, err := store.PreviewLibraryRootRelocation(ctx, actor, libA.ID, root1.RootID, rootA); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("same path preview error = %v, want ErrInvalidInput", err)
	}
	if _, err := store.RelocateLibraryRoot(ctx, actor, libA.ID, root1.RootID, LibraryRootRelocationInput{
		Revision: root1.Revision, NewPath: rootA,
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("same path relocate error = %v, want ErrInvalidInput", err)
	}

	// 2. Reject outside GOBY_MEDIA_ROOTS.
	outside := t.TempDir()
	if _, err := store.PreviewLibraryRootRelocation(ctx, actor, libA.ID, root1.RootID, outside); !errors.Is(err, ErrForbidden) {
		t.Fatalf("outside root preview error = %v, want ErrForbidden", err)
	}
	if _, err := store.RelocateLibraryRoot(ctx, actor, libA.ID, root1.RootID, LibraryRootRelocationInput{
		Revision: root1.Revision, NewPath: outside,
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("outside root relocate error = %v, want ErrForbidden", err)
	}

	// 3. Reject same-library overlap.
	if _, err := store.PreviewLibraryRootRelocation(ctx, actor, libA.ID, root1.RootID, rootA2); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("same-library overlap preview error = %v, want ErrInvalidInput", err)
	}
	if _, err := store.RelocateLibraryRoot(ctx, actor, libA.ID, root1.RootID, LibraryRootRelocationInput{
		Revision: root1.Revision, NewPath: rootA2,
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("same-library overlap relocate error = %v, want ErrInvalidInput", err)
	}

	// 4. Cross-library overlap: preview reports conflicting library; relocate rejects.
	crossPreview, err := store.PreviewLibraryRootRelocation(ctx, actor, libA.ID, root1.RootID, rootB)
	if err != nil {
		t.Fatalf("cross-library overlap preview failed unexpectedly: %v", err)
	}
	if !reflect.DeepEqual(crossPreview.OverlappingLibraries, []string{"Library B"}) {
		t.Fatalf("cross-library preview OverlappingLibraries = %v, want [Library B]", crossPreview.OverlappingLibraries)
	}
	if _, err := store.RelocateLibraryRoot(ctx, actor, libA.ID, root1.RootID, LibraryRootRelocationInput{
		Revision: root1.Revision, NewPath: rootB,
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("cross-library overlap relocate error = %v, want ErrInvalidInput", err)
	}

	// 5. Stale revision conflict.
	if _, err := store.RelocateLibraryRoot(ctx, actor, libA.ID, root1.RootID, LibraryRootRelocationInput{
		Revision: "999", NewPath: target,
	}); !errors.Is(err, ErrRootBindingConflict) {
		t.Fatalf("stale revision error = %v, want ErrRootBindingConflict", err)
	}

	// 6. Active scan blocks relocation and is reported in preview.
	if _, err := pool.Exec(ctx, `INSERT INTO scan_jobs (id, library_id, status) VALUES ('reloc-active-scan', $1, 'Running')`, libA.ID); err != nil {
		t.Fatal(err)
	}
	busyPreview, err := store.PreviewLibraryRootRelocation(ctx, actor, libA.ID, root1.RootID, target)
	if err != nil || !busyPreview.Busy {
		t.Fatalf("busy preview = %+v err=%v, want Busy=true", busyPreview, err)
	}
	if _, err := store.RelocateLibraryRoot(ctx, actor, libA.ID, root1.RootID, LibraryRootRelocationInput{
		Revision: root1.Revision, NewPath: target,
	}); !errors.Is(err, ErrBusy) {
		t.Fatalf("active scan relocate error = %v, want ErrBusy", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM scan_jobs WHERE id='reloc-active-scan'`); err != nil {
		t.Fatal(err)
	}

	// 7. Revoked administrator cannot preview or relocate.
	if _, err := pool.Exec(ctx, `UPDATE users SET is_administrator=false WHERE id=$1`, actor.User.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PreviewLibraryRootRelocation(ctx, actor, libA.ID, root1.RootID, target); !errors.Is(err, ErrForbidden) {
		t.Fatalf("revoked admin preview error = %v, want ErrForbidden", err)
	}
	if _, err := store.RelocateLibraryRoot(ctx, actor, libA.ID, root1.RootID, LibraryRootRelocationInput{
		Revision: root1.Revision, NewPath: target,
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("revoked admin relocate error = %v, want ErrForbidden", err)
	}
}
