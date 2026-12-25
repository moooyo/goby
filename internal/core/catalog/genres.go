package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// GenreCardSummary is a count and representative artwork from visible catalog items.
// Artwork keys are signed at the HTTP edge.
type GenreCardSummary struct {
	Name            string
	Count           int
	BackdropBlobKey string
	PosterBlobKey   string
}

// ListGenreCards lists the eight largest genres of visible movies and series,
// backed by a short-TTL catalog-generation-fenced cache with singleflight coalescing.
func (s *Service) ListGenreCards(ctx context.Context, access UserAccess) ([]GenreCardSummary, error) {
	if s == nil || s.repo == nil {
		return nil, nil
	}
	var buf [16]int64
	libraryIDs, err := s.collectAllowedLibIDsPG(ctx, access, buf[:0])
	if err != nil || len(libraryIDs) == 0 {
		return nil, err
	}
	if !slices.IsSorted(libraryIDs) {
		slices.Sort(libraryIDs)
	}
	if s.queryCache == nil {
		return s.repo.QueryGenreCards(ctx, access, libraryIDs)
	}
	catGen := s.effectiveCatalogGen(access)
	policy, policyHash := normalizeAccessPolicy(access)
	key := genreCardsCacheKey{
		allLibs:    access.AllLibraries,
		libsHash:   hashLibraryIDs(libraryIDs),
		policyHash: policyHash,
	}
	if cached, hit := s.queryCache.GetGenreCards(key, libraryIDs, policy, catGen); hit {
		return cached, nil
	}
	load := func(work context.Context) ([]GenreCardSummary, error) {
		if cached, hit := s.queryCache.GetGenreCards(key, libraryIDs, policy, catGen); hit {
			return cached, nil
		}
		cards, qErr := s.repo.QueryGenreCards(work, access, libraryIDs)
		if qErr != nil {
			return nil, qErr
		}
		if s.effectiveCatalogGen(access) == catGen {
			s.queryCache.SetGenreCards(key, libraryIDs, policy, catGen, cards)
		}
		return cards, nil
	}
	if s.genreCardsFlight != nil {
		queryLibs := slices.Clone(libraryIDs)
		libraryIDs = queryLibs
		cards, qErr, shared := s.genreCardsFlight.DoShared(ctx, genreCardsFlightKey{key: key, catGen: catGen}, load)
		if qErr != nil {
			return nil, qErr
		}
		if shared {
			return slices.Clone(cards), nil
		}
		return cards, nil
	}
	return load(ctx)
}

// BrowseGenre pages through visible movies and series matching one exact genre.
func (s *Service) BrowseGenre(ctx context.Context, access UserAccess, name string, offset, limit int) ([]ItemSummary, int, error) {
	var buf [16]int64
	libraryIDs, err := s.collectAllowedLibIDsPG(ctx, access, buf[:0])
	if err != nil || len(libraryIDs) == 0 {
		return nil, 0, err
	}
	return s.QueryLongTail(ctx, access, LongTailFilter{
		LibraryIDs: libraryIDs,
		Kinds:      []ItemKind{KindMovie, KindSeries},
		Genres:     []string{name},
		SortBy:     SortBySortTitle,
		Offset:     offset,
		Limit:      limit,
	})
}

// QueryGenreCards counts the same canonical genres used by QueryLongTail.
// The metadata writer normalizes the indexed genre array to unique lowercase keys.
func (r *PGRepository) QueryGenreCards(ctx context.Context, access UserAccess, libraryIDs []int64) ([]GenreCardSummary, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	if len(libraryIDs) == 0 {
		return nil, nil
	}
	args := []any{libraryIDs}
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	conds := []string{
		"ci.deleted_at IS NULL",
		"ci.library_id = ANY($1::bigint[])",
		"ci.kind IN ('movie', 'series')",
		"EXISTS (SELECT 1 FROM libraries l WHERE l.id = ci.library_id AND l.deleted_at IS NULL)",
	}
	if access.MaxParentalRating != nil {
		p := addArg(*access.MaxParentalRating)
		conds = append(conds, fmt.Sprintf("(ci.parental_rating IS NULL OR ci.parental_rating <= %s)", p))
	}
	if blocked := normalizeBlockedTagsLower(access.BlockedTags); len(blocked) > 0 {
		conds = append(conds, blockedTagsNotMatchSQL("ci.tags", addArg(blocked)))
	}

	query := fmt.Sprintf(`
		WITH genre_items AS MATERIALIZED (
			SELECT genre.name, ci.id, ci.added_at,
				NULLIF(ci.artwork->>'backdrop', '') AS backdrop,
				NULLIF(ci.artwork->>'poster', '') AS poster
			FROM catalog_items ci
			CROSS JOIN LATERAL unnest(ci.genres) AS genre(name)
			WHERE %s
		), popular AS (
			SELECT name, COUNT(*) AS item_count
			FROM genre_items
			GROUP BY name
			ORDER BY item_count DESC, name COLLATE "C"
			LIMIT 8
		), covers AS (
			SELECT DISTINCT ON (gi.name) gi.name, gi.backdrop, gi.poster
			FROM genre_items gi JOIN popular USING (name)
			WHERE gi.backdrop IS NOT NULL OR gi.poster IS NOT NULL
			ORDER BY gi.name, (gi.backdrop IS NOT NULL) DESC, gi.added_at DESC, gi.id DESC
		)
		SELECT p.name, p.item_count, COALESCE(c.backdrop, ''), COALESCE(c.poster, '')
		FROM popular p LEFT JOIN covers c USING (name)
		ORDER BY p.item_count DESC, p.name COLLATE "C"`, strings.Join(conds, " AND "))

	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("catalog: query genre cards: %w", err)
	}
	defer rows.Close()
	var cards []GenreCardSummary
	for rows.Next() {
		var card GenreCardSummary
		if err := rows.Scan(&card.Name, &card.Count, &card.BackdropBlobKey, &card.PosterBlobKey); err != nil {
			return nil, fmt.Errorf("catalog: scan genre card: %w", err)
		}
		cards = append(cards, card)
	}
	return cards, rows.Err()
}
