//go:build linux

package library

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/providers"
)

type detachedMetadataTestProber struct{}

func (detachedMetadataTestProber) ProbeFileJoinedContract() bool { return true }
func (detachedMetadataTestProber) ProbeFile(_ context.Context, file *os.File) (media.Info, error) {
	stat, err := file.Stat()
	if err != nil {
		return media.Info{}, err
	}
	return media.Info{
		Container:        "matroska,webm",
		Size:             stat.Size(),
		DurationTicks:    120 * media.TicksPerSecond,
		FormatStartKnown: true,
		Streams: []media.Stream{
			{Index: 0, CodecType: "video", Codec: "h264", Width: 1920, Height: 1080},
			{Index: 1, CodecType: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, ChannelLayout: "stereo"},
			{Index: 2, CodecType: "subtitle", Codec: "hdmv_pgs_subtitle", TimeBase: "1/90000"},
			{Index: 3, CodecType: "subtitle", Codec: "dvd_subtitle", TimeBase: "1/1000"},
		},
	}, nil
}

func detachedTestJPEG(t *testing.T, fill color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.SetRGBA(x, y, fill)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestDetachedMetadataSeparatesArtworkSidecarsSubtitlesAndPrunesOrphans(t *testing.T) {
	prober := mediaSourceTestProber{inner: detachedMetadataTestProber{}}
	ctx, pool, defaultStore, root, viewer := libraryIntegrationStore(t, prober)
	if err := defaultStore.Close(ctx); err != nil {
		t.Fatal(err)
	}

	metaDir := filepath.Join(t.TempDir(), "metadata")
	store, err := New(pool, prober, []string{root}, WithMetadataDir(metaDir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	if !store.DetachedMetadataEnabled() {
		t.Fatal("expected DetachedMetadataEnabled() to be true")
	}

	actor := metadataEditTestActor(t, ctx, pool, "detached-metadata-admin")
	viewerSubject := Subject{UserID: viewer}

	// Phase 1: Local sidecar artwork mirroring and zero-NAS serving.
	moviePath := libraryIntegrationFile(t, root, "movies/Detached (2025)/Detached (2025).mkv", "video:detached-movie")
	posterBytes := detachedTestJPEG(t, color.RGBA{R: 20, G: 120, B: 220, A: 255})
	posterPath := filepath.Join(filepath.Dir(moviePath), "poster.jpg")
	if err := os.WriteFile(posterPath, posterBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	posterDigest := sha256.Sum256(posterBytes)
	posterHash := hex.EncodeToString(posterDigest[:])

	lib := libraryIntegrationCreate(t, ctx, store, "Detached Movies", "movies", filepath.Join(root, "movies"))
	libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")

	var itemID string
	if err := pool.QueryRow(ctx, `SELECT id FROM items WHERE path=$1`, moviePath).Scan(&itemID); err != nil {
		t.Fatal(err)
	}

	mirroredPath := filepath.Join(metaDir, metadataBucketArtwork, posterHash[:2], posterHash)
	if info, err := os.Stat(mirroredPath); err != nil || info.Size() != int64(len(posterBytes)) {
		t.Fatalf("scanned poster was not mirrored to %s: info=%v err=%v", mirroredPath, info, err)
	}

	// Remove NAS poster file to prove browsing serves strictly from GOBY_METADATA_DIR.
	if err := os.Remove(posterPath); err != nil {
		t.Fatal(err)
	}
	inspected, fast, err := store.InspectImageFor(ctx, viewerSubject, itemID, "Primary", 0)
	if err != nil || !fast || inspected.Tag != posterHash {
		t.Fatalf("InspectImageFor after NAS poster removal: fast=%t tag=%q err=%v", fast, inspected.Tag, err)
	}
	rc, img, err := store.OpenImageContentFor(ctx, viewerSubject, itemID, "Primary", 0)
	if err != nil {
		t.Fatalf("OpenImageContentFor after NAS poster removal: %v", err)
	}
	gotPoster, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !bytes.Equal(gotPoster, posterBytes) || img.Tag != posterHash {
		t.Fatalf("mirrored poster bytes mismatch: len=%d err=%v", len(gotPoster), err)
	}

	// Restore poster.jpg before the Phase 3 rescan so item_images keeps its live reference
	// for the Phase 4 orphan-pruning check.
	if err := os.WriteFile(posterPath, posterBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// Phase 2: Derived sidecars (background clip, audio waveform, subtitle timeline)
	// succeed when the media directory is read-only and never create NAS backdrops/.
	movieDir := filepath.Dir(moviePath)
	if err := os.Chmod(movieDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(movieDir, 0o755) })

	fence := AnalysisFence(func(OwnedTx) error { return nil })

	// 2a. Background clip
	if _, err := store.QueueBackgroundPreviews(ctx, actor, AnalysisSelection{ItemIDs: []string{itemID}}, "bg-detached-1"); err != nil {
		t.Fatal(err)
	}
	bgJob, err := store.ClaimBackgroundPreview(ctx, fence, lib.ID, "bg-run-1", "bg-child-1")
	if err != nil || bgJob == nil {
		t.Fatalf("claim background preview: %+v %v", bgJob, err)
	}
	bgPayload := []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom-detached-background-clip-payload")
	bgArtifact, err := store.GenerateBackgroundClip(ctx, *bgJob, fence, func(work context.Context, input *os.File, source MediaFile, job BackgroundPreviewJob, output io.Writer) (media.BackgroundClipSummary, error) {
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
	})
	if err != nil || !bgArtifact.Available || bgArtifact.Reused {
		t.Fatalf("GenerateBackgroundClip on read-only media dir failed: %+v %v", bgArtifact, err)
	}
	if err := store.CompleteBackgroundPreview(ctx, fence, *bgJob, BackgroundPreviewResult{}); err != nil {
		t.Fatal(err)
	}

	// 2b. Audio waveform
	if _, err := store.QueueAudioWaveforms(ctx, actor, AnalysisSelection{ItemIDs: []string{itemID}}, "wf-detached-1"); err != nil {
		t.Fatal(err)
	}
	wfJob, err := store.ClaimAudioWaveform(ctx, fence, lib.ID, "wf-run-1", "wf-child-1")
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
	wfArtifact, err := store.GenerateAudioWaveform(ctx, *wfJob, fence, func(work context.Context, input *os.File, source MediaFile, job AudioWaveformJob, output io.Writer) (media.AudioWaveformSummary, error) {
		if _, err := io.ReadAll(input); err != nil {
			return media.AudioWaveformSummary{}, err
		}
		if _, err := output.Write(wfBytes); err != nil {
			return media.AudioWaveformSummary{}, err
		}
		return wfData.Summary(int64(len(wfBytes))), nil
	})
	if err != nil || !wfArtifact.Available || wfArtifact.Reused {
		t.Fatalf("GenerateAudioWaveform on read-only media dir failed: %+v %v", wfArtifact, err)
	}
	if err := store.CompleteAudioWaveform(ctx, fence, *wfJob, AudioWaveformResult{}); err != nil {
		t.Fatal(err)
	}

	// 2c. Subtitle timeline
	if _, err := store.QueueSubtitleTimelines(ctx, actor, AnalysisSelection{ItemIDs: []string{itemID}}, "st-detached-1"); err != nil {
		t.Fatal(err)
	}
	stJob, err := store.ClaimSubtitleTimeline(ctx, fence, lib.ID, "st-run-1", "st-child-1")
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
	stArtifact, err := store.GenerateSubtitleTimeline(ctx, *stJob, fence, func(work context.Context, input *os.File, source MediaFile, job SubtitleTimelineJob, output io.Writer) (media.SubtitleTimelineSummary, error) {
		if _, err := io.ReadAll(input); err != nil {
			return media.SubtitleTimelineSummary{}, err
		}
		if _, err := output.Write(stBytes); err != nil {
			return media.SubtitleTimelineSummary{}, err
		}
		return stData.Summary(int64(len(stBytes))), nil
	})
	if err != nil || !stArtifact.Available || stArtifact.Reused {
		t.Fatalf("GenerateSubtitleTimeline on read-only media dir failed: %+v %v", stArtifact, err)
	}
	if err := store.CompleteSubtitleTimeline(ctx, fence, *stJob, SubtitleTimelineResult{}); err != nil {
		t.Fatal(err)
	}

	// Phase 3: Online subtitle download on read-only media directory.
	sourceTag, err := store.CheckWritableSubtitleTarget(ctx, actor, itemID, "")
	if err != nil || sourceTag == "" {
		t.Fatalf("CheckWritableSubtitleTarget on read-only media dir failed: tag=%q err=%v", sourceTag, err)
	}
	srtContent := []byte("1\n00:00:01,000 --> 00:00:03,000\nDetached subtitle line.\n")
	download := providers.SubtitleDownload{
		Provider: "opensubtitles",
		RemoteID: "detached-remote-1",
		Language: "en",
		Format:   "srt",
		Data:     srtContent,
	}
	if err := store.RegisterDownloadedSubtitleForSource(ctx, actor, itemID, sourceTag, download); err != nil {
		t.Fatalf("RegisterDownloadedSubtitleForSource on read-only media dir failed: %v", err)
	}
	subIndex, err := store.DownloadedSubtitleIndex(ctx, actor, itemID, "detached-remote-1")
	if err != nil || subIndex <= 0 {
		t.Fatalf("DownloadedSubtitleIndex failed: index=%d err=%v", subIndex, err)
	}

	// Verify ZERO backdrops/ or subtitle files were created in the NAS media directory.
	nasEntries, err := os.ReadDir(movieDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(nasEntries) != 2 {
		t.Fatalf("detached mode unexpectedly wrote files into NAS media directory: %v", nasEntries)
	}
	for _, entry := range nasEntries {
		if entry.Name() != filepath.Base(moviePath) && entry.Name() != "poster.jpg" {
			t.Fatalf("unexpected NAS file created in detached mode: %s", entry.Name())
		}
	}

	// Ordinary rescan must preserve the detached subtitle.
	libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
	if idxAfterScan, err := store.DownloadedSubtitleIndex(ctx, actor, itemID, "detached-remote-1"); err != nil || idxAfterScan != subIndex {
		t.Fatalf("library rescan lost detached subtitle: before=%d after=%d err=%v", subIndex, idxAfterScan, err)
	}

	// Move the NAS media directory aside (simulating completely offline/unmounted NAS;
	// effective even when tests run as root) and verify all detached reads and
	// subtitle deletion succeed with ZERO NAS I/O!
	offlineDir := movieDir + ".offline"
	if err := os.Chmod(movieDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(movieDir, offlineDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Rename(offlineDir, movieDir) })

	bgReadFile, bgReadMeta, err := store.OpenBackgroundPreviewFor(ctx, viewerSubject, itemID)
	if err != nil || !bgReadMeta.Available {
		t.Fatalf("OpenBackgroundPreviewFor with offline NAS failed: %+v %v", bgReadMeta, err)
	}
	gotBG, _ := io.ReadAll(bgReadFile)
	_ = bgReadFile.Close()
	if !bytes.Equal(gotBG, bgPayload) {
		t.Fatalf("detached background clip payload mismatch")
	}

	gotWFData, gotWFMeta, err := store.ReadAudioWaveformFor(ctx, viewerSubject, itemID)
	if err != nil || !gotWFMeta.Available || len(gotWFData.Tracks) != 1 {
		t.Fatalf("ReadAudioWaveformFor with offline NAS failed: %+v %v", gotWFMeta, err)
	}

	gotSTData, gotSTMeta, err := store.ReadSubtitleTimelineFor(ctx, viewerSubject, itemID)
	if err != nil || !gotSTMeta.Available || len(gotSTData.Tracks) != 2 {
		t.Fatalf("ReadSubtitleTimelineFor with offline NAS failed: %+v %v", gotSTMeta, err)
	}

	gotSub, err := store.ReadSubtitleFor(ctx, viewerSubject, itemID, media.SourceID(itemID), subIndex)
	if err != nil || !bytes.Equal(gotSub.Data, srtContent) || !gotSub.Info.Detached {
		t.Fatalf("ReadSubtitleFor with offline NAS failed: detached=%t len=%d err=%v", gotSub.Info.Detached, len(gotSub.Data), err)
	}

	// Deleting the detached subtitle works with offline NAS and removes the local file.
	if _, err := pool.Exec(ctx, `UPDATE users SET policy = policy || '{"EnableSubtitleManagement":true}'::jsonb WHERE id = $1`, actor.User.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteSubtitleAsUser(ctx, actor, itemID, subIndex); err != nil {
		t.Fatalf("DeleteSubtitleAsUser with offline NAS failed: %v", err)
	}
	if _, err := store.ReadSubtitleFor(ctx, viewerSubject, itemID, media.SourceID(itemID), subIndex); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted detached subtitle still readable: %v", err)
	}

	// Phase 4: PruneDetachedMetadata reclaims orphaned local files across all buckets
	// while preserving live artifacts, with offline NAS!
	orphanHash := strings.Repeat("f", 64)
	orphanArtDir := filepath.Join(metaDir, metadataBucketArtwork, orphanHash[:2])
	if err := os.MkdirAll(orphanArtDir, 0o700); err != nil {
		t.Fatal(err)
	}
	orphanArtPath := filepath.Join(orphanArtDir, orphanHash)
	if err := os.WriteFile(orphanArtPath, []byte("orphan-artwork"), 0o600); err != nil {
		t.Fatal(err)
	}
	orphanItemID := strings.Repeat("e", 32)
	for _, bucket := range []string{metadataBucketBackgroundClips, metadataBucketAudioWaveforms, metadataBucketSubtitleTimelines, metadataBucketSubtitles} {
		dir := filepath.Join(metaDir, bucket, orphanItemID[:2], orphanItemID)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "orphan.dat"), []byte("orphan"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	stats, err := store.pruneDetachedMetadataWithGrace(ctx, -time.Second)
	if err != nil {
		t.Fatalf("PruneDetachedMetadata failed: %v", err)
	}
	if stats.ArtworkRemoved != 1 || stats.BackgroundClipsRemoved != 1 ||
		stats.AudioWaveformsRemoved != 1 || stats.SubtitleTimelinesRemoved != 1 ||
		stats.SubtitlesRemoved != 1 {
		t.Fatalf("unexpected prune stats: %+v", stats)
	}
	if _, err := os.Stat(orphanArtPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan artwork was not removed: %v", err)
	}
	if _, err := os.Stat(mirroredPath); err != nil {
		t.Fatalf("live artwork mirror was wrongly pruned: %v", err)
	}
	if _, err := store.GetBackgroundPreviewFor(ctx, viewerSubject, itemID); err != nil {
		t.Fatalf("live background clip was wrongly pruned: %v", err)
	}
	if _, err := store.GetAudioWaveformFor(ctx, viewerSubject, itemID); err != nil {
		t.Fatalf("live audio waveform was wrongly pruned: %v", err)
	}
	if _, err := store.GetSubtitleTimelineFor(ctx, viewerSubject, itemID); err != nil {
		t.Fatalf("live subtitle timeline was wrongly pruned: %v", err)
	}
}
