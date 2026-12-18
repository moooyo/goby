package catalog

import (
	"context"
	"fmt"
	"strings"
)

// FavoriteVideoCounts counts visible favorites in the two browse categories.
type FavoriteVideoCounts struct {
	Movie  int `json:"movie"`
	Series int `json:"series"`
}

// BrowseVideos limits cross-library browsing to films and series, using the
// normal catalog access rules, stable sort order, and detail-page projection.
func (s *Service) BrowseVideos(ctx context.Context, access UserAccess, filter LongTailFilter) ([]ItemSummary, int, *FavoriteVideoCounts, error) {
	if len(filter.Kinds) == 0 {
		filter.Kinds = []ItemKind{KindMovie, KindSeries}
	}
	filter.AggregateSeriesHeight = true
	items, total, err := s.QueryLongTail(ctx, access, filter)
	if err != nil || filter.Favorite == nil || !*filter.Favorite {
		return items, total, nil, err
	}
	counter, ok := s.repo.(interface {
		QueryFavoriteVideoCounts(context.Context, UserAccess, []int64) (FavoriteVideoCounts, error)
	})
	if !ok {
		return items, total, nil, nil
	}
	counts, err := counter.QueryFavoriteVideoCounts(ctx, access, filter.LibraryIDs)
	return items, total, &counts, err
}

// QueryFavoriteVideoCounts reads just the viewer's indexed favorite states.
func (r *PGRepository) QueryFavoriteVideoCounts(ctx context.Context, access UserAccess, libraryIDs []int64) (FavoriteVideoCounts, error) {
	if err := r.ensurePool(); err != nil {
		return FavoriteVideoCounts{}, err
	}
	if len(libraryIDs) == 0 {
		if access.AllLibraries {
			// An empty set for an unrestricted viewer means no library filter.
			libraryIDs = nil
		} else {
			for id := range access.AllowedLibraries {
				libraryIDs = append(libraryIDs, id)
			}
			if len(libraryIDs) == 0 {
				return FavoriteVideoCounts{}, nil
			}
		}
	} else if !access.AllLibraries {
		allowed := make([]int64, 0, len(libraryIDs))
		for _, id := range libraryIDs {
			if access.AllowsLibrary(id) {
				allowed = append(allowed, id)
			}
		}
		if len(allowed) == 0 {
			return FavoriteVideoCounts{}, nil
		}
		libraryIDs = allowed
	}
	args := []any{access.UserID}
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	conds := []string{"uis.user_id = $1", "uis.favorite", "ci.deleted_at IS NULL", "l.deleted_at IS NULL", "ci.kind IN ('movie', 'series')"}
	if len(libraryIDs) > 0 {
		conds = append(conds, fmt.Sprintf("ci.library_id = ANY(%s::bigint[])", addArg(libraryIDs)))
	}
	if access.MaxParentalRating != nil {
		conds = append(conds, fmt.Sprintf("(ci.parental_rating IS NULL OR ci.parental_rating <= %s)", addArg(*access.MaxParentalRating)))
	}
	if blocked := normalizeBlockedTagsLower(access.BlockedTags); len(blocked) > 0 {
		conds = append(conds, blockedTagsNotMatchSQL("ci.tags", addArg(blocked)))
	}
	query := `SELECT COUNT(*) FILTER (WHERE ci.kind = 'movie'), COUNT(*) FILTER (WHERE ci.kind = 'series')
		FROM user_item_state uis JOIN catalog_items ci ON ci.id = uis.item_id
		JOIN libraries l ON l.id = ci.library_id WHERE ` + strings.Join(conds, " AND ")
	var counts FavoriteVideoCounts
	if err := r.pool.QueryRow(ctx, query, args...).Scan(&counts.Movie, &counts.Series); err != nil {
		return FavoriteVideoCounts{}, fmt.Errorf("catalog: query favorite video counts: %w", err)
	}
	return counts, nil
}
