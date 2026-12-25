package emby

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/platform/pg"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
)

const pgEmbySummarySelect = `
	SELECT ci.id, ci.library_id, ci.kind, ci.title, ci.sort_title, ci.original_title,
		ci.release_year, ci.premiere_date, ci.parental_rating, ci.community_rating, ci.added_at,
		COALESCE(ci.artwork->>'poster', ''), COALESCE(ci.artwork->>'backdrop', ''),
		COALESCE((SELECT mv.duration_ms FROM media_versions mv WHERE mv.item_id = ci.id AND mv.primary_asset_id IS NOT NULL ORDER BY mv.is_default DESC, mv.id ASC LIMIT 1), 0),
		co.series_id, co.parent_id, co.group_num, co.item_num, COALESCE(ci.tags, '{}'::text[])
	FROM catalog_items ci
	JOIN libraries l ON l.id = ci.library_id
	LEFT JOIN catalog_orderings co ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme`

type testLibraryData struct {
	Library catalog.LibraryView
	Items   []catalog.ItemSummary
}

type testCatalogRepo struct {
	mu          sync.RWMutex
	pool        *pgxpool.Pool
	pg          *catalog.PGRepository
	psPG        *playstate.PGStore
	shards      map[int64]testLibraryData
	details     map[int64]*catalog.ItemDetail
	detailCalls atomic.Int64
}

func (r *testCatalogRepo) initPG(t testing.TB) *testCatalogRepo {
	t.Helper()
	r.pool = pgtest.Open(t)
	r.pg = catalog.NewPGRepository(r.pool)
	r.psPG = playstate.NewPGStore(r.pool)
	r.syncToPG(t)
	return r
}

func optStr(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func flushSeedBatch(t testing.TB, ctx context.Context, tx pgx.Tx, b *pgx.Batch) {
	t.Helper()
	if b.Len() == 0 {
		return
	}
	br := tx.SendBatch(ctx, b)
	for i := 0; i < b.Len(); i++ {
		if _, err := br.Exec(); err != nil {
			_ = br.Close()
			t.Fatalf("pg seed batch #%d: %v", i, err)
		}
	}
	if err := br.Close(); err != nil {
		t.Fatalf("pg seed batch close: %v", err)
	}
	*b = pgx.Batch{}
}

func normLibKind(k catalog.LibraryKind) string {
	switch string(k) {
	case "movie", "tv", "music", "mixed":
		return string(k)
	case "movies":
		return "movie"
	case "series":
		return "tv"
	default:
		return "mixed"
	}
}

func (r *testCatalogRepo) syncToPG(t testing.TB) {
	t.Helper()
	ctx := context.Background()
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin seed tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	seededLibs := make(map[int64]bool)
	for id, sh := range r.shards {
		lib := sh.Library
		if lib.ID == 0 {
			lib.ID = id
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO libraries (id, name, kind, storage_uri, default_ordering_scheme)
			VALUES ($1,$2,$3,$4,$5) ON CONFLICT (id) DO UPDATE SET name=EXCLUDED.name, kind=EXCLUDED.kind`,
			lib.ID, optStr(lib.Name, fmt.Sprintf("Library-%d", lib.ID)), normLibKind(lib.Kind),
			fmt.Sprintf("/media/lib-%d", lib.ID), optStr(string(lib.DefaultOrdering), "aired"),
		); err != nil {
			t.Fatalf("seed library %d: %v", lib.ID, err)
		}
		seededLibs[lib.ID] = true
	}

	itemsByID := make(map[int64]catalog.ItemSummary)
	for libID, sh := range r.shards {
		for _, it := range sh.Items {
			if it.LibraryID == 0 {
				it.LibraryID = libID
			}
			itemsByID[it.ID] = it
		}
	}
	for id, d := range r.details {
		if d != nil {
			if _, ok := itemsByID[id]; !ok {
				sum := d.ItemSummary
				if sum.ID == 0 {
					sum.ID = id
				}
				if sum.LibraryID == 0 {
					sum.LibraryID = 1
				}
				itemsByID[sum.ID] = sum
			}
		}
	}
	for _, it := range itemsByID {
		if !seededLibs[it.LibraryID] {
			_, _ = tx.Exec(ctx, `INSERT INTO libraries (id, name, kind, storage_uri) VALUES ($1,$2,'mixed',$3) ON CONFLICT DO NOTHING`,
				it.LibraryID, fmt.Sprintf("Library-%d", it.LibraryID), fmt.Sprintf("/media/lib-%d", it.LibraryID))
			seededLibs[it.LibraryID] = true
		}
	}

	var batch pgx.Batch
	for _, it := range itemsByID {
		kind := optStr(string(it.Kind), "movie")
		added := time.Now().UTC()
		if it.AddedAtUnix > 0 {
			added = time.UnixMilli(it.AddedAtUnix).UTC()
		}
		var prem *time.Time
		if p, err := time.Parse("2006-01-02", it.PremiereDate); err == nil {
			prem = &p
		}
		batch.Queue(`
			INSERT INTO catalog_items (id, library_id, kind, title, sort_title, original_title, release_year, premiere_date, parental_rating, community_rating, added_at)
			VALUES ($1,$2,$3,$4,$5,$6,NULLIF($7::smallint,0),$8,NULLIF($9::smallint,0),NULLIF($10::real,0),$11)
			ON CONFLICT (id) DO UPDATE SET title=EXCLUDED.title, sort_title=EXCLUDED.sort_title`,
			it.ID, it.LibraryID, kind, it.Title, optStr(it.SortTitle, strings.ToLower(it.Title)), it.OriginalTitle,
			it.ReleaseYear, prem, it.ParentalRating, it.CommunityRating, added,
		)
		if batch.Len() >= 1000 {
			flushSeedBatch(t, ctx, tx, &batch)
		}
	}
	flushSeedBatch(t, ctx, tx, &batch)

	for _, it := range itemsByID {
		if it.SeriesID == 0 && it.ParentID == 0 && it.GroupNum == 0 && it.ItemNum == 0 {
			continue
		}
		var parentID, seriesID *int64
		if _, ok := itemsByID[it.ParentID]; it.ParentID > 0 && ok {
			v := it.ParentID
			parentID = &v
		}
		if _, ok := itemsByID[it.SeriesID]; it.SeriesID > 0 && ok {
			v := it.SeriesID
			seriesID = &v
		}
		batch.Queue(`INSERT INTO catalog_orderings (item_id, scheme, parent_id, series_id, group_num, item_num) VALUES ($1,'aired',$2,$3,$4,$5) ON CONFLICT DO NOTHING`,
			it.ID, parentID, seriesID, it.GroupNum, it.ItemNum)
		if batch.Len() >= 1000 {
			flushSeedBatch(t, ctx, tx, &batch)
		}
	}
	flushSeedBatch(t, ctx, tx, &batch)

	entIDs := make(map[string]int64)
	for _, it := range itemsByID {
		d := r.details[it.ID]
		if d == nil {
			continue
		}
		for _, p := range d.Entities {
			k, norm := optStr(p.Kind, "person"), strings.ToLower(strings.TrimSpace(p.Name))
			key := k + "\x00" + norm
			if _, ok := entIDs[key]; ok {
				continue
			}
			var entID int64
			var err error
			if p.EntityID > 0 {
				err = tx.QueryRow(ctx, `INSERT INTO entities (id, kind, name, norm_name, image_blob_key) VALUES ($1,$2,$3,$4,$5) ON CONFLICT (kind, norm_name) DO UPDATE SET name=EXCLUDED.name RETURNING id`,
					p.EntityID, k, p.Name, norm, p.ImageBlobKey).Scan(&entID)
			} else {
				err = tx.QueryRow(ctx, `INSERT INTO entities (kind, name, norm_name, image_blob_key) VALUES ($1,$2,$3,$4) ON CONFLICT (kind, norm_name) DO UPDATE SET name=EXCLUDED.name RETURNING id`,
					k, p.Name, norm, p.ImageBlobKey).Scan(&entID)
			}
			if err != nil {
				t.Fatalf("seed entity %s: %v", p.Name, err)
			}
			entIDs[key] = entID
		}
	}

	var nextVerID, nextAssetID int64 = 900_000, 900_000
	seededAssets := make(map[int64]bool)
	for _, it := range itemsByID {
		d := r.details[it.ID]
		art := map[string]string{}
		tags, genres, studios := it.Tags, []string{}, []string{}
		overview, tagline := "", ""
		extIDs, ratings := map[string]string{}, map[string]float32{}
		poster, backdrop := it.PosterBlobKey, it.BackdropBlobKey
		if d != nil {
			poster, backdrop = optStr(d.PosterBlobKey, poster), optStr(d.BackdropBlobKey, backdrop)
			if len(d.Tags) > 0 {
				tags = d.Tags
			}
			overview, tagline = d.Overview, d.Tagline
			if d.Genres != nil {
				genres = d.Genres
			}
			if d.Studios != nil {
				studios = d.Studios
			}
			if d.ExternalIDs != nil {
				extIDs = d.ExternalIDs
			}
			if d.Ratings != nil {
				ratings = d.Ratings
			}
		}
		if poster != "" {
			art["poster"] = poster
		}
		if backdrop != "" {
			art["backdrop"] = backdrop
		}
		genres = pg.NormalizeLowerTags(genres)
		tags = pg.NormalizeLowerTags(tags)
		artJ, _ := json.Marshal(art)
		ratJ, _ := json.Marshal(ratings)
		batch.Queue(`UPDATE catalog_items SET overview = $2, tagline = $3, studio_names = $4, genres = $5, tags = $6, ratings = $7::jsonb, artwork = $8::jsonb WHERE id = $1`,
			it.ID, overview, tagline, studios, genres, tags, string(ratJ), string(artJ))
		for prov, ext := range extIDs {
			batch.Queue(`INSERT INTO catalog_item_external_ids (item_id, provider, ext_id) VALUES ($1,$2,$3) ON CONFLICT DO NOTHING`, it.ID, prov, ext)
		}
		if d != nil {
			for i, p := range d.Entities {
				so := int(p.SortOrder)
				if so == 0 && i > 0 {
					so = i
				}
				batch.Queue(`INSERT INTO item_entities (item_id, entity_id, role, character_name, sort_order) VALUES ($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`,
					it.ID, entIDs[optStr(p.Kind, "person")+"\x00"+strings.ToLower(strings.TrimSpace(p.Name))], p.Role, p.CharacterName, so)
			}
		}
		if d != nil && len(d.Versions) > 0 {
			for vi, v := range d.Versions {
				verID := v.ID
				if verID == 0 {
					nextVerID++
					verID = nextVerID
				}
				batch.Queue(`INSERT INTO media_versions (id, item_id, label, is_default, edition_key, edition_revision) VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT (id) DO NOTHING`,
					verID, it.ID, optStr(v.Label, fmt.Sprintf("v-%d", vi)), v.IsDefault, v.Key, v.Revision)
				for ai, a := range v.Assets {
					aID := a.ID
					if aID == 0 {
						nextAssetID++
						aID = nextAssetID
					}
					libID := a.LibraryID
					if libID == 0 {
						libID = it.LibraryID
					}
					rev := a.MediaRevision
					if rev == 0 {
						rev = 1
					}
					if seededAssets[aID] {
						batch.Queue(`INSERT INTO playable_segments (version_id, part_index, asset_id, start_ms, end_ms) VALUES ($1,$2,$3,0,$4) ON CONFLICT DO NOTHING`,
							verID, a.PartIndex, aID, a.DurationMS)
						continue
					}
					streamList := make([]pg.AssetStreamJSON, 0, len(a.Streams))
					for _, st := range a.Streams {
						streamList = append(streamList, pg.AssetStreamJSON{
							StreamIndex:   st.StreamIndex,
							Kind:          optStr(st.Kind, "video"),
							Codec:         st.Codec,
							Profile:       st.Profile,
							BitDepth:      st.BitDepth,
							Chroma:        st.Chroma,
							Width:         st.Width,
							Height:        st.Height,
							ColorSpace:    st.ColorSpace,
							ColorTransfer: st.ColorTransfer,
							DVProfile:     st.DVProfile,
							DVBLCompatID:  st.DVBLCompatID,
							IsInterlaced:  st.IsInterlaced,
							Channels:      st.Channels,
							ChannelLayout: st.ChannelLayout,
							SampleRate:    st.SampleRate,
							Language:      st.Language,
							Title:         st.Title,
							IsDefault:     st.IsDefault,
							IsForced:      st.IsForced,
							IsExternal:    st.IsExternal,
							BlobKey:       st.BlobKey,
						})
					}
					streamsEnc, err := pg.EncodeAssetStreams(streamList)
					if err != nil {
						t.Fatalf("encode streams %d: %v", aID, err)
					}
					attList := make([]pg.AssetAttachmentJSON, 0, len(a.Attachments))
					for _, att := range a.Attachments {
						attList = append(attList, pg.AssetAttachmentJSON{
							Filename: att.Filename,
							MimeType: att.MimeType,
							BlobKey:  att.BlobKey,
						})
					}
					attsEnc, err := pg.EncodeAssetAttachments(attList)
					if err != nil {
						t.Fatalf("encode attachments %d: %v", aID, err)
					}
					batch.Queue(`INSERT INTO media_assets (id, library_id, rel_path, file_size, mtime_ns, fingerprint, container, duration_ms, bitrate_bps, media_revision, status, probe_source, streams, attachments) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13::jsonb,$14::jsonb) ON CONFLICT (id) DO NOTHING`,
						aID, libID, optStr(a.RelPath, fmt.Sprintf("syn/%d-%d-%d.mp4", it.ID, aID, ai)),
						a.FileSize, a.MtimeNS, a.Fingerprint, a.Container, a.DurationMS, a.BitrateBPS, rev, optStr(a.Status, "active"), optStr(a.ProbeSource, "rust"),
						streamsEnc, attsEnc)
					if len(v.Segments) == 0 {
						batch.Queue(`INSERT INTO playable_segments (version_id, part_index, asset_id, start_ms, end_ms) VALUES ($1,$2,$3,0,$4) ON CONFLICT DO NOTHING`,
							verID, a.PartIndex, aID, a.DurationMS)
					}
					seededAssets[aID] = true
				}
				for _, seg := range v.Segments {
					batch.Queue(`INSERT INTO playable_segments (version_id, part_index, asset_id, start_ms, end_ms) VALUES ($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`,
						verID, seg.PartIndex, seg.AssetID, seg.StartMS, seg.EndMS)
				}
			}
		} else if d != nil && len(d.Markers) > 0 {
			nextVerID++
			verID := nextVerID
			batch.Queue(`INSERT INTO media_versions (id, item_id, label, is_default) VALUES ($1,$2,'default',TRUE) ON CONFLICT DO NOTHING`, verID, it.ID)
			for mi, mk := range d.Markers {
				if mk.AssetID > 0 && !seededAssets[mk.AssetID] {
					batch.Queue(`INSERT INTO media_assets (id, library_id, rel_path, file_size, mtime_ns, container, duration_ms, status, probe_source) VALUES ($1,$2,$3,1,1,'mp4',$4,'active','rust') ON CONFLICT (id) DO NOTHING`,
						mk.AssetID, it.LibraryID, fmt.Sprintf("syn/%d-mk-%d.mp4", it.ID, mk.AssetID), it.DurationMS)
					batch.Queue(`INSERT INTO playable_segments (version_id, part_index, asset_id, start_ms, end_ms) VALUES ($1,$2,$3,0,$4) ON CONFLICT DO NOTHING`,
						verID, mi, mk.AssetID, it.DurationMS)
					seededAssets[mk.AssetID] = true
				}
			}
		} else if it.DurationMS > 0 {
			nextVerID++
			nextAssetID++
			batch.Queue(`INSERT INTO media_versions (id, item_id, label, is_default) VALUES ($1,$2,'default',TRUE) ON CONFLICT DO NOTHING`, nextVerID, it.ID)
			batch.Queue(`INSERT INTO media_assets (id, library_id, rel_path, file_size, mtime_ns, container, duration_ms, status, probe_source) VALUES ($1,$2,$3,1,1,'mp4',$4,'active','rust') ON CONFLICT DO NOTHING`,
				nextAssetID, it.LibraryID, fmt.Sprintf("syn/item-%d.mp4", it.ID), it.DurationMS)
			batch.Queue(`INSERT INTO playable_segments (version_id, part_index, asset_id, start_ms, end_ms) VALUES ($1,0,$2,0,$3) ON CONFLICT DO NOTHING`,
				nextVerID, nextAssetID, it.DurationMS)
			seededAssets[nextAssetID] = true
		}
		if d != nil && len(d.Markers) > 0 {
			markersByAsset := make(map[int64][]pg.AssetMarkerJSON)
			for _, mk := range d.Markers {
				markersByAsset[mk.AssetID] = append(markersByAsset[mk.AssetID], pg.AssetMarkerJSON{
					Kind:    mk.Kind,
					StartMS: mk.StartMS,
					EndMS:   mk.EndMS,
					Title:   mk.Title,
					Source:  optStr(mk.Source, "auto"),
				})
			}
			for mkAssetID, list := range markersByAsset {
				enc, err := pg.EncodeAssetMarkers(list)
				if err != nil {
					t.Fatalf("encode markers %d: %v", mkAssetID, err)
				}
				batch.Queue(`UPDATE media_assets SET markers = $2::jsonb WHERE id = $1`, mkAssetID, enc)
			}
		}
		if batch.Len() >= 1000 {
			flushSeedBatch(t, ctx, tx, &batch)
		}
	}
	flushSeedBatch(t, ctx, tx, &batch)
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit seed tx: %v", err)
	}
	if err := pg.RefreshAllMaterializedSummaries(ctx, r.pool); err != nil {
		t.Fatalf("refresh materialized summaries: %v", err)
	}
	for _, tbl := range []string{"libraries", "catalog_items", "media_versions", "media_assets", "entities"} {
		pgtest.SyncTableSequence(t, r.pool, tbl)
	}
}

func (r *testCatalogRepo) upsertUserState(userID, itemID int64, st catalog.UserItemSummary) {
	ctx := context.Background()
	_, _ = r.pool.Exec(ctx, `INSERT INTO users (id, username, password_hash, role) VALUES ($1,$2,'x','user') ON CONFLICT (id) DO NOTHING`, userID, fmt.Sprintf("u-%d", userID))
	_ = r.psPG.UpsertBatch(ctx, []playstate.ItemState{{
		UserID: userID, ItemID: itemID, Watched: st.Watched, PositionMS: st.PositionMS,
		PlayCount: st.PlayCount, Favorite: st.Favorite, LastPlayedUnix: st.LastPlayedUnix,
	}})
}

func (r *testCatalogRepo) ListLibraries(ctx context.Context) ([]catalog.LibraryView, error) {
	return r.pg.ListLibraries(ctx)
}

func (r *testCatalogRepo) GetItemDetail(ctx context.Context, itemID int64) (*catalog.ItemDetail, error) {
	r.detailCalls.Add(1)
	return r.pg.GetItemDetail(ctx, itemID)
}

func (r *testCatalogRepo) GetItemDetails(ctx context.Context, itemIDs []int64) (map[int64]catalog.ItemDetail, error) {
	r.detailCalls.Add(1)
	return r.pg.GetItemDetails(ctx, itemIDs)
}

func (r *testCatalogRepo) SupportsLongTail() bool {
	return r.pg != nil && r.pg.SupportsLongTail()
}

func (r *testCatalogRepo) QueryLongTail(ctx context.Context, access catalog.UserAccess, filter catalog.LongTailFilter) ([]catalog.ItemSummary, int, error) {
	return r.pg.QueryLongTail(ctx, access, filter)
}

func (r *testCatalogRepo) QueryHome(ctx context.Context, access catalog.UserAccess, libraryIDs []int64, limit int) ([]catalog.ItemSummary, []catalog.ItemSummary, []catalog.ItemSummary, error) {
	return r.pg.QueryHome(ctx, access, libraryIDs, limit)
}

func (r *testCatalogRepo) QueryHomeResume(ctx context.Context, access catalog.UserAccess, libraryIDs []int64, limit int) ([]catalog.ItemSummary, error) {
	return r.pg.QueryHomeResume(ctx, access, libraryIDs, limit)
}

func (r *testCatalogRepo) QueryHomeNextUp(ctx context.Context, access catalog.UserAccess, libraryIDs []int64, limit int) ([]catalog.ItemSummary, error) {
	return r.pg.QueryHomeNextUp(ctx, access, libraryIDs, limit)
}

func (r *testCatalogRepo) QueryHomeLatest(ctx context.Context, access catalog.UserAccess, libraryIDs []int64, limit int) ([]catalog.ItemSummary, error) {
	return r.pg.QueryHomeLatest(ctx, access, libraryIDs, limit)
}

func (r *testCatalogRepo) QuerySeriesDrillDown(ctx context.Context, access catalog.UserAccess, seriesID, seasonID int64) ([]catalog.ItemSummary, error) {
	return r.pg.QuerySeriesDrillDown(ctx, access, seriesID, seasonID)
}

func (r *testCatalogRepo) QueryAlbumDrillDown(ctx context.Context, access catalog.UserAccess, albumID int64) ([]catalog.ItemSummary, error) {
	return r.pg.QueryAlbumDrillDown(ctx, access, albumID)
}

func (r *testCatalogRepo) QueryItemSummary(ctx context.Context, access catalog.UserAccess, itemID int64) (catalog.ItemSummary, error) {
	return r.pg.QueryItemSummary(ctx, access, itemID)
}

func (r *testCatalogRepo) QueryItemSummaries(ctx context.Context, access catalog.UserAccess, itemIDs []int64) (map[int64]catalog.ItemSummary, error) {
	return r.pg.QueryItemSummaries(ctx, access, itemIDs)
}

func (r *testCatalogRepo) QuerySeriesEpisodes(ctx context.Context, access catalog.UserAccess, seriesID int64) ([]catalog.ItemSummary, error) {
	return r.pg.QuerySeriesEpisodes(ctx, access, seriesID)
}

func (r *testCatalogRepo) QueryFacets(ctx context.Context, access catalog.UserAccess, libraryIDs []int64, kinds []catalog.ItemKind) (catalog.CatalogFacets, error) {
	return r.pg.QueryFacets(ctx, access, libraryIDs, kinds)
}

func (r *testCatalogRepo) LoadUserItemStates(ctx context.Context, userID int64, itemIDs []int64) (map[int64]catalog.UserItemSummary, error) {
	return r.pg.LoadUserItemStates(ctx, userID, itemIDs)
}

func (r *testCatalogRepo) CountItemsByKind(ctx context.Context, access catalog.UserAccess, libraryIDs []int64) (map[catalog.ItemKind]int, error) {
	return r.pg.CountItemsByKind(ctx, access, libraryIDs)
}

func (r *testCatalogRepo) QueryGenreCards(ctx context.Context, access catalog.UserAccess, libraryIDs []int64) ([]catalog.GenreCardSummary, error) {
	return r.pg.QueryGenreCards(ctx, access, libraryIDs)
}

func (r *testCatalogRepo) QueryRecommendations(ctx context.Context, access catalog.UserAccess, libraryIDs []int64, itemID int64) ([]catalog.ItemSummary, error) {
	return r.pg.QueryRecommendations(ctx, access, libraryIDs, itemID)
}

func appendEmbyAccessConds(conds []string, args *[]any, access catalog.UserAccess) []string {
	add := func(v any) string { *args = append(*args, v); return fmt.Sprintf("$%d", len(*args)) }
	if access.MaxParentalRating != nil {
		conds = append(conds, "(ci.parental_rating IS NULL OR ci.parental_rating <= "+add(*access.MaxParentalRating)+")")
	}
	if len(access.BlockedTags) > 0 {
		var lower []string
		for _, tg := range access.BlockedTags {
			if s := strings.ToLower(strings.TrimSpace(tg)); s != "" {
				lower = append(lower, s)
			}
		}
		if len(lower) > 0 {
			conds = append(conds, "NOT EXISTS (SELECT 1 FROM unnest(COALESCE(ci.tags, '{}')) tg WHERE lower(tg) = ANY("+add(lower)+"::text[]))")
		}
	}
	return conds
}

func (r *testCatalogRepo) QueryLibrary(
	ctx context.Context, access catalog.UserAccess, libraryID int64,
	kind catalog.ItemKind, sortBy catalog.SortField, desc bool, offset, limit int,
) ([]catalog.ItemSummary, int, error) {
	args := []any{libraryID}
	conds := []string{"ci.library_id = $1", "ci.deleted_at IS NULL", "l.deleted_at IS NULL"}
	if kind != "" {
		args = append(args, string(kind))
		conds = append(conds, fmt.Sprintf("ci.kind = $%d", len(args)))
	}
	conds = appendEmbyAccessConds(conds, &args, access)
	where := strings.Join(conds, " AND ")
	var total int
	if err := r.pool.QueryRow(ctx, `SELECT COUNT(*) FROM catalog_items ci JOIN libraries l ON l.id = ci.library_id WHERE `+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	dir := "ASC"
	if desc {
		dir = "DESC"
	}
	order := `lower(ci.sort_title) COLLATE "C" ` + dir + ", ci.id ASC"
	switch sortBy {
	case catalog.SortByAddedAt:
		order = "ci.added_at " + dir + ", ci.id " + dir
	case catalog.SortByPremiereDate:
		order = "ci.premiere_date " + dir + " NULLS LAST, ci.id ASC"
	case catalog.SortByCommunityRating:
		order = "ci.community_rating " + dir + " NULLS LAST, ci.id ASC"
	}
	q := pgEmbySummarySelect + " WHERE " + where + " ORDER BY " + order
	if limit > 0 {
		args = append(args, limit)
		q += fmt.Sprintf(" LIMIT $%d", len(args))
	}
	if offset > 0 {
		args = append(args, offset)
		q += fmt.Sprintf(" OFFSET $%d", len(args))
	}
	items, err := r.scanSummaries(ctx, access.UserID, q, args...)
	return items, total, err
}

func (r *testCatalogRepo) QuerySearchFallback(
	ctx context.Context, access catalog.UserAccess, libraryIDs []int64,
	query string, kinds []catalog.ItemKind, limit int,
) ([]catalog.ItemSummary, error) {
	if len(libraryIDs) == 0 {
		return nil, nil
	}
	args := []any{"%" + strings.ToLower(strings.TrimSpace(query)) + "%", libraryIDs}
	conds := []string{
		"ci.library_id = ANY($2::bigint[])", "ci.deleted_at IS NULL", "l.deleted_at IS NULL",
		"(lower(ci.title) LIKE $1 OR lower(ci.original_title) LIKE $1 OR lower(ci.sort_title) LIKE $1)",
	}
	if len(kinds) > 0 {
		ks := make([]string, len(kinds))
		for i, k := range kinds {
			ks[i] = string(k)
		}
		args = append(args, ks)
		conds = append(conds, fmt.Sprintf("ci.kind = ANY($%d::text[])", len(args)))
	}
	conds = appendEmbyAccessConds(conds, &args, access)
	q := pgEmbySummarySelect + " WHERE " + strings.Join(conds, " AND ") + ` ORDER BY lower(ci.sort_title) COLLATE "C" ASC, ci.id ASC`
	if limit > 0 {
		args = append(args, limit)
		q += fmt.Sprintf(" LIMIT $%d", len(args))
	}
	return r.scanSummaries(ctx, access.UserID, q, args...)
}

func (r *testCatalogRepo) scanSummaries(ctx context.Context, userID int64, q string, args ...any) ([]catalog.ItemSummary, error) {
	rows, err := r.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []catalog.ItemSummary
	var ids []int64
	for rows.Next() {
		var (
			it          catalog.ItemSummary
			kind        string
			rel, par    *int16
			prem        *time.Time
			comm        *float32
			added       time.Time
			ser, parent *int64
			grp, num    *int32
		)
		if err := rows.Scan(
			&it.ID, &it.LibraryID, &kind, &it.Title, &it.SortTitle, &it.OriginalTitle,
			&rel, &prem, &par, &comm, &added, &it.PosterBlobKey, &it.BackdropBlobKey, &it.DurationMS,
			&ser, &parent, &grp, &num, &it.Tags,
		); err != nil {
			return nil, err
		}
		it.Kind, it.AddedAtUnix = catalog.ItemKind(kind), added.UTC().UnixMilli()
		if rel != nil {
			it.ReleaseYear = *rel
		}
		if prem != nil {
			it.PremiereDate = prem.UTC().Format("2006-01-02")
		}
		if par != nil {
			it.ParentalRating = *par
		}
		if comm != nil {
			it.CommunityRating = *comm
		}
		if ser != nil {
			it.SeriesID = *ser
		}
		if parent != nil {
			it.ParentID = *parent
		}
		if grp != nil {
			it.GroupNum = *grp
		}
		if num != nil {
			it.ItemNum = *num
		}
		items, ids = append(items, it), append(ids, it.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if userID > 0 && len(ids) > 0 {
		states, err := r.pg.LoadUserItemStates(ctx, userID, ids)
		if err != nil {
			return nil, err
		}
		for i := range items {
			if st, ok := states[items[i].ID]; ok {
				items[i].UserState = st
			}
		}
	}
	return items, nil
}
