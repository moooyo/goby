package catalog

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

var ErrRecentViewingUnavailable = errors.New("catalog: recent viewing unavailable")

// RecentViewingItem pairs the movie or episode that was played with its visible series, if any.
type RecentViewingItem struct {
	Item   ItemSummary  `json:"item"`
	Series *ItemSummary `json:"series,omitempty"`
}

// RecentViewing returns the viewer's six most recently played video works.
func (s *Service) RecentViewing(ctx context.Context, access UserAccess) ([]RecentViewingItem, error) {
	repo, ok := s.repo.(interface {
		QueryRecentViewing(context.Context, UserAccess, []int64) ([]RecentViewingItem, error)
	})
	if !ok {
		return nil, ErrRecentViewingUnavailable
	}
	var buf [16]int64
	libraryIDs, err := s.collectAllowedLibIDsPG(ctx, access, buf[:0])
	if err != nil || len(libraryIDs) == 0 {
		return nil, err
	}
	return repo.QueryRecentViewing(ctx, access, libraryIDs)
}

// QueryRecentViewing ranks persisted playback rather than last_played_at alone,
// since manually marking a video watched also updates that timestamp. Visibility
// for a played episode and its ancestors is checked in the same SQL snapshot.
func (r *PGRepository) QueryRecentViewing(ctx context.Context, access UserAccess, libraryIDs []int64) ([]RecentViewingItem, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	if len(libraryIDs) == 0 {
		return nil, nil
	}

	args := []any{access.UserID, libraryIDs}
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	if access.MaxParentalRating != nil {
		addArg(*access.MaxParentalRating)
	}
	var blockedArg string
	if blocked := normalizeBlockedTagsLower(access.BlockedTags); len(blocked) > 0 {
		blockedArg = addArg(blocked)
	}
	visible := func(itemAlias string) string {
		conds := []string{itemAlias + ".deleted_at IS NULL"}
		if access.MaxParentalRating != nil {
			conds = append(conds, fmt.Sprintf("(%[1]s.parental_rating IS NULL OR %[1]s.parental_rating <= $3)", itemAlias))
		}
		if blockedArg != "" {
			conds = append(conds, blockedTagsNotMatchSQL(itemAlias+".tags", blockedArg))
		}
		return strings.Join(conds, " AND ")
	}

	query := fmt.Sprintf(`
		WITH played AS (
			SELECT ci.id, series.id AS series_id,
				GREATEST(uis.last_stopped_at, CASE WHEN uis.active_playback_id > 0 THEN uis.last_played_at END) AS played_at
			FROM user_item_state uis
			JOIN catalog_items ci ON ci.id = uis.item_id
			JOIN libraries l ON l.id = ci.library_id AND l.deleted_at IS NULL
			LEFT JOIN catalog_orderings co ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme
			LEFT JOIN catalog_items parent ON parent.id = co.parent_id AND parent.library_id = ci.library_id
			LEFT JOIN catalog_items series ON series.id = COALESCE(co.series_id, CASE WHEN parent.kind = 'series' THEN parent.id END)
				AND series.kind = 'series' AND series.library_id = ci.library_id
			WHERE uis.user_id = $1 AND ci.library_id = ANY($2::bigint[])
				AND ci.kind IN ('movie', 'episode') AND %s
				AND (uis.last_stopped_at IS NOT NULL OR (uis.active_playback_id > 0 AND uis.last_played_at IS NOT NULL))
				AND (ci.kind = 'movie' OR (
					(co.parent_id IS NULL OR (parent.id IS NOT NULL AND parent.kind IN ('season', 'series') AND %s))
					AND ((co.series_id IS NULL AND (parent.kind IS DISTINCT FROM 'series')) OR (series.id IS NOT NULL AND %s))
				))
		), unique_works AS (
			SELECT DISTINCT ON (COALESCE(series_id, id)) id, series_id, played_at
			FROM played ORDER BY COALESCE(series_id, id), played_at DESC, id DESC
		), latest AS (
			SELECT id, series_id, ROW_NUMBER() OVER (ORDER BY played_at DESC, id DESC) AS position
			FROM unique_works ORDER BY position LIMIT 6
		), page AS (
			SELECT id, position * 2 AS rn FROM latest
			UNION ALL SELECT series_id, position * 2 + 1 FROM latest WHERE series_id IS NOT NULL
		), %s
		%s`, visible("ci"), visible("parent"), visible("series"), pageDurationsCTE, buildPageItemWithUserTail("$1", false))

	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("catalog: query recent viewing: %w", err)
	}
	defer rows.Close()
	var entries []RecentViewingItem
	for rows.Next() {
		item, err := scanItemSummaryWithUserRow(rows)
		if err != nil {
			return nil, fmt.Errorf("catalog: scan recent viewing item: %w", err)
		}
		if item.Kind == KindSeries {
			entries[len(entries)-1].Series = &item
		} else {
			entries = append(entries, RecentViewingItem{Item: item})
		}
	}
	return entries, rows.Err()
}
