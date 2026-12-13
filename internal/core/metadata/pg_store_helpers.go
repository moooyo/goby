package metadata

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/moooyo/goby/internal/kernel/metacodec"
)

type pgQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func (r *PGRepository) loadEntities(ctx context.Context, itemIDs []int64) (map[int64][]metacodec.EntityRef, error) {
	return loadEntitiesFrom(ctx, r.pool, itemIDs)
}

func loadEntitiesFrom(ctx context.Context, q pgQuerier, itemIDs []int64) (map[int64][]metacodec.EntityRef, error) {
	rows, err := q.Query(ctx, `
		SELECT
			ie.item_id,
			e.kind,
			e.name,
			ie.role,
			ie.character_name,
			ie.sort_order
		FROM item_entities ie
		JOIN entities e ON e.id = ie.entity_id
		WHERE ie.item_id = ANY($1)
		ORDER BY ie.item_id ASC, ie.sort_order ASC, e.id ASC
	`, itemIDs)
	if err != nil {
		return nil, fmt.Errorf("metadata: load item_entities: %w", err)
	}
	defer rows.Close()

	res := make(map[int64][]metacodec.EntityRef, len(itemIDs))
	for rows.Next() {
		var (
			itemID int64
			ref    metacodec.EntityRef
		)
		if err := rows.Scan(&itemID, &ref.Kind, &ref.Name, &ref.Role, &ref.Character, &ref.SortOrder); err != nil {
			return nil, fmt.Errorf("metadata: scan item_entity: %w", err)
		}
		res[itemID] = append(res[itemID], ref)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("metadata: iterate item_entities: %w", err)
	}
	return res, nil
}

func (r *PGRepository) loadOrderings(ctx context.Context, itemIDs []int64) (map[int64][]metacodec.Ordering, error) {
	return loadOrderingsFrom(ctx, r.pool, itemIDs)
}

func loadOrderingsFrom(ctx context.Context, q pgQuerier, itemIDs []int64) (map[int64][]metacodec.Ordering, error) {
	rows, err := q.Query(ctx, `
		SELECT item_id, scheme, group_num, item_num
		FROM catalog_orderings
		WHERE item_id = ANY($1)
		ORDER BY item_id ASC, scheme ASC
	`, itemIDs)
	if err != nil {
		return nil, fmt.Errorf("metadata: load catalog_orderings: %w", err)
	}
	defer rows.Close()

	res := make(map[int64][]metacodec.Ordering, len(itemIDs))
	for rows.Next() {
		var (
			itemID int64
			ord    metacodec.Ordering
		)
		if err := rows.Scan(&itemID, &ord.Scheme, &ord.GroupNum, &ord.ItemNum); err != nil {
			return nil, fmt.Errorf("metadata: scan catalog_ordering: %w", err)
		}
		res[itemID] = append(res[itemID], ord)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("metadata: iterate catalog_orderings: %w", err)
	}
	return res, nil
}

type preparedEntity struct {
	kind      string
	name      string
	normName  string
	role      string
	character string
	sortOrder int
}

type entityLookupKey struct {
	kind     string
	normName string
}

// prepareEntitiesForSync normalizes, deduplicates, and deterministically sorts
// entities by (kind, norm_name, role, sort_order) so concurrent metadata_import
// transactions always acquire row locks on the shared entities table in identical
// global order, eliminating PostgreSQL deadlocks.
func prepareEntitiesForSync(entities []metacodec.EntityRef) []preparedEntity {
	if len(entities) == 0 {
		return nil
	}
	type dedupKey struct {
		kind      string
		normName  string
		role      string
		sortOrder int
	}
	seen := make(map[dedupKey]struct{}, len(entities))
	out := make([]preparedEntity, 0, len(entities))
	for _, e := range entities {
		name := strings.TrimSpace(e.Name)
		if name == "" || !metacodec.ValidEntityKind(e.Kind) {
			continue
		}
		normName := strings.ToLower(name)
		role := strings.TrimSpace(e.Role)
		character := strings.TrimSpace(e.Character)
		dk := dedupKey{
			kind:      e.Kind,
			normName:  normName,
			role:      role,
			sortOrder: e.SortOrder,
		}
		if _, dup := seen[dk]; dup {
			continue
		}
		seen[dk] = struct{}{}
		out = append(out, preparedEntity{
			kind:      e.Kind,
			name:      name,
			normName:  normName,
			role:      role,
			character: character,
			sortOrder: e.SortOrder,
		})
	}
	slices.SortFunc(out, func(a, b preparedEntity) int {
		if a.kind != b.kind {
			return strings.Compare(a.kind, b.kind)
		}
		if a.normName != b.normName {
			return strings.Compare(a.normName, b.normName)
		}
		if a.role != b.role {
			return strings.Compare(a.role, b.role)
		}
		switch {
		case a.sortOrder < b.sortOrder:
			return -1
		case a.sortOrder > b.sortOrder:
			return 1
		default:
			return 0
		}
	})
	return out
}

func syncItemEntitiesTx(ctx context.Context, tx pgx.Tx, itemID int64, entities []metacodec.EntityRef) error {
	if _, err := tx.Exec(ctx, `DELETE FROM item_entities WHERE item_id = $1`, itemID); err != nil {
		return fmt.Errorf("metadata: clear item_entities %d: %w", itemID, err)
	}
	sorted := prepareEntitiesForSync(entities)
	if len(sorted) == 0 {
		return nil
	}

	entityIDs := make(map[entityLookupKey]int64, len(sorted))
	for _, e := range sorted {
		lk := entityLookupKey{kind: e.kind, normName: e.normName}
		entityID, exists := entityIDs[lk]
		if !exists {
			if err := tx.QueryRow(ctx, `
				INSERT INTO entities (kind, name, norm_name)
				VALUES ($1, $2, $3)
				ON CONFLICT (kind, norm_name) DO UPDATE SET name = EXCLUDED.name
				RETURNING id
			`, e.kind, e.name, e.normName).Scan(&entityID); err != nil {
				return fmt.Errorf("metadata: upsert entity (%s, %q): %w", e.kind, e.name, err)
			}
			entityIDs[lk] = entityID
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO item_entities (item_id, entity_id, role, character_name, sort_order)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (item_id, entity_id, role, sort_order) DO UPDATE
			SET character_name = EXCLUDED.character_name
		`, itemID, entityID, e.role, e.character, e.sortOrder); err != nil {
			return fmt.Errorf("metadata: insert item_entity %d->%d: %w", itemID, entityID, err)
		}
	}
	return nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanStoredMetadataRow(row rowScanner) (StoredMetadata, error) {
	var (
		stored          StoredMetadata
		formatVersion   int
		releaseYear     *int16
		premiereDate    *time.Time
		parentalRating  *int16
		communityRating *float32
		itemUpdatedAt   time.Time
		metaUpdatedAt   *time.Time
		studios         []string
		genres          []string
		tags            []string
		extRaw          []byte
		ratingsRaw      []byte
		artworkRaw      []byte
		extraRaw        []byte
		lockedFields    []string
	)

	err := row.Scan(
		&stored.ItemID,
		&stored.LibraryID,
		&stored.Canonical.Kind,
		&stored.Canonical.CanonicalKey,
		&stored.Canonical.Title,
		&stored.Canonical.SortTitle,
		&stored.Canonical.OriginalTitle,
		&releaseYear,
		&premiereDate,
		&parentalRating,
		&communityRating,
		&itemUpdatedAt,
		&formatVersion,
		&stored.Canonical.Overview,
		&stored.Canonical.Tagline,
		&studios,
		&genres,
		&tags,
		&extRaw,
		&ratingsRaw,
		&artworkRaw,
		&extraRaw,
		&lockedFields,
		&metaUpdatedAt,
	)
	if err != nil {
		return StoredMetadata{}, err
	}

	stored.Canonical.Format = metacodec.FormatTag
	if formatVersion <= 0 {
		formatVersion = metacodec.FormatVersion
	}
	stored.Canonical.Version = formatVersion

	if releaseYear != nil {
		stored.Canonical.ReleaseYear = int(*releaseYear)
	}
	if premiereDate != nil {
		stored.Canonical.PremiereDate = premiereDate.UTC().Format("2006-01-02")
	}
	if communityRating != nil {
		stored.Canonical.CommunityRating = float64(*communityRating)
	}
	if len(studios) > 0 {
		stored.Canonical.Studios = studios
	}
	if len(genres) > 0 {
		stored.Canonical.Genres = genres
	}
	if len(tags) > 0 {
		stored.Canonical.Tags = tags
	}
	if len(extRaw) > 0 {
		var m map[string]string
		if err := json.Unmarshal(extRaw, &m); err != nil {
			return StoredMetadata{}, fmt.Errorf("unmarshal external_ids: %w", err)
		}
		if len(m) > 0 {
			stored.Canonical.ExternalIDs = m
		}
	}
	if len(ratingsRaw) > 0 {
		var m map[string]float64
		if err := json.Unmarshal(ratingsRaw, &m); err != nil {
			return StoredMetadata{}, fmt.Errorf("unmarshal ratings: %w", err)
		}
		if len(m) > 0 {
			stored.Canonical.Ratings = m
		}
	}
	if len(artworkRaw) > 0 {
		var m map[string]string
		if err := json.Unmarshal(artworkRaw, &m); err != nil {
			return StoredMetadata{}, fmt.Errorf("unmarshal artwork: %w", err)
		}
		if len(m) > 0 {
			stored.Canonical.Artwork = m
		}
	}
	if len(extraRaw) > 0 {
		var m map[string]any
		if err := json.Unmarshal(extraRaw, &m); err != nil {
			return StoredMetadata{}, fmt.Errorf("unmarshal extra: %w", err)
		}
		if label, ok := m[extraParentalRatingLabelKey].(string); ok {
			stored.Canonical.ParentalRating = label
			delete(m, extraParentalRatingLabelKey)
		}
		if len(m) > 0 {
			stored.Canonical.Extra = m
		}
	}
	if stored.Canonical.ParentalRating == "" && parentalRating != nil {
		stored.Canonical.ParentalRating = strconv.Itoa(int(*parentalRating))
	}

	stored.LockedFields = normalizeLockedFields(lockedFields)
	if metaUpdatedAt != nil {
		stored.UpdatedAt = metaUpdatedAt.UTC()
	} else {
		stored.UpdatedAt = itemUpdatedAt.UTC()
	}
	return stored, nil
}

func prepareCanonicalDoc(doc metacodec.CanonicalMetadata) (metacodec.CanonicalMetadata, error) {
	out := doc.Clone()
	if out.Format == "" {
		out.Format = metacodec.FormatTag
	}
	if out.Version == 0 {
		out.Version = metacodec.FormatVersion
	}
	if err := out.Validate(); err != nil {
		return metacodec.CanonicalMetadata{}, err
	}
	return out, nil
}

func normalizeFieldName(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	switch s {
	case "canonicalkey":
		return "canonical_key"
	case "sorttitle":
		return "sort_title"
	case "originaltitle":
		return "original_title"
	case "releaseyear", "year":
		return "release_year"
	case "premieredate", "premiered":
		return "premiere_date"
	case "parentalrating", "mpaa":
		return "parental_rating"
	case "communityrating":
		return "community_rating"
	case "externalids":
		return "external_ids"
	default:
		return s
	}
}

func normalizeLockedFields(fields []string) []string {
	if len(fields) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(fields))
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		norm := normalizeFieldName(f)
		if norm == "" {
			continue
		}
		if _, exists := seen[norm]; exists {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func nonNilStringSlice(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func marshalJSONObject(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	if string(raw) == "null" {
		return []byte("{}"), nil
	}
	return raw, nil
}

func parsePremiereDate(raw string) *time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	if len(s) >= 10 {
		if t, err := time.Parse("2006-01-02", s[:10]); err == nil {
			u := t.UTC()
			return &u
		}
	}
	return nil
}

func parseParentalRatingScore(raw string) *int16 {
	s := strings.ToUpper(strings.TrimSpace(raw))
	if s == "" {
		return nil
	}
	for _, prefix := range []string{"RATED ", "USA-", "US-", "US:"} {
		s = strings.TrimPrefix(s, prefix)
	}
	s = strings.TrimSpace(s)

	numCandidate := strings.TrimSuffix(s, "+")
	if n, err := strconv.Atoi(numCandidate); err == nil && n >= 0 && n <= 100 {
		v := int16(n)
		return &v
	}

	var score int16
	switch s {
	case "G", "TV-G", "TV-Y", "ALL", "U", "APPROVED", "PASSED":
		score = 0
	case "TV-Y7", "TV-Y7-FV":
		score = 7
	case "PG", "TV-PG":
		score = 10
	case "PG-13", "PG13":
		score = 13
	case "TV-14":
		score = 14
	case "R":
		score = 17
	case "NC-17", "NC17", "TV-MA", "X", "XXX":
		score = 18
	default:
		return nil
	}
	return &score
}
