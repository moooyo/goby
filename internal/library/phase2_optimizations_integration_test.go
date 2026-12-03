//go:build linux

package library

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/providers"
)

func TestReadIndexedMediaSourcePopulatesNegativeAnalysisFlags(t *testing.T) {
	prober := forceProbeVersionedFunc(func(_ context.Context, file *os.File) (media.Info, error) {
		return forceProbeTestInfo(file)
	})
	ctx, _, store, root, userID := libraryIntegrationStore(t, prober)
	moviesRoot := filepath.Join(root, "neg-flags")
	moviePath := libraryIntegrationFile(t, moviesRoot, "Clean.mp4", "video:clean")
	lib := libraryIntegrationCreate(t, ctx, store, "Negative Flags", "movies", moviesRoot)
	libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")

	item := nfoCatalogItem(t, ctx, store, userID, lib.ID, moviePath)
	file, mf, err := store.OpenMediaFor(ctx, Subject{UserID: userID}, item.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
	if !mf.Item.AnalysisProjectionChecked || mf.Item.HasDetectedIntro || mf.Item.HasDetectedCredits {
		t.Fatalf("expected negative analysis flags on clean item: checked=%t intro=%t credits=%t",
			mf.Item.AnalysisProjectionChecked, mf.Item.HasDetectedIntro, mf.Item.HasDetectedCredits)
	}
}

func TestColdMovieScanSkipsProvenEmptyLocalImageQueue(t *testing.T) {
	prober := forceProbeVersionedFunc(func(_ context.Context, file *os.File) (media.Info, error) {
		return forceProbeTestInfo(file)
	})
	ctx, pool, store, root, userID := libraryIntegrationStore(t, prober)
	store.deferLocalMetadata = true
	moviesRoot := filepath.Join(root, "cold-empty-img")
	noImgPath := libraryIntegrationFile(t, moviesRoot, "NoPoster/NoPoster.mp4", "video:no-poster")
	withImgPath := libraryIntegrationFile(t, moviesRoot, "WithPoster/WithPoster.mp4", "video:with-poster")
	imageScanTestWrite(t, filepath.Join(moviesRoot, "WithPoster", "WithPoster-poster.png"), color.White)

	lib := libraryIntegrationCreate(t, ctx, store, "Cold Empty Image Skip", "movies", moviesRoot)
	libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")

	noImgItem := nfoCatalogItem(t, ctx, store, userID, lib.ID, noImgPath)
	withImgItem := nfoCatalogItem(t, ctx, store, userID, lib.ID, withImgPath)

	var noImgQueued, withImgQueued bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM local_metadata_ingest WHERE item_id=$1 AND import_images)`, noImgItem.ID).Scan(&noImgQueued); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM local_metadata_ingest WHERE item_id=$1 AND import_images)`, withImgItem.ID).Scan(&withImgQueued); err != nil {
		t.Fatal(err)
	}
	if noImgQueued {
		t.Fatal("cold movie without disk images unexpectedly queued import_images")
	}
	if !withImgQueued {
		t.Fatal("cold movie with disk poster failed to queue import_images")
	}
}

func TestOnlineMetadataIngestRunsWithoutWaitingForLocalImagesAndCachesNegatives(t *testing.T) {
	prober := forceProbeVersionedFunc(func(_ context.Context, file *os.File) (media.Info, error) {
		return forceProbeTestInfo(file)
	})
	ctx, pool, store, root, userID := libraryIntegrationStore(t, prober)
	store.deferLocalMetadata = true
	store.enrichOnlineMetadata = true

	moviesRoot := filepath.Join(root, "online-phase2")
	matchedPath := libraryIntegrationFile(t, moviesRoot, "Matched/Matched.mp4", "video:matched")
	imageScanTestWrite(t, filepath.Join(moviesRoot, "Matched", "Matched-poster.png"), color.White)
	ambiguousPath := libraryIntegrationFile(t, moviesRoot, "Ambiguous/Ambiguous.mp4", "video:ambiguous")

	lib := libraryIntegrationCreate(t, ctx, store, "Online Phase 2", "movies", moviesRoot)
	libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")

	matched := nfoCatalogItem(t, ctx, store, userID, lib.ID, matchedPath)
	ambiguous := nfoCatalogItem(t, ctx, store, userID, lib.ID, ambiguousPath)

	// Confirm Matched still has import_images=true while import_nfo=false.
	var matchedImportImages bool
	if err := pool.QueryRow(ctx, `SELECT import_images FROM local_metadata_ingest WHERE item_id=$1`, matched.ID).Scan(&matchedImportImages); err != nil || !matchedImportImages {
		t.Fatalf("expected pending import_images on matched movie: pending=%t err=%v", matchedImportImages, err)
	}

	child, fence := metadataIngestTestWorker(t, ctx, pool, lib, TaskOnlineMetadataIngestKey)
	client := &onlineMetadataIngestFixtureProvider{configured: true}
	if err := store.EnrichIngestedOnlineMetadata(ctx, client, child, lib.ID, fence, func(ProviderProgress) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if got := nfoCatalogItem(t, ctx, store, userID, lib.ID, matchedPath).Name; got != "Provider title" {
		t.Fatalf("online ingest blocked on pending local images: got name %q, want %q", got, "Provider title")
	}
	// import_images must still remain pending for local artwork worker, while enrich_online is cleared.
	var stillImportImages, stillEnrichOnline bool
	if err := pool.QueryRow(ctx, `SELECT import_images, enrich_online FROM local_metadata_ingest WHERE item_id=$1`, matched.ID).Scan(&stillImportImages, &stillEnrichOnline); err != nil || !stillImportImages || stillEnrichOnline {
		t.Fatalf("unexpected local_metadata_ingest flags after online ingest: import_images=%t enrich_online=%t err=%v", stillImportImages, stillEnrichOnline, err)
	}

	// Second warm scan: matched movie with online-overlaid title must NOT report Updated,
	// and ambiguous movie must NOT re-query TMDB thanks to negative cache.
	warmJob := libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
	if warmJob.Error != "" || warmJob.Updated != 0 {
		t.Fatalf("warm scan falsely updated online-enriched movie: %+v", warmJob)
	}
	if _, err := pool.Exec(ctx, `UPDATE task_runs SET state='completed',finished_at=clock_timestamp() WHERE task_key=$1`, TaskOnlineMetadataIngestKey); err != nil {
		t.Fatal(err)
	}
	// Re-queue ambiguous item as if rescanned; negative cache must suppress remote Search.
	searchesBefore := len(client.searches)
	child2, fence2 := metadataIngestTestWorker(t, ctx, pool, lib, TaskOnlineMetadataIngestKey)
	if err := store.EnrichIngestedOnlineMetadata(ctx, client, child2, lib.ID, fence2, func(ProviderProgress) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if len(client.searches) != searchesBefore {
		t.Fatalf("negative cache did not suppress repeat search for ambiguous item %s: before=%d after=%d (%v)", ambiguous.ID, searchesBefore, len(client.searches), client.searches)
	}
}

type phase2OnlineImageListMock struct {
	images           []providers.RemoteImage
	validPNG         []byte
	downloadCalls    int
	listDownloads    int
	badImageID       string
}

func (m *phase2OnlineImageListMock) Status() []providers.Status {
	return []providers.Status{{ID: "tmdb", Configured: true}}
}

func (m *phase2OnlineImageListMock) Images(_ context.Context, _ providers.Selection) ([]providers.RemoteImage, error) {
	return m.images, nil
}

func (m *phase2OnlineImageListMock) DownloadImage(_ context.Context, _ providers.RemoteImage) ([]byte, error) {
	m.downloadCalls++
	return m.validPNG, nil
}

func (m *phase2OnlineImageListMock) DownloadImageFromList(_ context.Context, selected providers.RemoteImage, _ []providers.RemoteImage) ([]byte, error) {
	m.listDownloads++
	if selected.ImageID == m.badImageID {
		return []byte("not-a-valid-image"), nil
	}
	return m.validPNG, nil
}

func TestOnlineImagesUsesListDownloadAndFallsBackOnInvalidPreferredImage(t *testing.T) {
	prober := forceProbeVersionedFunc(func(_ context.Context, file *os.File) (media.Info, error) {
		return forceProbeTestInfo(file)
	})
	ctx, pool, store, root, userID := libraryIntegrationStore(t, prober)
	moviesRoot := filepath.Join(root, "online-img-fallback")
	moviePath := libraryIntegrationFile(t, moviesRoot, "Film.mp4", "video:film")
	libraryIntegrationFile(t, moviesRoot, "Film.nfo", `<movie><title>Film</title><tmdbid>555</tmdbid></movie>`)

	lib := libraryIntegrationCreate(t, ctx, store, "Online Image Fallback", "movies", moviesRoot)
	if _, err := pool.Exec(ctx, `UPDATE libraries SET options = options || '{"EnableOnlineImages":true}'::jsonb WHERE id=$1`, lib.ID); err != nil {
		t.Fatal(err)
	}
	libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
	item := nfoCatalogItem(t, ctx, store, userID, lib.ID, moviePath)

	var buf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}

	sel := providers.Selection{Provider: "tmdb", Type: "Movie", ID: "555"}
	mock := &phase2OnlineImageListMock{
		badImageID: "/corrupt-primary.webp",
		validPNG:   buf.Bytes(),
		images: []providers.RemoteImage{
			{Selection: sel, ImageType: "Primary", ImageID: "/corrupt-primary.webp"},
			{Selection: sel, ImageType: "Primary", ImageID: "/good-primary.png"},
		},
	}

	_, fence := metadataIngestTestWorker(t, ctx, pool, lib, TaskOnlineImagesKey)
	if err := store.FillMissingOnlineImages(ctx, mock, lib.ID, fence, nil); err != nil {
		t.Fatalf("FillMissingOnlineImages failed instead of falling back to second candidate: %v", err)
	}
	if mock.downloadCalls != 0 {
		t.Fatalf("expected DownloadImageFromList instead of DownloadImage, got downloadCalls=%d", mock.downloadCalls)
	}
	if mock.listDownloads != 2 {
		t.Fatalf("expected 2 list downloads (1 bad + 1 fallback), got %d", mock.listDownloads)
	}
	var storedImageID string
	if err := pool.QueryRow(ctx, `SELECT image_id FROM item_provider_images WHERE item_id=$1 AND image_type='Primary'`, item.ID).Scan(&storedImageID); err != nil || storedImageID != "/good-primary.png" {
		t.Fatalf("stored Primary image_id = %q (err=%v), want /good-primary.png", storedImageID, err)
	}
	_ = json.RawMessage(nil)
}
