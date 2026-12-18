package catalog

import (
	"context"
	"fmt"
	"strings"
)

// CatalogSuggestion identifies real metadata associated with a visible film or series.
type CatalogSuggestion struct {
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	PersonID int64  `json:"person_id,omitempty"`
}

func (s *Service) SearchCatalogSuggestions(ctx context.Context, access UserAccess, name string) ([]CatalogSuggestion, error) {
	repo, ok := s.repo.(interface {
		QueryCatalogSuggestions(context.Context, UserAccess, string) ([]CatalogSuggestion, error)
	})
	if !ok {
		return nil, nil
	}
	return repo.QueryCatalogSuggestions(ctx, access, name)
}

// QueryCatalogSuggestions bounds the returned metadata and applies the same
// library and content policy as the video browse route. A person without a
// visible credit is never suggested, even when their name is known exactly.
func (r *PGRepository) QueryCatalogSuggestions(ctx context.Context, access UserAccess, name string) ([]CatalogSuggestion, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	name = strings.ToLower(strings.TrimSpace(name))
	args := []any{escapeILIKE(name) + "%", name}
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	conds := []string{"ci.deleted_at IS NULL", "ci.kind IN ('movie', 'series')", "EXISTS (SELECT 1 FROM libraries l WHERE l.id = ci.library_id AND l.deleted_at IS NULL)"}
	if !access.AllLibraries {
		if len(access.AllowedLibraries) == 0 {
			return nil, nil
		}
		libraryIDs := make([]int64, 0, len(access.AllowedLibraries))
		for id := range access.AllowedLibraries {
			libraryIDs = append(libraryIDs, id)
		}
		conds = append(conds, fmt.Sprintf("ci.library_id = ANY(%s::bigint[])", addArg(libraryIDs)))
	}
	if access.MaxParentalRating != nil {
		conds = append(conds, fmt.Sprintf("(ci.parental_rating IS NULL OR ci.parental_rating <= %s)", addArg(*access.MaxParentalRating)))
	}
	if blocked := normalizeBlockedTagsLower(access.BlockedTags); len(blocked) > 0 {
		conds = append(conds, blockedTagsNotMatchSQL("ci.tags", addArg(blocked)))
	}
	visible := strings.Join(conds, " AND ")
	query := fmt.Sprintf(`WITH people AS (
		SELECT 'person'::text AS kind, e.name, e.id, e.norm_name = $2 AS exact
		FROM entities e
		WHERE e.kind = 'person' AND e.norm_name LIKE $1 ESCAPE '\'
		AND EXISTS (SELECT 1 FROM item_entities ie JOIN catalog_items ci ON ci.id = ie.item_id
			WHERE ie.entity_id = e.id AND %s)
		ORDER BY exact DESC, e.norm_name COLLATE "C", e.id LIMIT 4
	), genres AS (
		SELECT DISTINCT 'genre'::text AS kind, g.name, 0::bigint AS id, g.name = $2 AS exact
		FROM catalog_items ci CROSS JOIN LATERAL unnest(ci.genres) AS g(name)
		WHERE %s AND g.name LIKE $1 ESCAPE '\'
		ORDER BY exact DESC, g.name LIMIT 4
	)
	SELECT kind, name, id FROM (SELECT * FROM people UNION ALL SELECT * FROM genres) hints
	ORDER BY exact DESC, kind, name COLLATE "C", id`, visible, visible)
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
