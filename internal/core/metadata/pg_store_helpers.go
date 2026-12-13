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

func syncItemEntitiesTx(ctx context.Context, tx pgx.Tx, itemID int64, entities []metacodec.EntityRef) ([]int64, error) {
	if _, err := tx.Exec(ctx, `DELETE FROM item_entities WHERE item_id = $1`, itemID); err != nil {
		return nil, fmt.Errorf("metadata: clear item_entities %d: %w", itemID, err)
	}
	sorted := prepareEntitiesForSync(entities)
	if len(sorted) == 0 {
		return nil, nil
	}

	// Collect unique (kind, norm_name) pairs in deterministic sorted order to
	// avoid row-lock deadlocks across concurrent metadata writes.
	uniqueIdx := make(map[entityLookupKey]int, len(sorted))
	uKinds := make([]string, 0, len(sorted))
	uNames := make([]string, 0, len(sorted))
	uNormNames := make([]string, 0, len(sorted))
	for _, e := range sorted {
		lk := entityLookupKey{kind: e.kind, normName: e.normName}
		if _, dup := uniqueIdx[lk]; dup {
			continue
		}
		uniqueIdx[lk] = len(uKinds)
		uKinds = append(uKinds, e.kind)
		uNames = append(uNames, e.name)
		uNormNames = append(uNormNames, e.normName)
	}

	// Lock any existing matching entities in deterministic (kind, norm_name) order
	// and record their prior display names so we detect entity renames.
	prevRows, err := tx.Query(ctx, `
		SELECT e.kind, e.norm_name, e.name
		FROM entities e
		JOIN unnest($1::text[], $2::text[]) AS u(kind, norm_name)
		  ON e.kind = u.kind AND e.norm_name = u.norm_name
		ORDER BY e.kind ASC, e.norm_name ASC
		FOR UPDATE`,
		uKinds, uNormNames,
	)
	if err != nil {
		return nil, fmt.Errorf("metadata: lock existing entities for item %d: %w", itemID, err)
	}
	prevNames := make(map[entityLookupKey]string, len(uKinds))
	for prevRows.Next() {
		var k, nn, n string
		if err := prevRows.Scan(&k, &nn, &n); err != nil {
			prevRows.Close()
			return nil, fmt.Errorf("metadata: scan existing entity: %w", err)
		}
		prevNames[entityLookupKey{kind: k, normName: nn}] = n
	}
	prevRows.Close()
	if err := prevRows.Err(); err != nil {
		return nil, fmt.Errorf("metadata: iterate existing entities: %w", err)
	}

	// Bulk UNNEST upsert entities in one round-trip.
	upRows, err := tx.Query(ctx, `
		INSERT INTO entities (kind, name, norm_name)
		SELECT k, n, nn
		FROM unnest($1::text[], $2::text[], $3::text[]) AS u(k, n, nn)
		ON CONFLICT (kind, norm_name) DO UPDATE SET name = EXCLUDED.name
		RETURNING id, kind, norm_name, name`,
		uKinds, uNames, uNormNames,
	)
	if err != nil {
		return nil, fmt.Errorf("metadata: bulk upsert entities for item %d: %w", itemID, err)
	}
	entityIDs := make(map[entityLookupKey]int64, len(uKinds))
	var renamedEntityIDs []int64
	for upRows.Next() {
		var (
			id       int64
			k, nn, n string
		)
		if err := upRows.Scan(&id, &k, &nn, &n); err != nil {
			upRows.Close()
			return nil, fmt.Errorf("metadata: scan upserted entity: %w", err)
		}
		lk := entityLookupKey{kind: k, normName: nn}
		entityIDs[lk] = id
		if oldName, existed := prevNames[lk]; existed && oldName != n {
			renamedEntityIDs = append(renamedEntityIDs, id)
		}
	}
	upRows.Close()
	if err := upRows.Err(); err != nil {
		return nil, fmt.Errorf("metadata: iterate upserted entities: %w", err)
	}

	// Bulk UNNEST insert item_entities in one round-trip.
	ieEntityIDs := make([]int64, len(sorted))
	ieRoles := make([]string, len(sorted))
	ieChars := make([]string, len(sorted))
	ieSorts := make([]int, len(sorted))
	for i, e := range sorted {
		ieEntityIDs[i] = entityIDs[entityLookupKey{kind: e.kind, normName: e.normName}]
		ieRoles[i] = e.role
		ieChars[i] = e.character
		ieSorts[i] = e.sortOrder
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO item_entities (item_id, entity_id, role, character_name, sort_order)
		SELECT $1, eid, rl, ch, so
		FROM unnest($2::bigint[], $3::text[], $4::text[], $5::integer[]) AS u(eid, rl, ch, so)
		ON CONFLICT (item_id, entity_id, role, sort_order) DO UPDATE
		SET character_name = EXCLUDED.character_name`,
		itemID, ieEntityIDs, ieRoles, ieChars, ieSorts,
	); err != nil {
		return nil, fmt.Errorf("metadata: bulk insert item_entities for item %d: %w", itemID, err)
	}

	// If any existing entity's display name changed, collect all other catalog_items
	// referencing those entities so the caller's coalesced search_outbox row reindexes them.
	if len(renamedEntityIDs) == 0 {
		return nil, nil
	}
	refRows, err := tx.Query(ctx, `
		SELECT DISTINCT item_id
		FROM item_entities
		WHERE entity_id = ANY($1::bigint[])
		  AND item_id <> $2
		ORDER BY item_id ASC`,
		renamedEntityIDs, itemID,
	)
	if err != nil {
		return nil, fmt.Errorf("metadata: load items referencing renamed entities: %w", err)
	}
	defer refRows.Close()
	var affected []int64
	for refRows.Next() {
		var id int64
		if err := refRows.Scan(&id); err != nil {
			return nil, fmt.Errorf("metadata: scan renamed-entity item_id: %w", err)
		}
		if id > 0 {
			affected = append(affected, id)
		}
	}
	if err := refRows.Err(); err != nil {
		return nil, fmt.Errorf("metadata: iterate renamed-entity item_ids: %w", err)
	}
	return affected, nil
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
