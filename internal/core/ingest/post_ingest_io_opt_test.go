package ingest

import (
	"bytes"
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/pg"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
	"github.com/moooyo/goby/internal/platform/storage"
)

func TestComputeFingerprintWithHeadParityAndPrefix(t *testing.T) {
	sizes := []int{
		0,
		17,
		FingerprintWindowBytes,
		FingerprintWindowBytes + 1024,
		3*FingerprintWindowBytes - 1,
		3 * FingerprintWindowBytes,
		4*FingerprintWindowBytes + 123,
	}
	for _, sz := range sizes {
		data := make([]byte, sz)
		for i := range data {
			data[i] = byte((i*37 + 13) & 0xff)
		}
		ra := bytes.NewReader(data)
		wantFP, err := ComputeFingerprint(ra, int64(sz))
		if err != nil {
			t.Fatalf("ComputeFingerprint(size=%d): %v", sz, err)
		}
		gotFP, head, err := ComputeFingerprintWithHead(ra, int64(sz))
		if err != nil {
			t.Fatalf("ComputeFingerprintWithHead(size=%d): %v", sz, err)
		}
		if gotFP != wantFP {
			t.Fatalf("size=%d: fp=%q, want %q", sz, gotFP, wantFP)
		}
		wantHeadLen := min(sz, FingerprintWindowBytes)
		if len(head) != wantHeadLen {
			t.Fatalf("size=%d: head len=%d, want %d", sz, len(head), wantHeadLen)
		}
		if !bytes.Equal(head, data[:wantHeadLen]) {
			t.Fatalf("size=%d: head bytes mismatch", sz)
		}
	}
}

func TestPG17UpdateAssetProbeFactsCoalescesFontsLocalIngestAndSkipsSearchTouch(t *testing.T) {
	pools := pgtest.OpenPools(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	db := pools.Background
	var libID int64
	if err := db.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('OptMovies', 'movie', '/media/opt') RETURNING id`).Scan(&libID); err != nil {
		t.Fatalf("insert library: %v", err)
	}

	repo := NewPGRepository(db)
	recs, err := repo.UpsertBatch(ctx, libID, IngestBatch{
		Assets: []ScannedAsset{
			{
				RelPath:     "Film (2025)/Film (2025).mkv",
				FileSize:    50_000_000,
				MtimeNS:     1_700_000_000_000_000_000,
				Fingerprint: "pf1:00112233445566778899aabbccddeeff",
				Parsed: ParsedMedia{
					Kind:         ItemKindMovie,
					CanonicalKey: "movie:film:2025",
					Title:        "Film",
					SortTitle:    "film",
					ReleaseYear:  2025,
				},
				Facts: probe.AssetFacts{
					Container:   "mkv",
					ProbeSource: probe.SourcePending,
				},
				MediaRevision: 1,
			},
		},
	})
	if err != nil || len(recs) != 1 {
		t.Fatalf("BulkUpsertBatch = (%d recs, %v)", len(recs), err)
	}
	rec := recs[0]

	// Backdate search_updated_at so any unintended touch by UpdateAssetProbeFacts is immediately detectable.
	oldSearchTS := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if _, err := db.Exec(ctx, `UPDATE catalog_items SET search_updated_at = $2 WHERE id = $1`, rec.ItemID, oldSearchTS); err != nil {
		t.Fatalf("backdate search_updated_at: %v", err)
	}
	// Seed a transient hint to verify atomic MarkLocalIngestRevision clears it.
	if _, err := db.Exec(ctx, `UPDATE media_assets SET local_ingest_hints = '{"subtitle_digest":"abc"}'::jsonb WHERE id = $1`, rec.AssetID); err != nil {
		t.Fatalf("seed local_ingest_hints: %v", err)
	}

	// Verify ClaimPendingLocalIngestAssets returns MtimeNS.
	claimed, err := repo.ClaimPendingLocalIngestAssets(ctx, 0, 10)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("ClaimPendingLocalIngestAssets = (%d, %v)", len(claimed), err)
	}
	if claimed[0].MtimeNS != 1_700_000_000_000_000_000 {
		t.Fatalf("claimed MtimeNS = %d, want 1700000000000000000", claimed[0].MtimeNS)
	}

	const fontBlob = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	updated, itemIDs, err := repo.UpdateAssetProbeFactsWithOptions(ctx, rec.AssetID, 1, probe.AssetFacts{
		Container:   "mkv",
		DurationMS:  7_200_000,
		BitrateBPS:  12_000_000,
		ProbeSource: probe.SourceRust,
		Streams: []probe.StreamFacts{
			{Index: 0, Kind: probe.KindVideo, Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10},
			{Index: 1, Kind: probe.KindAudio, Codec: "aac", Channels: 2, SampleRate: 48000},
		},
		Chapters: []probe.ChapterFacts{
			{StartMS: 0, EndMS: 60_000, Title: "Prologue"},
		},
	}, ProbePersistOptions{
		Attachments: []ProbeAttachment{
			{Filename: "AnimeFont.ttf", MimeType: "font/ttf", BlobKey: fontBlob},
		},
		MarkLocalIngestRevision: true,
	})
	if err != nil || !updated {
		t.Fatalf("UpdateAssetProbeFactsWithOptions = (%v, %v, %v)", updated, itemIDs, err)
	}
	if len(itemIDs) != 1 || itemIDs[0] != rec.ItemID {
		t.Fatalf("itemIDs = %v, want [%d]", itemIDs, rec.ItemID)
	}

	// 1. search_updated_at must NOT have been touched by probe facts.
	var gotSearchTS time.Time
	if err := db.QueryRow(ctx, `SELECT search_updated_at FROM catalog_items WHERE id = $1`, rec.ItemID).Scan(&gotSearchTS); err != nil {
		t.Fatalf("read search_updated_at: %v", err)
	}
	if !gotSearchTS.UTC().Equal(oldSearchTS) {
		t.Fatalf("search_updated_at was unexpectedly modified: got %v, want %v", gotSearchTS.UTC(), oldSearchTS)
	}

	// 2. Inline font attachment + local_ingest_revision + cleared hints persisted atomically.
	var (
		localRev int32
		hintsNil bool
		attsRaw  []byte
	)
	if err := db.QueryRow(ctx, `
		SELECT local_ingest_revision, (local_ingest_hints IS NULL), attachments
		FROM media_assets WHERE id = $1`, rec.AssetID).Scan(&localRev, &hintsNil, &attsRaw); err != nil {
		t.Fatalf("read media_assets: %v", err)
	}
	if localRev != 1 || !hintsNil {
		t.Fatalf("local_ingest_revision=%d hintsNil=%v, want (1, true)", localRev, hintsNil)
	}
	atts, err := pg.DecodeAssetAttachments(attsRaw)
	if err != nil || len(atts) != 1 || atts[0].Filename != "AnimeFont.ttf" || atts[0].BlobKey != fontBlob {
		t.Fatalf("attachments = (%+v, %v), want AnimeFont.ttf", atts, err)
	}
}

func TestScannerWakesLocalIngestSweeperPerBatch(t *testing.T) {
	repo := newMemoryRepo()
	var wakes atomic.Int32
	scanner := NewScanner(repo, nil, nil, ScannerConfig{
		Workers:   2,
		BatchSize: 2,
		OnLocalIngestPending: func() {
			wakes.Add(1)
		},
	})
	be := storage.NewMemoryBackend()
	t0 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC).UnixNano()
	for i := 1; i <= 5; i++ {
		name := "Movies/Film " + string(rune('0'+i)) + " (2025)/Film " + string(rune('0'+i)) + " (2025).mkv"
		if err := be.Put(name, []byte("mkv-bytes"), t0, ""); err != nil {
			t.Fatalf("Put(%s): %v", name, err)
		}
	}
	stats, err := scanner.ScanLibrary(context.Background(), LibraryTarget{
		LibraryID: 1,
		Kind:      LibraryKindMovie,
		Backend:   be,
	})
	if err != nil {
		t.Fatalf("ScanLibrary: %v", err)
	}
	if stats.Upserted != 5 {
		t.Fatalf("Upserted = %d, want 5", stats.Upserted)
	}
	// 5 files with BatchSize=2 commits 3 batches -> at least 3 per-batch wakes!
	if got := wakes.Load(); got < 3 {
		t.Fatalf("OnLocalIngestPending wakes = %d, want >= 3 (per-batch overlap)", got)
	}
}
