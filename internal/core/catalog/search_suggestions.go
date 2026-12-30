package catalog

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

const maxSuggestionsPerKind = 4

// CatalogSuggestion identifies real metadata associated with a visible film or series.
type CatalogSuggestion struct {
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	PersonID int64  `json:"person_id,omitempty"`
}

type cachedSuggestionRepository interface {
	QueryLibraryGenres(ctx context.Context, libraryID int64) ([]string, error)
	QueryCatalogSuggestionsWithGenres(ctx context.Context, access UserAccess, name string, candidateGenres []string, verifyGenres bool) ([]CatalogSuggestion, error)
}

// utf8PrefixUpperBound computes the exact exclusive upper bound in UTF-8 byte
// order (PostgreSQL COLLATE "C") for all strings starting with prefix.
func utf8PrefixUpperBound(prefix string) (string, bool) {
	runes := []rune(prefix)
	for i := len(runes) - 1; i >= 0; i-- {
		r := runes[i]
		if r >= utf8.MaxRune {
			continue
		}
		next := r + 1
		if next >= 0xD800 && next <= 0xDFFF {
			next = 0xE000
		}
		out := make([]rune, i+1)
		copy(out, runes[:i])
		out[i] = next
		return string(out), true
	}
	return "", false
}

func (s *Service) getLibraryGenres(ctx context.Context, repo cachedSuggestionRepository, libraryID int64) ([]string, error) {
	s.genresMu.RLock()
	if s.libGenres != nil {
		if cached, ok := s.libGenres[libraryID]; ok {
			s.genresMu.RUnlock()
			return cached, nil
		}
	}
	epoch := s.genreEpochForLibraryLocked(libraryID)
	s.genresMu.RUnlock()

	key := genresFlightKey{libraryID: libraryID, epoch: epoch}
	return s.genresFlights.Do(ctx, key, func(flightCtx context.Context) ([]string, error) {
		s.genresMu.RLock()
		if s.libGenres != nil {
			if cached, ok := s.libGenres[libraryID]; ok {
				s.genresMu.RUnlock()
				return cached, nil
			}
		}
		s.genresMu.RUnlock()

		genres, err := repo.QueryLibraryGenres(flightCtx, libraryID)
		if err != nil {
			return nil, err
		}
		if genres == nil {
			genres = []string{}
		}

		s.genresMu.Lock()
		if epoch == s.genreEpochForLibraryLocked(libraryID) {
			if s.libGenres == nil {
				s.libGenres = make(map[int64][]string, 8)
			}
			s.libGenres[libraryID] = genres
		}
		s.genresMu.Unlock()
		return genres, nil
	})
}

// matchCachedGenres filters sorted per-library genre lists by prefix,
// deduplicates across libraries, and orders exact match first then C byte order.
func matchCachedGenres(perLib [][]string, prefix string, limit int) []string {
	var (
		seen map[string]struct{}
		out  []string
	)
	for _, genres := range perLib {
		if len(genres) == 0 {
			continue
		}
		start, _ := slices.BinarySearch(genres, prefix)
		for i := start; i < len(genres); i++ {
			g := genres[i]
			if !strings.HasPrefix(g, prefix) {
				break
			}
			if len(perLib) > 1 {
				if seen == nil {
					seen = make(map[string]struct{}, 8)
				}
				if _, dup := seen[g]; dup {
					continue
				}
				seen[g] = struct{}{}
			}
			out = append(out, g)
		}
	}
	if len(out) <= 1 {
		return out
	}
	slices.SortFunc(out, func(a, b string) int {
		aExact := a == prefix
		bExact := b == prefix
		if aExact != bExact {
			if aExact {
				return -1
			}
			return 1
		}
		return cmp.Compare(a, b)
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

func (s *Service) SearchCatalogSuggestions(ctx context.Context, access UserAccess, name string) ([]CatalogSuggestion, error) {
	if s == nil || s.repo == nil {
		return nil, nil
	}
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return nil, nil
	}
	if repo, ok := s.repo.(cachedSuggestionRepository); ok {
		var libBuf [16]int64
		libraryIDs, err := s.collectAllowedLibIDsPG(ctx, access, libBuf[:0])
		if err != nil || len(libraryIDs) == 0 {
			return nil, err
		}
		perLib := make([][]string, 0, len(libraryIDs))
		for _, libID := range libraryIDs {
			genres, gErr := s.getLibraryGenres(ctx, repo, libID)
			if gErr != nil {
				return nil, gErr
			}
			if len(genres) > 0 {
				perLib = append(perLib, genres)
			}
		}
		restricted := access.MaxParentalRating != nil || len(normalizeBlockedTagsLower(access.BlockedTags)) > 0
		if !restricted {
			matched := matchCachedGenres(perLib, name, maxSuggestionsPerKind)
			return repo.QueryCatalogSuggestionsWithGenres(ctx, access, name, matched, false)
		}
		candidates := matchCachedGenres(perLib, name, 0)
		return repo.QueryCatalogSuggestionsWithGenres(ctx, access, name, candidates, len(candidates) > 0)
	}
	repo, ok := s.repo.(interface {
		QueryCatalogSuggestions(context.Context, UserAccess, string) ([]CatalogSuggestion, error)
	})
	if !ok {
		return nil, nil
	}
	return repo.QueryCatalogSuggestions(ctx, access, name)
}

// QueryLibraryGenres returns the sorted distinct lowercase genres present on
// active movies and series in libraryID.
func (r *PGRepository) QueryLibraryGenres(ctx context.Context, libraryID int64) ([]string, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	if libraryID <= 0 {
		return nil, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT g.name
		FROM catalog_items ci
		CROSS JOIN LATERAL unnest(ci.genres) AS g(name)
		WHERE ci.library_id = $1
		  AND ci.deleted_at IS NULL
		  AND ci.kind IN ('movie', 'series')
		  AND EXISTS (SELECT 1 FROM libraries l WHERE l.id = ci.library_id AND l.deleted_at IS NULL)
		GROUP BY g.name
		ORDER BY g.name COLLATE "C"`,
		libraryID,
	)
	if err != nil {
		return nil, fmt.Errorf("catalog: query library genres: %w", err)
	}
	defer rows.Close()
	genres := []string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		genres = append(genres, name)
	}
	return genres, rows.Err()
}

func buildSuggestionsVisibilityConds(access UserAccess, addArg func(any) string) (string, bool) {
	conds := []string{
		"ci.deleted_at IS NULL",
		"ci.kind IN ('movie', 'series')",
		"EXISTS (SELECT 1 FROM libraries l WHERE l.id = ci.library_id AND l.deleted_at IS NULL)",
	}
	if !access.AllLibraries {
		if len(access.AllowedLibraries) == 0 {
			return "", false
		}
		libraryIDs := make([]int64, 0, len(access.AllowedLibraries))
		for id := range access.AllowedLibraries {
			libraryIDs = append(libraryIDs, id)
		}
		slices.Sort(libraryIDs)
		conds = append(conds, fmt.Sprintf("ci.library_id = ANY(%s::bigint[])", addArg(libraryIDs)))
	}
	if access.MaxParentalRating != nil {
		conds = append(conds, fmt.Sprintf("(ci.parental_rating IS NULL OR ci.parental_rating <= %s)", addArg(*access.MaxParentalRating)))
	}
	if blocked := normalizeBlockedTagsLower(access.BlockedTags); len(blocked) > 0 {
		conds = append(conds, blockedTagsNotMatchSQL("ci.tags", addArg(blocked)))
	}
	return strings.Join(conds, " AND "), true
}

func buildPrefixRangeCond(col string, name string, addArg func(any) string) (loArg string, cond string) {
	loArg = addArg(name)
	if hi, ok := utf8PrefixUpperBound(name); ok {
		hiArg := addArg(hi)
		return loArg, fmt.Sprintf(`%s COLLATE "C" >= %s AND %s COLLATE "C" < %s`, col, loArg, col, hiArg)
	}
	return loArg, fmt.Sprintf(`%s COLLATE "C" >= %s`, col, loArg)
}

func buildCatalogSuggestionsSQL(
	access UserAccess,
	name string,
	candidateGenres []string,
	useCachedGenres bool,
	verifyGenres bool,
) (string, []any, bool) {
	var args []any
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	loArg, personPrefixCond := buildPrefixRangeCond("e.norm_name", name, addArg)
	visible, ok := buildSuggestionsVisibilityConds(access, addArg)
	if !ok {
		return "", nil, false
	}

	peopleCTE := fmt.Sprintf(`people AS (
		SELECT 'person'::text AS kind, e.name, e.id, (e.norm_name COLLATE "C" = %s) AS exact
		FROM entities e
		WHERE e.kind = 'person' AND %s
		AND EXISTS (SELECT 1 FROM item_entities ie JOIN catalog_items ci ON ci.id = ie.item_id
			WHERE ie.entity_id = e.id AND %s)
		ORDER BY e.norm_name COLLATE "C", e.id LIMIT %d
	)`, loArg, personPrefixCond, visible, maxSuggestionsPerKind)

	if useCachedGenres {
		if len(candidateGenres) == 0 {
			query := fmt.Sprintf(`WITH %s
			SELECT kind, name, id FROM people
			ORDER BY exact DESC, kind, name COLLATE "C", id`, peopleCTE)
			return query, args, true
		}
		genresArg := addArg(candidateGenres)
		var genresCTE string
		if verifyGenres {
			genresCTE = fmt.Sprintf(`genres AS (
				SELECT 'genre'::text AS kind, g.name, 0::bigint AS id, (g.name = %s) AS exact
				FROM unnest(%s::text[]) AS g(name)
				WHERE EXISTS (
					SELECT 1 FROM catalog_items ci
					WHERE ci.genres @> ARRAY[g.name] AND %s
				)
				ORDER BY exact DESC, g.name COLLATE "C" LIMIT %d
			)`, loArg, genresArg, visible, maxSuggestionsPerKind)
		} else {
			genresCTE = fmt.Sprintf(`genres AS (
				SELECT 'genre'::text AS kind, g.name, 0::bigint AS id, (g.name = %s) AS exact
				FROM unnest(%s::text[]) AS g(name)
			)`, loArg, genresArg)
		}
		query := fmt.Sprintf(`WITH %s, %s
		SELECT kind, name, id FROM (SELECT * FROM people UNION ALL SELECT * FROM genres) hints
		ORDER BY exact DESC, kind, name COLLATE "C", id`, peopleCTE, genresCTE)
		return query, args, true
	}

	genrePrefixCond := fmt.Sprintf(`g.name COLLATE "C" >= %s`, loArg)
	if hi, ok := utf8PrefixUpperBound(name); ok {
		// Reuse $2 when upper bound was already added for personPrefixCond.
		_ = hi
		genrePrefixCond = fmt.Sprintf(`g.name COLLATE "C" >= %s AND g.name COLLATE "C" < $2`, loArg)
	}
	query := fmt.Sprintf(`WITH %s, genres AS (
		SELECT 'genre'::text AS kind, g.name, 0::bigint AS id, (g.name = %s) AS exact
		FROM catalog_items ci CROSS JOIN LATERAL unnest(ci.genres) AS g(name)
		WHERE %s AND %s
		GROUP BY g.name
		ORDER BY exact DESC, g.name COLLATE "C" LIMIT %d
	)
	SELECT kind, name, id FROM (SELECT * FROM people UNION ALL SELECT * FROM genres) hints
	ORDER BY exact DESC, kind, name COLLATE "C", id`, peopleCTE, loArg, visible, genrePrefixCond, maxSuggestionsPerKind)
	return query, args, true
}

func (r *PGRepository) execCatalogSuggestionsQuery(ctx context.Context, query string, args []any) ([]CatalogSuggestion, error) {
	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("catalog: query search suggestions: %w", err)
	}
	defer rows.Close()
	var suggestions []CatalogSuggestion
	for rows.Next() {
		var entry CatalogSuggestion
		if err := rows.Scan(&entry.Kind, &entry.Name, &entry.PersonID); err != nil {
			return nil, err
		}
		suggestions = append(suggestions, entry)
	}
	return suggestions, rows.Err()
}

// QueryCatalogSuggestionsWithGenres queries person suggestions via
// entities_kind_norm_name_c_idx and merges pre-filtered cached genres without
// unnesting catalog_items.genres across the table on every keystroke.
func (r *PGRepository) QueryCatalogSuggestionsWithGenres(
	ctx context.Context,
	access UserAccess,
	name string,
	candidateGenres []string,
	verifyGenres bool,
) ([]CatalogSuggestion, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return nil, nil
	}
	query, args, ok := buildCatalogSuggestionsSQL(access, name, candidateGenres, true, verifyGenres)
	if !ok {
		return nil, nil
	}
	return r.execCatalogSuggestionsQuery(ctx, query, args)
}

// QueryCatalogSuggestions bounds the returned metadata and applies the same
// library and content policy as the video browse route. A person without a
// visible credit is never suggested, even when their name is known exactly.
func (r *PGRepository) QueryCatalogSuggestions(ctx context.Context, access UserAccess, name string) ([]CatalogSuggestion, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return nil, nil
	}
	query, args, ok := buildCatalogSuggestionsSQL(access, name, nil, false, false)
	if !ok {
		return nil, nil
	}
	return r.execCatalogSuggestionsQuery(ctx, query, args)
}
