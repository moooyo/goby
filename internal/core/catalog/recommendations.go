package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

type recommendationQueryRepository interface {
	QueryRecommendations(context.Context, UserAccess, []int64, int64) ([]ItemSummary, error)
}

// ListRecommendations returns a small ranked shelf of visible films and series
// related to the source by shared genres or credited people, backed by a
// short-TTL generation-fenced cache (plus cross-user static ranking reuse when
// supported by the repository) with live write-through playstate overlay.
func (s *Service) ListRecommendations(ctx context.Context, access UserAccess, itemID int64) ([]ItemSummary, error) {
	if s == nil || s.repo == nil {
		return nil, ErrNotFound
	}
	repo, ok := s.repo.(recommendationQueryRepository)
	if !ok || itemID <= 0 {
		return nil, ErrNotFound
	}
	var buf [16]int64
	libraryIDs, err := s.collectAllowedLibIDsPG(ctx, access, buf[:0])
	if err != nil {
		return nil, err
	}
	if len(libraryIDs) == 0 {
		return nil, ErrNotFound
	}
	if !slices.IsSorted(libraryIDs) {
		slices.Sort(libraryIDs)
	}

	if s.queryCache == nil {
		items, err := repo.QueryRecommendations(ctx, access, libraryIDs, itemID)
		if err != nil {
			return nil, err
		}
		s.overlayWriteThroughList(access.UserID, items)
		return items, nil
	}

	catGen := s.effectiveCatalogGen(access)
	psGen := s.currentPlaystateGen(access.UserID)
	policy, policyHash := normalizeAccessPolicy(access)
	libsHash := hashLibraryIDs(libraryIDs)
	uKey := recsUserCacheKey{
		userID:     access.UserID,
		itemID:     itemID,
		allLibs:    access.AllLibraries,
		libsHash:   libsHash,
		policyHash: policyHash,
	}
	if cached, hit := s.queryCache.GetRecsUser(uKey, libraryIDs, policy, catGen, psGen); hit {
		s.overlayWriteThroughList(access.UserID, cached)
		return cached, nil
	}

	queryLibs := slices.Clone(libraryIDs)
	loadUser := func(work context.Context) ([]ItemSummary, error) {
		if cached, hit := s.queryCache.GetRecsUser(uKey, queryLibs, policy, catGen, psGen); hit {
			return cached, nil
		}
		var (
			items []ItemSummary
			qErr  error
		)
		if loader, canOverlay := s.repo.(userStateSummaryLoader); canOverlay {
			items, qErr = s.loadRecommendationsStatic(work, repo, access, queryLibs, itemID, policy, libsHash, policyHash, catGen)
			if qErr != nil {
				return nil, qErr
			}
			if access.UserID > 0 && len(items) > 0 {
				if lErr := loader.LoadUserStatesForSummaries(work, access.UserID, items); lErr != nil {
					return nil, lErr
				}
			}
		} else {
			items, qErr = repo.QueryRecommendations(work, access, queryLibs, itemID)
			if qErr != nil {
				return nil, qErr
			}
		}
		if s.effectiveCatalogGen(access) == catGen && s.currentPlaystateGen(access.UserID) == psGen {
			s.queryCache.SetRecsUser(uKey, queryLibs, policy, catGen, psGen, items)
		}
		return items, nil
	}

	var items []ItemSummary
	if s.recsUserFlight != nil {
		var shared bool
		items, err, shared = s.recsUserFlight.DoShared(ctx, recsUserFlightKey{key: uKey, catGen: catGen, psGen: psGen}, loadUser)
		if err != nil {
			return nil, err
		}
		if shared {
			items = cloneItemSummaries(items)
		}
	} else {
		items, err = loadUser(ctx)
		if err != nil {
			return nil, err
		}
	}
	s.overlayWriteThroughList(access.UserID, items)
	return items, nil
}

func (s *Service) loadRecommendationsStatic(
	ctx context.Context,
	repo recommendationQueryRepository,
	access UserAccess,
	sortedLibs []int64,
	itemID int64,
	policy accessPolicyKey,
	libsHash, policyHash, catGen uint64,
) ([]ItemSummary, error) {
	sKey := recsStaticCacheKey{
		itemID:     itemID,
		allLibs:    access.AllLibraries,
		libsHash:   libsHash,
		policyHash: policyHash,
	}
	if cached, hit := s.queryCache.GetRecsStatic(sKey, sortedLibs, policy, catGen); hit {
		return cached, nil
	}
	anonAccess := UserAccess{
		AllLibraries:      access.AllLibraries,
		AllowedLibraries:  access.AllowedLibraries,
		MaxParentalRating: access.MaxParentalRating,
		BlockedTags:       access.BlockedTags,
	}
	load := func(work context.Context) ([]ItemSummary, error) {
		if cached, hit := s.queryCache.GetRecsStatic(sKey, sortedLibs, policy, catGen); hit {
			return cached, nil
		}
		loaded, err := repo.QueryRecommendations(work, anonAccess, sortedLibs, itemID)
		if err != nil {
			return nil, err
		}
		if s.effectiveCatalogGen(access) == catGen {
			s.queryCache.SetRecsStatic(sKey, sortedLibs, policy, catGen, loaded)
		}
		return loaded, nil
	}
	if s.recsStaticFlight != nil {
		base, err, shared := s.recsStaticFlight.DoShared(ctx, recsStaticFlightKey{key: sKey, catGen: catGen}, load)
		if err != nil {
			return nil, err
		}
		if shared {
			return cloneStaticItemSummaries(base), nil
		}
		return base, nil
	}
	return load(ctx)
}

// QueryRecommendations ranks within the same SQL snapshot as source validation
// and applies visibility both to the source and to every result. The genre and
// reverse credit indexes supply candidates; rows with no metadata match never
// enter the ranking. Only the top 16 are hydrated with artwork and user state.
func (r *PGRepository) QueryRecommendations(ctx context.Context, access UserAccess, libraryIDs []int64, itemID int64) ([]ItemSummary, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	args := []any{itemID, libraryIDs, access.UserID}
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	conds := []string{
		"ci.deleted_at IS NULL",
		"ci.library_id = ANY($2::bigint[])",
		"EXISTS (SELECT 1 FROM libraries l WHERE l.id = ci.library_id AND l.deleted_at IS NULL)",
	}
	if access.MaxParentalRating != nil {
		conds = append(conds, fmt.Sprintf("(ci.parental_rating IS NULL OR ci.parental_rating <= %s)", addArg(*access.MaxParentalRating)))
	}
	if blocked := normalizeBlockedTagsLower(access.BlockedTags); len(blocked) > 0 {
		conds = append(conds, blockedTagsNotMatchSQL("ci.tags", addArg(blocked)))
	}
	visible := strings.Join(conds, " AND ")

	query := fmt.Sprintf(`
		WITH visible_origin AS MATERIALIZED (
			SELECT ci.id, ci.kind, ci.genres, ci.canonical_key
			FROM catalog_items ci
			WHERE ci.id = $1 AND %s
		), origin AS (
			SELECT * FROM visible_origin WHERE kind IN ('movie', 'series')
		), origin_people AS (
			SELECT DISTINCT ie.entity_id
			FROM origin o JOIN item_entities ie ON ie.item_id = o.id
			JOIN entities e ON e.id = ie.entity_id AND e.kind = 'person'
		), signals AS (
			SELECT ci.id, 2 * (SELECT count(*) FROM unnest(o.genres) AS g(name) WHERE g.name = ANY(ci.genres)) AS score
			FROM origin o JOIN catalog_items ci ON ci.genres && o.genres
			WHERE ci.kind IN ('movie', 'series') AND %s AND ci.id <> o.id
			UNION ALL
			SELECT ci.id, 3 * COUNT(DISTINCT op.entity_id) AS score
			FROM origin_people op JOIN item_entities ie ON ie.entity_id = op.entity_id
			JOIN catalog_items ci ON ci.id = ie.item_id
			WHERE ci.kind IN ('movie', 'series') AND %s AND ci.id <> $1
			GROUP BY ci.id
		), ranked AS (
			SELECT ci.id, SUM(s.score) AS score, ci.kind = o.kind AS same_kind, ci.community_rating,
				nullif(ci.canonical_key, '') AS canonical_key
			FROM signals s JOIN catalog_items ci ON ci.id = s.id CROSS JOIN origin o
			WHERE nullif(o.canonical_key, '') IS NULL OR ci.canonical_key IS DISTINCT FROM o.canonical_key
			GROUP BY ci.id, o.kind
		), unique_ranked AS (
			SELECT id, score, same_kind, community_rating,
				ROW_NUMBER() OVER (PARTITION BY canonical_key, CASE WHEN canonical_key IS NULL THEN id END
					ORDER BY score DESC, same_kind DESC, community_rating DESC NULLS LAST, id) AS duplicate_rank
			FROM ranked
		), page AS (
			SELECT id, ROW_NUMBER() OVER (ORDER BY score DESC, same_kind DESC, community_rating DESC NULLS LAST, id) AS rn
			FROM unique_ranked WHERE duplicate_rank = 1 ORDER BY rn LIMIT 16
		), counted AS (
			SELECT CASE WHEN EXISTS (SELECT 1 FROM visible_origin) THEN 0 ELSE -1 END AS total_count
		), %s
		%s`, visible, visible, visible, pageDurationsCTE, buildCountedPageWithUserTail("$3", access.UserID > 0))

	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("catalog: query item recommendations: %w", err)
	}
	defer rows.Close()
	var items []ItemSummary
	for rows.Next() {
		item, originStatus, hasItem, err := scanPagedItemSummaryWithUserRow(rows)
		if err != nil {
			return nil, fmt.Errorf("catalog: scan recommendation: %w", err)
		}
		// Use the shared page projection's sentinel row to distinguish a hidden
		// or missing origin from an authorized item with no recommendations.
		if originStatus < 0 {
			return nil, ErrNotFound
		}
		if hasItem {
			items = append(items, item)
		}
	}
	return items, rows.Err()
}
