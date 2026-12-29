package apiv1_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/platform/pg"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
)

const pgSummarySelect = `
	SELECT ci.id, ci.library_id, ci.kind, ci.title, ci.sort_title, ci.original_title,
		ci.release_year, ci.premiere_date, ci.parental_rating, ci.community_rating, ci.added_at,
		COALESCE(ci.artwork->>'poster', ''), COALESCE(ci.artwork->>'backdrop', ''),
		COALESCE((SELECT mv.duration_ms FROM media_versions mv WHERE mv.item_id = ci.id AND mv.primary_asset_id IS NOT NULL ORDER BY mv.is_default DESC, mv.id ASC LIMIT 1), 0),
		co.series_id, co.parent_id, co.group_num, co.item_num, ci.tags
	FROM catalog_items ci
	JOIN libraries l ON l.id = ci.library_id
	LEFT JOIN catalog_orderings co ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme`

type stubCatalogRepo struct {
	pool *pgxpool.Pool
	*catalog.PGRepository
	psPG *playstate.PGStore

	mu            sync.RWMutex
	libs          map[int64]catalog.LibraryView
	shards        map[int64][]catalog.ItemSummary
	details       map[int64]*catalog.ItemDetail
	longTailCalls int
	lastLongTail  catalog.LongTailFilter
	longTailFn    func(catalog.UserAccess, catalog.LongTailFilter) ([]catalog.ItemSummary, int, error)
}

func newStubCatalogRepo(t *testing.T) *stubCatalogRepo {
	t.Helper()
	pool := pgtest.Open(t)
	return &stubCatalogRepo{
		pool: pool, PGRepository: catalog.NewPGRepository(pool), psPG: playstate.NewPGStore(pool),
		libs: make(map[int64]catalog.LibraryView), shards: make(map[int64][]catalog.ItemSummary), details: make(map[int64]*catalog.ItemDetail),
	}
}

func optStr(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func (r *stubCatalogRepo) syncToPG(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	for id, lib := range r.libs {
		if lib.ID == 0 {
			lib.ID = id
		}
		if _, err := r.pool.Exec(ctx, `
			INSERT INTO libraries (id, name, kind, storage_uri, default_ordering_scheme)
			VALUES ($1, $2, $3, $4, $5) ON CONFLICT (id) DO UPDATE SET name = EXCLUDED.name, kind = EXCLUDED.kind`,
			lib.ID, optStr(lib.Name, fmt.Sprintf("Library-%d", lib.ID)), optStr(string(lib.Kind), "mixed"),
			fmt.Sprintf("/media/lib-%d", lib.ID), optStr(string(lib.DefaultOrdering), "aired"),
		); err != nil {
			t.Fatalf("seed library %d: %v", lib.ID, err)
		}
	}

	itemsByID := make(map[int64]catalog.ItemSummary)
	for libID, items := range r.shards {
		for _, it := range items {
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
				itemsByID[sum.ID] = sum
			}
		}
	}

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
		if _, err := r.pool.Exec(ctx, `
			INSERT INTO catalog_items (id, library_id, kind, title, sort_title, original_title, release_year, premiere_date, parental_rating, community_rating, added_at)
			VALUES ($1,$2,$3,$4,$5,$6,NULLIF($7::smallint,0),$8,NULLIF($9::smallint,0),NULLIF($10::real,0),$11)
			ON CONFLICT (id) DO UPDATE SET title=EXCLUDED.title, sort_title=EXCLUDED.sort_title`,
			it.ID, it.LibraryID, kind, it.Title, optStr(it.SortTitle, strings.ToLower(it.Title)), it.OriginalTitle,
			it.ReleaseYear, prem, it.ParentalRating, it.CommunityRating, added,
		); err != nil {
			t.Fatalf("seed item %d: %v", it.ID, err)
		}
	}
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
		if _, err := r.pool.Exec(ctx, `
			INSERT INTO catalog_orderings (item_id, scheme, parent_id, series_id, group_num, item_num)
			VALUES ($1,'aired',$2,$3,$4,$5) ON CONFLICT (item_id, scheme) DO NOTHING`,
			it.ID, parentID, seriesID, it.GroupNum, it.ItemNum,
		); err != nil {
			t.Fatalf("seed ordering %d: %v", it.ID, err)
		}
	}

	var nextVerID, nextAssetID int64 = 900_000, 900_000
	for _, it := range itemsByID {
		d := r.details[it.ID]
		art := map[string]string{}
		tags, genres, studios := it.Tags, []string{}, []string{}
		overview, tagline := "", ""
		extIDs, ratings := map[string]string{}, map[string]float32{}
		stagePreviews := []catalog.StagePreviewRecord{}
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
			if d.StagePreviews != nil {
				stagePreviews = d.StagePreviews
			}
		}
		if poster != "" {
			art["poster"] = poster
		}
		if backdrop != "" {
			art["backdrop"] = backdrop
		}
		if tags == nil {
			tags = []string{}
		}
		artJ, _ := json.Marshal(art)
		ratJ, _ := json.Marshal(ratings)
		spJ, _ := json.Marshal(stagePreviews)
		if _, err := r.pool.Exec(ctx, `
			UPDATE catalog_items
			SET overview = $2, tagline = $3, studio_names = $4, genres = $5, tags = $6,
			    ratings = $7::jsonb, artwork = $8::jsonb, stage_previews = $9::jsonb,
			    metadata_updated_at = now()
			WHERE id = $1`,
			it.ID, overview, tagline, studios, genres, tags, string(ratJ), string(artJ), string(spJ),
		); err != nil {
			t.Fatalf("seed metadata %d: %v", it.ID, err)
		}
		for prov, ext := range extIDs {
			if _, err := r.pool.Exec(ctx, `INSERT INTO catalog_item_external_ids (item_id, provider, ext_id) VALUES ($1,$2,$3) ON CONFLICT DO NOTHING`, it.ID, prov, ext); err != nil {
				t.Fatalf("seed external_id %d/%s: %v", it.ID, prov, err)
			}
		}
		if d != nil && len(d.Versions) > 0 {
			for vi, v := range d.Versions {
				verID := v.ID
				if verID == 0 {
					nextVerID++
					verID = nextVerID
				}
				if _, err := r.pool.Exec(ctx, `INSERT INTO media_versions (id, item_id, label, is_default) VALUES ($1,$2,$3,$4) ON CONFLICT (id) DO NOTHING`,
					verID, it.ID, optStr(v.Label, fmt.Sprintf("v-%d", vi)), v.IsDefault); err != nil {
					t.Fatalf("seed version %d: %v", verID, err)
				}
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
					if _, err := r.pool.Exec(ctx, `
						INSERT INTO media_assets (id, library_id, rel_path, file_size, mtime_ns, fingerprint, container, duration_ms, bitrate_bps, media_revision, status, probe_source, streams, attachments)
						VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13::jsonb,$14::jsonb) ON CONFLICT (id) DO NOTHING`,
						aID, libID, optStr(a.RelPath, fmt.Sprintf("syn/%d-%d-%d.mp4", it.ID, aID, ai)),
						a.FileSize, a.MtimeNS, a.Fingerprint, a.Container, a.DurationMS, a.BitrateBPS, rev, optStr(a.Status, "active"), optStr(a.ProbeSource, "rust"),
						streamsEnc, attsEnc,
					); err != nil {
						t.Fatalf("seed asset %d: %v", aID, err)
					}
					if len(v.Segments) == 0 {
						if _, err := r.pool.Exec(ctx, `INSERT INTO playable_segments (version_id, part_index, asset_id, start_ms, end_ms) VALUES ($1,$2,$3,0,$4) ON CONFLICT DO NOTHING`,
							verID, a.PartIndex, aID, a.DurationMS); err != nil {
							t.Fatalf("seed implicit segment %d/%d: %v", verID, a.PartIndex, err)
						}
					}
				}
				for _, seg := range v.Segments {
					if _, err := r.pool.Exec(ctx, `INSERT INTO playable_segments (version_id, part_index, asset_id, start_ms, end_ms) VALUES ($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`,
						verID, seg.PartIndex, seg.AssetID, seg.StartMS, seg.EndMS); err != nil {
						t.Fatalf("seed segment: %v", err)
					}
				}
			}
			if len(d.Markers) > 0 {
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
					if _, err := r.pool.Exec(ctx, `UPDATE media_assets SET markers = $2::jsonb WHERE id = $1`, mkAssetID, enc); err != nil {
						t.Fatalf("seed markers %d: %v", mkAssetID, err)
					}
				}
			}
		} else if it.DurationMS > 0 {
			nextVerID++
			nextAssetID++
			_, _ = r.pool.Exec(ctx, `INSERT INTO media_versions (id, item_id, label, is_default) VALUES ($1,$2,'default',TRUE) ON CONFLICT DO NOTHING`, nextVerID, it.ID)
			_, _ = r.pool.Exec(ctx, `INSERT INTO media_assets (id, library_id, rel_path, file_size, mtime_ns, container, duration_ms, status, probe_source) VALUES ($1,$2,$3,1,1,'mp4',$4,'active','rust') ON CONFLICT DO NOTHING`,
				nextAssetID, it.LibraryID, fmt.Sprintf("syn/item-%d.mp4", it.ID), it.DurationMS)
			_, _ = r.pool.Exec(ctx, `INSERT INTO playable_segments (version_id, part_index, asset_id, start_ms, end_ms) VALUES ($1,0,$2,0,$3) ON CONFLICT DO NOTHING`,
				nextVerID, nextAssetID, it.DurationMS)
		}
	}
	if err := pg.RefreshAllMaterializedSummaries(ctx, r.pool); err != nil {
		t.Fatalf("refresh materialized summaries: %v", err)
	}
	for _, tbl := range []string{"libraries", "catalog_items", "media_versions", "media_assets"} {
		pgtest.SyncTableSequence(t, r.pool, tbl)
	}
}

func (r *stubCatalogRepo) upsertUserState(userID, itemID int64, st catalog.UserItemSummary) {
	ctx := context.Background()
	_, _ = r.pool.Exec(ctx, `INSERT INTO users (id, username, password_hash, role) VALUES ($1,$2,'x','user') ON CONFLICT (id) DO NOTHING`, userID, fmt.Sprintf("u-%d", userID))
	_ = r.psPG.UpsertBatch(ctx, []playstate.ItemState{{
		UserID: userID, ItemID: itemID, Watched: st.Watched, PositionMS: st.PositionMS,
		PlayCount: st.PlayCount, Favorite: st.Favorite, LastPlayedUnix: st.LastPlayedUnix,
	}})
}

func (r *stubCatalogRepo) QueryLongTail(_ context.Context, access catalog.UserAccess, filter catalog.LongTailFilter) ([]catalog.ItemSummary, int, error) {
	r.mu.Lock()
	r.longTailCalls++
	r.lastLongTail = filter
	fn := r.longTailFn
	r.mu.Unlock()
	if fn != nil {
		return fn(access, filter)
	}
	return nil, 0, nil
}

func appendAccessConds(conds []string, args *[]any, access catalog.UserAccess) []string {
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

func (r *stubCatalogRepo) QueryLibrary(
	ctx context.Context, access catalog.UserAccess, libraryID int64,
	kind catalog.ItemKind, sortBy catalog.SortField, desc bool, offset, limit int,
) ([]catalog.ItemSummary, int, error) {
	args := []any{libraryID}
	conds := []string{"ci.library_id = $1", "ci.deleted_at IS NULL", "l.deleted_at IS NULL"}
	if kind != "" {
		args = append(args, string(kind))
		conds = append(conds, fmt.Sprintf("ci.kind = $%d", len(args)))
	}
	conds = appendAccessConds(conds, &args, access)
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
	q := pgSummarySelect + " WHERE " + where + " ORDER BY " + order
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

func (r *stubCatalogRepo) QuerySearchFallback(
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
	conds = appendAccessConds(conds, &args, access)
	q := pgSummarySelect + " WHERE " + strings.Join(conds, " AND ") + ` ORDER BY lower(ci.sort_title) COLLATE "C" ASC, ci.id ASC`
	if limit > 0 {
		args = append(args, limit)
		q += fmt.Sprintf(" LIMIT $%d", len(args))
	}
	return r.scanSummaries(ctx, access.UserID, q, args...)
}

func (r *stubCatalogRepo) scanSummaries(ctx context.Context, userID int64, q string, args ...any) ([]catalog.ItemSummary, error) {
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
		states, err := r.PGRepository.LoadUserItemStates(ctx, userID, ids)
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
