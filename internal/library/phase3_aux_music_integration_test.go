//go:build linux

package library

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/media"
)

type musicWarmRefreshTrace struct {
	albumMemberReads atomic.Int64
}

func (tr *musicWarmRefreshTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "AND NOT (i.type='MusicAlbum' AND i.is_folder)") {
		tr.albumMemberReads.Add(1)
	}
	return ctx
}

func (*musicWarmRefreshTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestWarmMusicScanSkipsUnchangedAlbumRefreshAndRefreshesOnTrackChange(t *testing.T) {
	prober := &metadataMusicScanProber{}
	prober.set("01 Track.flac", &media.MusicMetadata{
		Version:     media.CurrentMusicMetadataVersion,
		Title:       "Track One",
		Album:       "Debut Album",
		Artist:      "Band",
		AlbumArtist: "Band",
		TrackNumber: 1,
		DiscNumber:  1,
	}, false)

	ctx, pool, initial, root, userID := libraryIntegrationStore(t, prober)
	trackPath := libraryIntegrationFile(t, root, "music/Debut Album/01 Track.flac", "audio:warm-music-v1")
	lib := libraryIntegrationCreate(t, ctx, initial, "Change Driven Music", "music", filepath.Join(root, "music"))
	libraryIntegrationScan(t, ctx, initial, lib.ID, "Completed")

	if err := initial.Close(ctx); err != nil {
		t.Fatal(err)
	}
	trace := &musicWarmRefreshTrace{}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = trace
	tracedPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	libraryIntegrationPoolCleanup(t, tracedPool)
	store, err := New(tracedPool, prober, []string{root})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = store.Close(cleanup)
	})

	// Warm no-op scan: neither the settled MusicAlbum folder nor the unchanged track
	// should queue refreshScannedMusicAlbums or read album members.
	trace.albumMemberReads.Store(0)
	warm := libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
	if warm.Error != "" || warm.Updated != 0 {
		t.Fatalf("unchanged warm music scan reported error/update: %+v", warm)
	}
	if reads := trace.albumMemberReads.Load(); reads != 0 {
		t.Fatalf("unchanged warm music scan refreshed album members %d times, want 0", reads)
	}

	// Updating the track file & tags must mark the album dirty and publish the new album name.
	prober.set("01 Track.flac", &media.MusicMetadata{
		Version:     media.CurrentMusicMetadataVersion,
		Title:       "Track One Remastered",
		Album:       "Debut Album (Deluxe)",
		Artist:      "Band",
		AlbumArtist: "Band",
		TrackNumber: 1,
		DiscNumber:  1,
	}, false)
	if err := os.WriteFile(trackPath, []byte("audio:warm-music-v2-longer"), 0o600); err != nil {
		t.Fatal(err)
	}
	updated := libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
	if updated.Error != "" || updated.Updated == 0 {
		t.Fatalf("changed track scan did not update: %+v", updated)
	}
	if reads := trace.albumMemberReads.Load(); reads == 0 {
		t.Fatal("changed track scan did not refresh album members")
	}
	album := nfoCatalogItem(t, ctx, store, userID, lib.ID, filepath.Dir(trackPath))
	if album.Name != "Debut Album (Deluxe)" {
		t.Fatalf("album name after track tag change = %q, want %q", album.Name, "Debut Album (Deluxe)")
	}
}
