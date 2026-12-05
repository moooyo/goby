//go:build linux

package library

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image/color"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/providers"
)

func TestDetachedMetadataSyncImportExportAndBackupRestore(t *testing.T) {
	prober := mediaSourceTestProber{inner: detachedMetadataTestProber{}}
	ctx, pool, nasStore, root, viewer := libraryIntegrationStore(t, prober)
	actor := metadataEditTestActor(t, ctx, pool, "detached-sync-admin")
	viewerSubject := Subject{UserID: viewer}

	// Non-admin actor for authorization checks.
	nonAdmin := identity.Principal{
		Kind:      "admin",
		SessionID: actor.SessionID,
		User:      identity.User{ID: viewer, Name: "viewer", IsAdministrator: false},
	}

	// Phase 1: Start WITHOUT GOBY_METADATA_DIR and generate all 5 artifact types on NAS.
	moviePath := libraryIntegrationFile(t, root, "movies/SyncTest (2026)/SyncTest (2026).mkv", "video:sync-test-movie")
	movieDir := filepath.Dir(moviePath)
	posterBytes := detachedTestJPEG(t, color.RGBA{R: 40, G: 180, B: 90, A: 255})
	posterPath := filepath.Join(movieDir, "poster.jpg")
	if err := os.WriteFile(posterPath, posterBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	posterDigest := sha256.Sum256(posterBytes)
	posterHash := hex.EncodeToString(posterDigest[:])

	lib := libraryIntegrationCreate(t, ctx, nasStore, "Sync Movies", "movies", filepath.Join(root, "movies"))
	libraryIntegrationScan(t, ctx, nasStore, lib.ID, "Completed")

	var itemID string
	if err := pool.QueryRow(ctx, `SELECT id FROM items WHERE path=$1`, moviePath).Scan(&itemID); err != nil {
		t.Fatal(err)
	}

	// Verify status when GOBY_METADATA_DIR is disabled.
	disabledStatus, err := nasStore.GetDetachedMetadataStatus(ctx, actor)
	if err != nil || disabledStatus.Enabled {
		t.Fatalf("expected disabled status, got %+v err=%v", disabledStatus, err)
	}
	if _, err := nasStore.SyncDetachedMetadata(ctx, actor, DetachedMetadataSyncImport, true); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("expected ErrUnavailable when detached metadata disabled, got %v", err)
	}

	fence := AnalysisFence(func(OwnedTx) error { return nil })

	// 1a. Background clip on NAS.
	if _, err := nasStore.QueueBackgroundPreviews(ctx, actor, AnalysisSelection{ItemIDs: []string{itemID}}, "bg-nas-1"); err != nil {
		t.Fatal(err)
	}
	bgJob, err := nasStore.ClaimBackgroundPreview(ctx, fence, lib.ID, "bg-run-1", "bg-child-1")
	if err != nil || bgJob == nil {
		t.Fatalf("claim background preview: %+v %v", bgJob, err)
	}
	bgPayload := []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom-nas-background-clip-payload")
	if _, err := nasStore.GenerateBackgroundClip(ctx, *bgJob, fence, func(work context.Context, input *os.File, source MediaFile, job BackgroundPreviewJob, output io.Writer) (media.BackgroundClipSummary, error) {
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
		t.Fatal(err)
	}
	if err := nasStore.CompleteBackgroundPreview(ctx, fence, *bgJob, BackgroundPreviewResult{}); err != nil {
		t.Fatal(err)
	}

	// 1b. Audio waveform on NAS.
	if _, err := nasStore.QueueAudioWaveforms(ctx, actor, AnalysisSelection{ItemIDs: []string{itemID}}, "wf-nas-1"); err != nil {
		t.Fatal(err)
	}
	wfJob, err := nasStore.ClaimAudioWaveform(ctx, fence, lib.ID, "wf-run-1", "wf-child-1")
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
	if _, err := nasStore.GenerateAudioWaveform(ctx, *wfJob, fence, func(work context.Context, input *os.File, source MediaFile, job AudioWaveformJob, output io.Writer) (media.AudioWaveformSummary, error) {
		if _, err := io.ReadAll(input); err != nil {
			return media.AudioWaveformSummary{}, err
		}
		if _, err := output.Write(wfBytes); err != nil {
			return media.AudioWaveformSummary{}, err
		}
		return wfData.Summary(int64(len(wfBytes))), nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := nasStore.CompleteAudioWaveform(ctx, fence, *wfJob, AudioWaveformResult{}); err != nil {
		t.Fatal(err)
	}

	// 1c. Subtitle timeline on NAS.
	if _, err := nasStore.QueueSubtitleTimelines(ctx, actor, AnalysisSelection{ItemIDs: []string{itemID}}, "st-nas-1"); err != nil {
		t.Fatal(err)
	}
	stJob, err := nasStore.ClaimSubtitleTimeline(ctx, fence, lib.ID, "st-run-1", "st-child-1")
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
	if _, err := nasStore.GenerateSubtitleTimeline(ctx, *stJob, fence, func(work context.Context, input *os.File, source MediaFile, job SubtitleTimelineJob, output io.Writer) (media.SubtitleTimelineSummary, error) {
		if _, err := io.ReadAll(input); err != nil {
			return media.SubtitleTimelineSummary{}, err
		}
		if _, err := output.Write(stBytes); err != nil {
			return media.SubtitleTimelineSummary{}, err
		}
		return stData.Summary(int64(len(stBytes))), nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := nasStore.CompleteSubtitleTimeline(ctx, fence, *stJob, SubtitleTimelineResult{}); err != nil {
		t.Fatal(err)
	}

	// 1d. Online-downloaded subtitle on NAS.
	sourceTag, err := nasStore.CheckWritableSubtitleTarget(ctx, actor, itemID, "")
	if err != nil {
		t.Fatal(err)
	}
	srtContent := []byte("1\n00:00:01,000 --> 00:00:04,000\nMigrated online subtitle line.\n")
	if err := nasStore.RegisterDownloadedSubtitleForSource(ctx, actor, itemID, sourceTag, providers.SubtitleDownload{
		Provider: "opensubtitles",
		RemoteID: "nas-remote-1",
		Language: "en",
		Format:   "srt",
		Data:     srtContent,
	}); err != nil {
		t.Fatal(err)
	}
	subIndex, err := nasStore.DownloadedSubtitleIndex(ctx, actor, itemID, "nas-remote-1")
	if err != nil || subIndex <= 0 {
		t.Fatalf("DownloadedSubtitleIndex failed: index=%d err=%v", subIndex, err)
	}
	var subRelPath string
	if err := pool.QueryRow(ctx, `SELECT relative_path FROM item_subtitles WHERE item_id=$1 AND stream_index=$2`, itemID, subIndex).Scan(&subRelPath); err != nil {
		t.Fatal(err)
	}
	nasSubPath := filepath.Join(root, "movies", filepath.FromSlash(subRelPath))
	if _, err := os.Stat(nasSubPath); err != nil {
		t.Fatalf("expected NAS subtitle file at %s: %v", nasSubPath, err)
	}

	// Close NAS-mode store and reopen WITH GOBY_METADATA_DIR.
	if err := nasStore.Close(ctx); err != nil {
		t.Fatal(err)
	}

	metaDir := filepath.Join(t.TempDir(), "metadata")
	store, err := New(pool, prober, []string{root}, WithMetadataDir(metaDir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close(context.Background()) })

	// Non-admin must be rejected.
	if _, err := store.GetDetachedMetadataStatus(ctx, nonAdmin); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden for non-admin status, got %v", err)
	}

	// Initial status must be enabled & empty.
	status, err := store.GetDetachedMetadataStatus(ctx, actor)
	if err != nil || !status.Enabled || status.TotalFiles != 0 || status.TotalBytes != 0 {
		t.Fatalf("unexpected initial detached status: %+v err=%v", status, err)
	}

	// Phase 2: Preview & Execute lossless Import from NAS into GOBY_METADATA_DIR.
	preview, err := store.SyncDetachedMetadata(ctx, actor, DetachedMetadataSyncImport, true)
	if err != nil {
		t.Fatalf("preview import failed: %v", err)
	}
	if !preview.DryRun || preview.Direction != DetachedMetadataSyncImport ||
		preview.Artwork.ToCopy != 1 || preview.Artwork.Copied != 0 ||
		preview.BackgroundClips.ToCopy != 1 || preview.AudioWaveforms.ToCopy != 1 ||
		preview.SubtitleTimelines.ToCopy != 1 || preview.Subtitles.ToCopy != 1 ||
		len(preview.Issues) != 0 {
		t.Fatalf("unexpected import preview: %+v", preview)
	}
	// Dry-run must not write anything.
	afterPreviewStatus, err := store.GetDetachedMetadataStatus(ctx, actor)
	if err != nil || afterPreviewStatus.TotalFiles != 0 {
		t.Fatalf("dry-run import modified detached metadata dir: %+v err=%v", afterPreviewStatus, err)
	}

	imported, err := store.SyncDetachedMetadata(ctx, actor, DetachedMetadataSyncImport, false)
	if err != nil {
		t.Fatalf("apply import failed: %v", err)
	}
	if imported.DryRun ||
		imported.Artwork.Copied != 1 || imported.BackgroundClips.Copied != 1 ||
		imported.AudioWaveforms.Copied != 1 || imported.SubtitleTimelines.Copied != 1 ||
		imported.Subtitles.Copied != 1 || len(imported.Issues) != 0 {
		t.Fatalf("unexpected import report: %+v", imported)
	}

	// NAS originals must remain untouched (lossless copy).
	for _, mustExist := range []string{posterPath, nasSubPath, filepath.Join(movieDir, "backdrops", "goby")} {
		if _, err := os.Stat(mustExist); err != nil {
			t.Fatalf("import unexpectedly deleted NAS path %s: %v", mustExist, err)
		}
	}

	// Second import must be idempotent (all 5 buckets skip).
	secondImport, err := store.SyncDetachedMetadata(ctx, actor, DetachedMetadataSyncImport, false)
	if err != nil {
		t.Fatalf("second import failed: %v", err)
	}
	if secondImport.Artwork.Skipped != 1 || secondImport.Artwork.Copied != 0 ||
		secondImport.BackgroundClips.Skipped != 1 || secondImport.BackgroundClips.Copied != 0 ||
		secondImport.AudioWaveforms.Skipped != 1 || secondImport.AudioWaveforms.Copied != 0 ||
		secondImport.SubtitleTimelines.Skipped != 1 || secondImport.SubtitleTimelines.Copied != 0 ||
		secondImport.Subtitles.Skipped != 1 || secondImport.Subtitles.Copied != 0 ||
		len(secondImport.Issues) != 0 {
		t.Fatalf("second import was not idempotent: %+v", secondImport)
	}

	// Ordinary library rescan while NAS subtitle copy still exists must succeed cleanly
	// without duplicate key errors and keep the detached subtitle active.
	libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")

	// Move NAS media directory completely offline and verify ALL 5 artifact types are readable!
	offlineDir := movieDir + ".offline"
	if err := os.Rename(movieDir, offlineDir); err != nil {
		t.Fatal(err)
	}
	nasOffline := true
	t.Cleanup(func() {
		if nasOffline {
			_ = os.Rename(offlineDir, movieDir)
		}
	})

	assertAllFiveReadableOffline := func(label string) {
		t.Helper()
		rc, img, err := store.OpenImageContentFor(ctx, viewerSubject, itemID, "Primary", 0)
		if err != nil {
			t.Fatalf("%s: OpenImageContentFor failed: %v", label, err)
		}
		gotPoster, _ := io.ReadAll(rc)
		_ = rc.Close()
		if !bytes.Equal(gotPoster, posterBytes) || img.Tag != posterHash {
			t.Fatalf("%s: poster bytes mismatch", label)
		}

		bgFile, bgMeta, err := store.OpenBackgroundPreviewFor(ctx, viewerSubject, itemID)
		if err != nil || !bgMeta.Available {
			t.Fatalf("%s: OpenBackgroundPreviewFor failed: %+v %v", label, bgMeta, err)
		}
		gotBG, _ := io.ReadAll(bgFile)
		_ = bgFile.Close()
		if !bytes.Equal(gotBG, bgPayload) {
			t.Fatalf("%s: background clip mismatch", label)
		}

		gotWF, gotWFMeta, err := store.ReadAudioWaveformFor(ctx, viewerSubject, itemID)
		if err != nil || !gotWFMeta.Available || len(gotWF.Tracks) != 1 {
			t.Fatalf("%s: ReadAudioWaveformFor failed: %+v %v", label, gotWFMeta, err)
		}

		gotST, gotSTMeta, err := store.ReadSubtitleTimelineFor(ctx, viewerSubject, itemID)
		if err != nil || !gotSTMeta.Available || len(gotST.Tracks) != 2 {
			t.Fatalf("%s: ReadSubtitleTimelineFor failed: %+v %v", label, gotSTMeta, err)
		}

		gotSub, err := store.ReadSubtitleFor(ctx, viewerSubject, itemID, media.SourceID(itemID), subIndex)
		if err != nil || !bytes.Equal(gotSub.Data, srtContent) || !gotSub.Info.Detached {
			t.Fatalf("%s: ReadSubtitleFor failed: detached=%t len=%d err=%v", label, gotSub.Info.Detached, len(gotSub.Data), err)
		}
	}

	assertAllFiveReadableOffline("after import with offline NAS")

	// Status must succeed with zero NAS access and report all 5 buckets populated.
	populatedStatus, err := store.GetDetachedMetadataStatus(ctx, actor)
	if err != nil || !populatedStatus.Enabled ||
		populatedStatus.Artwork.Files != 1 ||
		populatedStatus.BackgroundClips.Files != 3 ||
		populatedStatus.AudioWaveforms.Files != 3 ||
		populatedStatus.SubtitleTimelines.Files != 3 ||
		populatedStatus.Subtitles.Files != 1 ||
		populatedStatus.TotalFiles != 11 {
		t.Fatalf("unexpected populated detached status: %+v err=%v", populatedStatus, err)
	}

	// Phase 3: Export backup archive -> wipe GOBY_METADATA_DIR -> Restore -> verify offline!
	var archiveBuf bytes.Buffer
	exportManifest, err := store.ExportDetachedMetadataBackup(ctx, actor, &archiveBuf)
	if err != nil {
		t.Fatalf("ExportDetachedMetadataBackup failed: %v", err)
	}
	if exportManifest.TotalFiles != 11 || exportManifest.TotalBytes != populatedStatus.TotalBytes {
		t.Fatalf("unexpected export manifest: %+v", exportManifest)
	}

	// Wipe all 5 bucket directories under GOBY_METADATA_DIR.
	for _, bucket := range []string{
		metadataBucketArtwork,
		metadataBucketBackgroundClips,
		metadataBucketAudioWaveforms,
		metadataBucketSubtitleTimelines,
		metadataBucketSubtitles,
	} {
		if err := os.RemoveAll(filepath.Join(metaDir, bucket)); err != nil {
			t.Fatal(err)
		}
	}
	wipedStatus, err := store.GetDetachedMetadataStatus(ctx, actor)
	if err != nil || wipedStatus.TotalFiles != 0 {
		t.Fatalf("expected 0 files after wipe, got %+v err=%v", wipedStatus, err)
	}
	if _, _, err := store.OpenBackgroundPreviewFor(ctx, viewerSubject, itemID); err == nil {
		t.Fatal("expected background preview read to fail after wiping GOBY_METADATA_DIR")
	}

	// Restore backup archive while NAS is still completely offline.
	restoreReport, err := store.RestoreDetachedMetadataBackup(ctx, actor, bytes.NewReader(archiveBuf.Bytes()), DetachedMetadataRestoreOptions{
		ConflictPolicy: DetachedMetadataRestoreSkipExisting,
	})
	if err != nil {
		t.Fatalf("RestoreDetachedMetadataBackup failed: %v", err)
	}
	if restoreReport.RestoredFiles != 11 || restoreReport.SkippedFiles != 0 ||
		restoreReport.OverwrittenFiles != 0 || restoreReport.ConflictFiles != 0 ||
		restoreReport.ReconciledSubtitles != 1 {
		t.Fatalf("unexpected restore report: %+v", restoreReport)
	}

	assertAllFiveReadableOffline("after backup archive restore with offline NAS")

	// Second restore with skip policy must skip all 11 files.
	secondRestore, err := store.RestoreDetachedMetadataBackup(ctx, actor, bytes.NewReader(archiveBuf.Bytes()), DetachedMetadataRestoreOptions{
		ConflictPolicy: DetachedMetadataRestoreSkipExisting,
	})
	if err != nil || secondRestore.SkippedFiles != 11 || secondRestore.RestoredFiles != 0 || secondRestore.ConflictFiles != 0 {
		t.Fatalf("unexpected idempotent restore report: %+v err=%v", secondRestore, err)
	}

	// Mutate one restored artwork file locally to test skip vs overwrite conflict policy.
	mirroredArtPath := filepath.Join(metaDir, metadataBucketArtwork, posterHash[:2], posterHash)
	if err := os.WriteFile(mirroredArtPath, []byte("corrupted-local-artwork"), 0o600); err != nil {
		t.Fatal(err)
	}
	skipConflict, err := store.RestoreDetachedMetadataBackup(ctx, actor, bytes.NewReader(archiveBuf.Bytes()), DetachedMetadataRestoreOptions{
		ConflictPolicy: DetachedMetadataRestoreSkipExisting,
	})
	if err != nil || skipConflict.ConflictFiles != 1 || skipConflict.SkippedFiles != 10 || skipConflict.OverwrittenFiles != 0 {
		t.Fatalf("expected skip conflict report, got %+v err=%v", skipConflict, err)
	}
	gotCorrupt, err := os.ReadFile(mirroredArtPath)
	if err != nil || string(gotCorrupt) != "corrupted-local-artwork" {
		t.Fatalf("skip policy unexpectedly altered conflicting file: %q err=%v", string(gotCorrupt), err)
	}
	overwriteReport, err := store.RestoreDetachedMetadataBackup(ctx, actor, bytes.NewReader(archiveBuf.Bytes()), DetachedMetadataRestoreOptions{
		ConflictPolicy: DetachedMetadataRestoreOverwrite,
	})
	if err != nil || overwriteReport.OverwrittenFiles != 1 || overwriteReport.SkippedFiles != 10 || overwriteReport.ConflictFiles != 0 {
		t.Fatalf("expected overwrite report, got %+v err=%v", overwriteReport, err)
	}
	assertAllFiveReadableOffline("after overwrite restore")

	// Phase 4: Export from GOBY_METADATA_DIR back to NAS (conflict, read-only, and writable).
	if err := os.Rename(offlineDir, movieDir); err != nil {
		t.Fatal(err)
	}
	nasOffline = false

	// Remove NAS-side backdrops and subtitle so export has fresh work to do.
	if err := os.RemoveAll(filepath.Join(movieDir, "backdrops")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(nasSubPath); err != nil {
		t.Fatal(err)
	}

	// 4a. Existing conflicting subtitle file on NAS must not be overwritten.
	if err := os.WriteFile(nasSubPath, []byte("existing-different-subtitle"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Block backdrops creation with a regular file (effective even when running as root).
	backdropsBlocker := filepath.Join(movieDir, "backdrops")
	if err := os.WriteFile(backdropsBlocker, []byte("not-a-directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	blockedExport, err := store.SyncDetachedMetadata(ctx, actor, DetachedMetadataSyncExport, false)
	if err != nil {
		t.Fatalf("export against blocked/conflicting NAS should return report, not fatal error: %v", err)
	}
	if blockedExport.Subtitles.Failed != 1 || blockedExport.BackgroundClips.Failed != 1 ||
		blockedExport.AudioWaveforms.Failed != 1 || blockedExport.SubtitleTimelines.Failed != 1 {
		t.Fatalf("expected failures for blocked backdrops and conflicting subtitle: %+v", blockedExport)
	}
	existingSubBytes, err := os.ReadFile(nasSubPath)
	if err != nil || string(existingSubBytes) != "existing-different-subtitle" {
		t.Fatalf("export overwrote existing conflicting NAS subtitle: %q err=%v", string(existingSubBytes), err)
	}
	if err := os.Remove(backdropsBlocker); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(nasSubPath); err != nil {
		t.Fatal(err)
	}

	// 4b. When running non-root, also test actual EACCES read-only directory behavior.
	if os.Geteuid() != 0 {
		if err := os.Chmod(movieDir, 0o555); err != nil {
			t.Fatal(err)
		}
		roExport, err := store.SyncDetachedMetadata(ctx, actor, DetachedMetadataSyncExport, false)
		_ = os.Chmod(movieDir, 0o755)
		if err != nil {
			t.Fatalf("export to read-only dir should return report, got error: %v", err)
		}
		if roExport.BackgroundClips.Failed != 1 || roExport.AudioWaveforms.Failed != 1 ||
			roExport.SubtitleTimelines.Failed != 1 || roExport.Subtitles.Failed != 1 {
			t.Fatalf("expected read-only failures on all 4 export buckets: %+v", roExport)
		}
		for _, issue := range roExport.Issues {
			if issue.Reason != "target_not_writable" {
				t.Fatalf("expected target_not_writable issue reason, got %+v", issue)
			}
		}
	}

	// 4c. Writable NAS export preview and apply.
	exportPreview, err := store.SyncDetachedMetadata(ctx, actor, DetachedMetadataSyncExport, true)
	if err != nil {
		t.Fatalf("export preview failed: %v", err)
	}
	if !exportPreview.DryRun || exportPreview.Direction != DetachedMetadataSyncExport ||
		exportPreview.BackgroundClips.ToCopy != 1 || exportPreview.AudioWaveforms.ToCopy != 1 ||
		exportPreview.SubtitleTimelines.ToCopy != 1 || exportPreview.Subtitles.ToCopy != 1 ||
		len(exportPreview.Issues) != 0 {
		t.Fatalf("unexpected export preview: %+v", exportPreview)
	}

	exported, err := store.SyncDetachedMetadata(ctx, actor, DetachedMetadataSyncExport, false)
	if err != nil {
		t.Fatalf("apply export failed: %v", err)
	}
	if exported.BackgroundClips.Copied != 1 || exported.AudioWaveforms.Copied != 1 ||
		exported.SubtitleTimelines.Copied != 1 || exported.Subtitles.Copied != 1 ||
		len(exported.Issues) != 0 {
		t.Fatalf("unexpected export report: %+v", exported)
	}

	// Second export must be idempotent (all 4 buckets skip).
	secondExport, err := store.SyncDetachedMetadata(ctx, actor, DetachedMetadataSyncExport, false)
	if err != nil {
		t.Fatalf("second export failed: %v", err)
	}
	if secondExport.BackgroundClips.Skipped != 1 || secondExport.BackgroundClips.Copied != 0 ||
		secondExport.AudioWaveforms.Skipped != 1 || secondExport.AudioWaveforms.Copied != 0 ||
		secondExport.SubtitleTimelines.Skipped != 1 || secondExport.SubtitleTimelines.Copied != 0 ||
		secondExport.Subtitles.Skipped != 1 || secondExport.Subtitles.Copied != 0 ||
		len(secondExport.Issues) != 0 {
		t.Fatalf("second export was not idempotent: %+v", secondExport)
	}

	// Reopen store WITHOUT GOBY_METADATA_DIR and verify all 4 exported artifacts are readable from NAS!
	if err := store.Close(ctx); err != nil {
		t.Fatal(err)
	}
	nasAgain, err := New(pool, prober, []string{root})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nasAgain.Close(context.Background()) })

	bgFile, bgMeta, err := nasAgain.OpenBackgroundPreviewFor(ctx, viewerSubject, itemID)
	if err != nil || !bgMeta.Available {
		t.Fatalf("NAS background clip after export failed: %+v %v", bgMeta, err)
	}
	gotBG, _ := io.ReadAll(bgFile)
	_ = bgFile.Close()
	if !bytes.Equal(gotBG, bgPayload) {
		t.Fatal("NAS exported background clip mismatch")
	}
	if gotWF, gotWFMeta, err := nasAgain.ReadAudioWaveformFor(ctx, viewerSubject, itemID); err != nil || !gotWFMeta.Available || len(gotWF.Tracks) != 1 {
		t.Fatalf("NAS exported audio waveform failed: %+v %v", gotWFMeta, err)
	}
	if gotST, gotSTMeta, err := nasAgain.ReadSubtitleTimelineFor(ctx, viewerSubject, itemID); err != nil || !gotSTMeta.Available || len(gotST.Tracks) != 2 {
		t.Fatalf("NAS exported subtitle timeline failed: %+v %v", gotSTMeta, err)
	}
	if gotSub, err := nasAgain.ReadSubtitleFor(ctx, viewerSubject, itemID, media.SourceID(itemID), subIndex); err != nil || !bytes.Equal(gotSub.Data, srtContent) || gotSub.Info.Detached {
		t.Fatalf("NAS exported subtitle failed: detached=%t len=%d err=%v", gotSub.Info.Detached, len(gotSub.Data), err)
	}
}

func buildTestTarGz(t *testing.T, entries []struct {
	hdr  tar.Header
	body []byte
}) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := e.hdr
		if h.Typeflag == 0 {
			h.Typeflag = tar.TypeReg
		}
		if h.Typeflag == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if h.Mode == 0 {
			h.Mode = 0o600
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg && len(e.body) > 0 {
			if _, err := tw.Write(e.body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestDetachedMetadataBackupRejectsMaliciousAndCorruptArchives(t *testing.T) {
	prober := mediaSourceTestProber{inner: detachedMetadataTestProber{}}
	ctx, pool, defaultStore, root, _ := libraryIntegrationStore(t, prober)
	if err := defaultStore.Close(ctx); err != nil {
		t.Fatal(err)
	}
	actor := metadataEditTestActor(t, ctx, pool, "detached-security-admin")

	metaDir := filepath.Join(t.TempDir(), "metadata")
	store, err := New(pool, prober, []string{root}, WithMetadataDir(metaDir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close(context.Background()) })

	goodPayload := []byte("valid-artwork-bytes-for-test")
	goodSum := sha256.Sum256(goodPayload)
	goodHash := hex.EncodeToString(goodSum[:])
	goodRel := "artwork/" + goodHash[:2] + "/" + goodHash

	validManifestBytes, err := json.Marshal(DetachedMetadataBackupManifest{
		Format:     detachedMetadataBackupFormat,
		CreatedAt:  time.Now().UTC(),
		TotalFiles: 1,
		TotalBytes: int64(len(goodPayload)),
		Files: []DetachedMetadataBackupEntry{{
			Path:   goodRel,
			Bucket: metadataBucketArtwork,
			Size:   int64(len(goodPayload)),
			SHA256: goodHash,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		data []byte
	}{
		{
			name: "not gzip",
			data: []byte("plain text not gzip"),
		},
		{
			name: "path traversal top-level",
			data: buildTestTarGz(t, []struct {
				hdr  tar.Header
				body []byte
			}{
				{hdr: tar.Header{Name: "../escape.txt"}, body: []byte("evil")},
				{hdr: tar.Header{Name: "manifest.json"}, body: validManifestBytes},
			}),
		},
		{
			name: "path traversal inside files/",
			data: buildTestTarGz(t, []struct {
				hdr  tar.Header
				body []byte
			}{
				{hdr: tar.Header{Name: "files/artwork/aa/../../../escape.txt"}, body: []byte("evil")},
				{hdr: tar.Header{Name: "manifest.json"}, body: validManifestBytes},
			}),
		},
		{
			name: "symlink entry",
			data: buildTestTarGz(t, []struct {
				hdr  tar.Header
				body []byte
			}{
				{hdr: tar.Header{Name: "files/" + goodRel, Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}},
				{hdr: tar.Header{Name: "manifest.json"}, body: validManifestBytes},
			}),
		},
		{
			name: "hardlink entry",
			data: buildTestTarGz(t, []struct {
				hdr  tar.Header
				body []byte
			}{
				{hdr: tar.Header{Name: "files/" + goodRel, Typeflag: tar.TypeLink, Linkname: "/etc/passwd"}},
				{hdr: tar.Header{Name: "manifest.json"}, body: validManifestBytes},
			}),
		},
		{
			name: "corrupted file checksum mismatch",
			data: buildTestTarGz(t, []struct {
				hdr  tar.Header
				body []byte
			}{
				{hdr: tar.Header{Name: "files/" + goodRel}, body: []byte("tampered-artwork-bytes-4test")},
				{hdr: tar.Header{Name: "manifest.json"}, body: validManifestBytes},
			}),
		},
		{
			name: "missing manifest",
			data: buildTestTarGz(t, []struct {
				hdr  tar.Header
				body []byte
			}{
				{hdr: tar.Header{Name: "files/" + goodRel}, body: goodPayload},
			}),
		},
		{
			name: "extra unmanifested file",
			data: func() []byte {
				other := []byte("other-artwork-bytes")
				otherSum := sha256.Sum256(other)
				otherHash := hex.EncodeToString(otherSum[:])
				return buildTestTarGz(t, []struct {
					hdr  tar.Header
					body []byte
				}{
					{hdr: tar.Header{Name: "files/" + goodRel}, body: goodPayload},
					{hdr: tar.Header{Name: "files/artwork/" + otherHash[:2] + "/" + otherHash}, body: other},
					{hdr: tar.Header{Name: "manifest.json"}, body: validManifestBytes},
				})
			}(),
		},
		{
			name: "unknown bucket path",
			data: buildTestTarGz(t, []struct {
				hdr  tar.Header
				body []byte
			}{
				{hdr: tar.Header{Name: "files/unknown/ab/abcd/data.bin"}, body: []byte("abc")},
				{hdr: tar.Header{Name: "manifest.json"}, body: validManifestBytes},
			}),
		},
		{
			name: "trailing garbage after gzip stream",
			data: append(buildTestTarGz(t, []struct {
				hdr  tar.Header
				body []byte
			}{
				{hdr: tar.Header{Name: "files/" + goodRel}, body: goodPayload},
				{hdr: tar.Header{Name: "manifest.json"}, body: validManifestBytes},
			}), []byte("trailing-junk")...),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := store.RestoreDetachedMetadataBackup(ctx, actor, bytes.NewReader(tc.data), DetachedMetadataRestoreOptions{
				ConflictPolicy: DetachedMetadataRestoreSkipExisting,
			})
			if !errors.Is(err, ErrDetachedMetadataArchiveInvalid) {
				t.Fatalf("expected ErrDetachedMetadataArchiveInvalid for %s, got %v", tc.name, err)
			}
			// Verify no files or staging dirs were left behind in GOBY_METADATA_DIR.
			entries, readErr := os.ReadDir(metaDir)
			if readErr != nil {
				t.Fatal(readErr)
			}
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), ".restore-stage-") {
					t.Fatalf("staging directory leaked after failed restore: %s", e.Name())
				}
			}
			status, statusErr := store.GetDetachedMetadataStatus(ctx, actor)
			if statusErr != nil || status.TotalFiles != 0 {
				t.Fatalf("failed restore modified metadata directory: %+v err=%v", status, statusErr)
			}
		})
	}
}
