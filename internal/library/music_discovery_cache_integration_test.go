package library

import (
	"strconv"
	"testing"
)

func TestMusicCatalogSnapshotLinearizabilityOnDirectMutations(t *testing.T) {
	ctx, pool, store, _, adminID := libraryIntegrationStore(t, &libraryFixtureProber{})
	seedLibraryQueryFixture(t, ctx, pool)
	// Seed a compact music catalog with 2 artists, 2 albums, 2 tracks, and 2 genres.
	if _, err := pool.Exec(ctx, `
		INSERT INTO libraries(id, name, collection_type) VALUES ('snap-music', 'Snap Music', 'music') ON CONFLICT DO NOTHING;
		INSERT INTO library_roots(id, library_id, path, allowed_path, relative_path)
		VALUES ('snap-root', 'snap-music', '/snap/music', '/snap/music', '') ON CONFLICT DO NOTHING;
		INSERT INTO items(id, library_id, root_id, parent_id, name, sort_name, type, path, relative_path, is_folder)
		VALUES
			('snap-alb-1', 'snap-music', 'snap-root', NULL, 'Album One', 'album one', 'MusicAlbum', '/snap/music/a1', 'a1', true),
			('snap-alb-2', 'snap-music', 'snap-root', NULL, 'Album Two', 'album two', 'MusicAlbum', '/snap/music/a2', 'a2', true);
		INSERT INTO items(id, library_id, root_id, parent_id, name, sort_name, type, path, relative_path, is_folder, media, file_identity, file_size, modified_at)
		VALUES
			('snap-trk-1', 'snap-music', 'snap-root', 'snap-alb-1', 'Song One', 'song one', 'Audio', '/snap/music/a1/s1.flac', 'a1/s1.flac', false,
				'{"ProbeVersion":8,"FileChangeTimeNs":1700000000000000001,"DurationTicks":1800000000,"Size":1024,"Streams":[{"CodecType":"audio"}]}'::jsonb,
				'fid-snap-1', 1024, now()),
			('snap-trk-2', 'snap-music', 'snap-root', 'snap-alb-2', 'Song Two', 'song two', 'Audio', '/snap/music/a2/s2.flac', 'a2/s2.flac', false,
				'{"ProbeVersion":8,"FileChangeTimeNs":1700000000000000002,"DurationTicks":1800000000,"Size":2048,"Streams":[{"CodecType":"audio"}]}'::jsonb,
				'fid-snap-2', 2048, now());
		INSERT INTO catalog_entities(kind, name, normalized_hash) VALUES
			('MusicArtist', 'Snap Artist A', sha256('snap artist a'::bytea)),
			('MusicArtist', 'Snap Artist B', sha256('snap artist b'::bytea)),
			('Genre', 'Snap Jazz', sha256('snap jazz'::bytea));
	`); err != nil {
		t.Fatal(err)
	}
	var artistA, artistB, genreJazz int64
	if err := pool.QueryRow(ctx, `SELECT id FROM catalog_entities WHERE kind='MusicArtist' AND name='Snap Artist A'`).Scan(&artistA); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT id FROM catalog_entities WHERE kind='MusicArtist' AND name='Snap Artist B'`).Scan(&artistB); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT id FROM catalog_entities WHERE kind='Genre' AND name='Snap Jazz'`).Scan(&genreJazz); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO item_entities(item_id, entity_id, position, display_name, credit_type, credit_group) VALUES
			('snap-alb-1', $1, 1, 'Snap Artist A', 'AlbumArtist', 2),
			('snap-alb-2', $2, 1, 'Snap Artist B', 'AlbumArtist', 2),
			('snap-trk-1', $1, 1, 'Snap Artist A', 'Artist', 1),
			('snap-trk-2', $2, 1, 'Snap Artist B', 'Artist', 1),
			('snap-trk-1', $3, 1, 'Snap Jazz', '', 0),
			('snap-trk-2', $3, 1, 'Snap Jazz', '', 0);
	`, artistA, artistB, genreJazz); err != nil {
		t.Fatal(err)
	}

	// Warm the catalog_epoch snapshot via InstantMix & SimilarArtists.
	mix1, err := store.QueryInstantMix(ctx, MusicMixSeed{Kind: "Song", ID: "snap-trk-1"}, InstantMixQuery{
		Query: Query{UserID: adminID, Limit: 50},
	})
	if err != nil {
		t.Fatal(err)
	}
	if mix1.TotalRecordCount < 2 || len(mix1.Items) < 2 || mix1.Items[0].ID != "snap-trk-1" {
		t.Fatalf("unexpected initial instant mix: total=%d items=%+v", mix1.TotalRecordCount, queryItemIDs(mix1.Items))
	}
	sim1, err := store.QuerySimilarArtists(ctx, strconv.FormatInt(artistA, 10), SimilarQuery{
		Query: Query{UserID: adminID, Limit: 10, Projection: QueryProjection{EntitySourceCountsDisabled: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(sim1.Items) != 1 || sim1.Items[0].ID != artistB {
		t.Fatalf("expected Snap Artist B similar to Snap Artist A, got %+v", sim1.Items)
	}

	// 1. Direct SQL mutation on items (file_size mismatch makes snap-trk-2 unplayable)
	// must invalidate the catalog_epoch snapshot immediately.
	if _, err := pool.Exec(ctx, `UPDATE items SET file_size = 9999 WHERE id = 'snap-trk-2'`); err != nil {
		t.Fatal(err)
	}
	mix2, err := store.QueryInstantMix(ctx, MusicMixSeed{Kind: "Song", ID: "snap-trk-1"}, InstantMixQuery{
		Query: Query{UserID: adminID, Limit: 50},
	})
	if err != nil {
		t.Fatal(err)
	}
	if mix2.TotalRecordCount != mix1.TotalRecordCount-1 {
		t.Fatalf("instant mix did not observe direct items mutation: before=%d after=%d", mix1.TotalRecordCount, mix2.TotalRecordCount)
	}

	// 2. Direct SQL mutation on item_entities (removing shared genre without
	// touching items) must be observed immediately by SimilarArtists.
	if _, err := pool.Exec(ctx, `DELETE FROM item_entities WHERE item_id = 'snap-trk-2' AND entity_id = $1`, genreJazz); err != nil {
		t.Fatal(err)
	}
	sim2, err := store.QuerySimilarArtists(ctx, strconv.FormatInt(artistA, 10), SimilarQuery{
		Query: Query{UserID: adminID, Limit: 10, Projection: QueryProjection{EntitySourceCountsDisabled: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(sim2.Items) != 0 {
		t.Fatalf("similar artists did not observe direct item_entities mutation: got %+v", sim2.Items)
	}
}
