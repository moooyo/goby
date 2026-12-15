package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/core/catalog"
)

const pgTestSummarySelect = `
	SELECT ci.id, ci.library_id, ci.kind, ci.title, ci.sort_title, ci.original_title,
		ci.release_year, ci.premiere_date, ci.parental_rating, ci.community_rating, ci.added_at,
		COALESCE(cm.artwork->>'poster', ''), COALESCE(cm.artwork->>'backdrop', ''),
		COALESCE((SELECT vps.duration_ms FROM v_version_playable_summary vps WHERE vps.item_id = ci.id ORDER BY vps.is_default DESC, vps.version_id ASC LIMIT 1), 0),
		co.series_id, co.parent_id, co.group_num, co.item_num, COALESCE(cm.tags, '{}'::text[])
	FROM catalog_items ci
	JOIN libraries l ON l.id = ci.library_id
	LEFT JOIN catalog_orderings co ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme
	LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id`

// pgTestCatalogFallback wraps *catalog.PGRepository with SQL implementations of
// GridFallbackRepository and SearchFallbackRepository for cmd/goby tests that
// run without an external Tantivy subprocess.
type pgTestCatalogFallback struct {
	pool *pgxpool.Pool
	*catalog.PGRepository
}

func newPGTestCatalogFallback(pool *pgxpool.Pool) *pgTestCatalogFallback {
	return &pgTestCatalogFallback{pool: pool, PGRepository: catalog.NewPGRepository(pool)}
}

var (
	_ catalog.GridFallbackRepository   = (*pgTestCatalogFallback)(nil)
	_ catalog.SearchFallbackRepository = (*pgTestCatalogFallback)(nil)
)

func (r *pgTestCatalogFallback) QueryLongTail(
	ctx context.Context, access catalog.UserAccess, filter catalog.LongTailFilter,
) ([]catalog.ItemSummary, int, error) {
	if len(filter.LibraryIDs) == 1 {
		var kind catalog.ItemKind
		if len(filter.Kinds) == 1 {
			kind = filter.Kinds[0]
		}
		return r.QueryLibraryFallback(ctx, access, filter.LibraryIDs[0], kind, filter.SortBy, filter.Desc, filter.Offset, filter.Limit)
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
			conds = append(conds, "NOT EXISTS (SELECT 1 FROM unnest(COALESCE(cm.tags, '{}')) tg WHERE lower(tg) = ANY("+add(lower)+"::text[]))")
		}
	}
	return conds
}

func (r *pgTestCatalogFallback) QueryLibraryFallback(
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
	if err := r.pool.QueryRow(ctx, `SELECT COUNT(*) FROM catalog_items ci JOIN libraries l ON l.id = ci.library_id LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id WHERE `+where, args...).Scan(&total); err != nil {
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
	q := pgTestSummarySelect + " WHERE " + where + " ORDER BY " + order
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

func (r *pgTestCatalogFallback) QuerySearchFallback(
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
	q := pgTestSummarySelect + " WHERE " + strings.Join(conds, " AND ") + ` ORDER BY lower(ci.sort_title) COLLATE "C" ASC, ci.id ASC`
	if limit > 0 {
		args = append(args, limit)
		q += fmt.Sprintf(" LIMIT $%d", len(args))
	}
	return r.scanSummaries(ctx, access.UserID, q, args...)
}

func (r *pgTestCatalogFallback) scanSummaries(ctx context.Context, userID int64, q string, args ...any) ([]catalog.ItemSummary, error) {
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
