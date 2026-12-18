package catalog

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

var ErrViewingStatisticsUnavailable = errors.New("catalog: viewing statistics unavailable")

// ViewingStatistics measures visible, unique content, not elapsed playback time.
type ViewingStatistics struct {
	WatchedMovies      int64 `json:"watched_movies"`
	WatchedEpisodes    int64 `json:"watched_episodes"`
	EstimatedContentMS int64 `json:"estimated_content_ms"`
}

// ViewingStatistics returns aggregate playstate for the viewer's visible videos.
func (s *Service) ViewingStatistics(ctx context.Context, access UserAccess) (ViewingStatistics, error) {
	repo, ok := s.repo.(interface {
		QueryViewingStatistics(context.Context, UserAccess, []int64) (ViewingStatistics, error)
	})
	if !ok {
		return ViewingStatistics{}, ErrViewingStatisticsUnavailable
	}
	var buf [16]int64
	libraryIDs, err := s.collectAllowedLibIDsPG(ctx, access, buf[:0])
	if err != nil || len(libraryIDs) == 0 {
		return ViewingStatistics{}, err
	}
	return repo.QueryViewingStatistics(ctx, access, libraryIDs)
}

// QueryViewingStatistics counts each movie or episode at most once. Its default
// version (or first version if none is designated) provides the logical runtime.
func (r *PGRepository) QueryViewingStatistics(ctx context.Context, access UserAccess, libraryIDs []int64) (ViewingStatistics, error) {
	if err := r.ensurePool(); err != nil {
		return ViewingStatistics{}, err
	}
	if len(libraryIDs) == 0 {
		return ViewingStatistics{}, nil
	}
	args := []any{access.UserID, libraryIDs}
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	conds := []string{
		"uis.user_id = $1",
		"(uis.watched OR uis.in_progress)",
		"ci.deleted_at IS NULL",
		"l.deleted_at IS NULL",
		"ci.library_id = ANY($2::bigint[])",
		"ci.kind IN ('movie', 'episode')",
	}
	if access.MaxParentalRating != nil {
		conds = append(conds, fmt.Sprintf("(ci.parental_rating IS NULL OR ci.parental_rating <= %s)", addArg(*access.MaxParentalRating)))
	}
	if blocked := normalizeBlockedTagsLower(access.BlockedTags); len(blocked) > 0 {
		conds = append(conds, blockedTagsNotMatchSQL("ci.tags", addArg(blocked)))
	}

	// PostgreSQL LEAST ignores NULL operands; unknown runtimes contribute zero.
	query := `SELECT COUNT(*) FILTER (WHERE ci.kind = 'movie' AND uis.watched),
			COUNT(*) FILTER (WHERE ci.kind = 'episode' AND uis.watched),
			COALESCE(SUM(CASE WHEN uis.watched THEN duration.ms
				ELSE LEAST(uis.position_ms, COALESCE(duration.ms, 0)) END), 0)::bigint
		FROM user_item_state uis
		JOIN catalog_items ci ON ci.id = uis.item_id
		JOIN libraries l ON l.id = ci.library_id
		LEFT JOIN LATERAL (
			SELECT mv.duration_ms AS ms FROM media_versions mv
			WHERE mv.item_id = ci.id AND mv.primary_asset_id IS NOT NULL
			ORDER BY mv.is_default DESC, mv.id ASC LIMIT 1
		) duration ON TRUE
		WHERE ` + strings.Join(conds, " AND ")

	var out ViewingStatistics
	if err := r.pool.QueryRow(ctx, query, args...).Scan(&out.WatchedMovies, &out.WatchedEpisodes, &out.EstimatedContentMS); err != nil {
		return ViewingStatistics{}, fmt.Errorf("catalog: query viewing statistics: %w", err)
	}
	// The native player consumes JSON numbers and must not silently round totals.
	const maxSafeInteger = 1<<53 - 1
	if out.EstimatedContentMS > maxSafeInteger {
		return ViewingStatistics{}, fmt.Errorf("catalog: viewing statistics exceed supported duration")
	}
	return out, nil
}
