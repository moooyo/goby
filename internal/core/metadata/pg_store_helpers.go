package metadata

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/platform/pg"
)

type pgBatchSender interface {
	SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults
}

func queueMetadataRelationsBatch(batch *pgx.Batch, itemIDs []int64) {
	batch.Queue(`
		SELECT item_id, provider, ext_id
		FROM catalog_item_external_ids
		WHERE item_id = ANY($1::bigint[])
		ORDER BY item_id ASC, provider ASC
	`, itemIDs)
	batch.Queue(`
		SELECT
			ie.item_id,
			e.kind,
			e.name,
			ie.role,
			ie.character_name,
			ie.sort_order
		FROM item_entities ie
		JOIN entities e ON e.id = ie.entity_id
		WHERE ie.item_id = ANY($1::bigint[])
		ORDER BY ie.item_id ASC, ie.sort_order ASC, e.id ASC
	`, itemIDs)
	batch.Queue(`
		SELECT item_id, scheme, group_num, item_num
		FROM catalog_orderings
		WHERE item_id = ANY($1::bigint[])
		ORDER BY item_id ASC, scheme ASC
	`, itemIDs)
}

func readMetadataRelationsBatch(br pgx.BatchResults, items []StoredMetadata) error {
	if len(items) == 0 {
		return nil
	}
	idxByID := make(map[int64]int, len(items))
	for i := range items {
		idxByID[items[i].ItemID] = i
	}

	extRows, err := br.Query()
	if err != nil {
		return fmt.Errorf("metadata: load catalog_item_external_ids: %w", err)
	}
	for extRows.Next() {
		var (
			itemID   int64
			provider string
			extID    string
		)
		if err := extRows.Scan(&itemID, &provider, &extID); err != nil {
			extRows.Close()
			return fmt.Errorf("metadata: scan catalog_item_external_id: %w", err)
		}
		if provider == "" || extID == "" {
			continue
		}
		if idx, ok := idxByID[itemID]; ok {
			if items[idx].Canonical.ExternalIDs == nil {
				items[idx].Canonical.ExternalIDs = make(map[string]string, 4)
			}
			items[idx].Canonical.ExternalIDs[provider] = extID
		}
	}
	extRows.Close()
	if err := extRows.Err(); err != nil {
		return fmt.Errorf("metadata: iterate catalog_item_external_ids: %w", err)
	}

	entRows, err := br.Query()
	if err != nil {
		return fmt.Errorf("metadata: load item_entities: %w", err)
	}
	for entRows.Next() {
		var (
			itemID int64
			ref    metacodec.EntityRef
		)
		if err := entRows.Scan(&itemID, &ref.Kind, &ref.Name, &ref.Role, &ref.Character, &ref.SortOrder); err != nil {
			entRows.Close()
			return fmt.Errorf("metadata: scan item_entity: %w", err)
		}
		if idx, ok := idxByID[itemID]; ok {
			items[idx].Canonical.Entities = append(items[idx].Canonical.Entities, ref)
		}
	}
	entRows.Close()
	if err := entRows.Err(); err != nil {
		return fmt.Errorf("metadata: iterate item_entities: %w", err)
	}

	ordRows, err := br.Query()
	if err != nil {
		return fmt.Errorf("metadata: load catalog_orderings: %w", err)
	}
	for ordRows.Next() {
		var (
			itemID int64
			ord    metacodec.Ordering
		)
		if err := ordRows.Scan(&itemID, &ord.Scheme, &ord.GroupNum, &ord.ItemNum); err != nil {
			ordRows.Close()
			return fmt.Errorf("metadata: scan catalog_ordering: %w", err)
		}
		if idx, ok := idxByID[itemID]; ok {
			items[idx].Canonical.Orderings = append(items[idx].Canonical.Orderings, ord)
		}
	}
	ordRows.Close()
	if err := ordRows.Err(); err != nil {
		return fmt.Errorf("metadata: iterate catalog_orderings: %w", err)
	}
	return nil
}

func hydrateMetadataRelations(ctx context.Context, sender pgBatchSender, items []StoredMetadata, itemIDs []int64) error {
	if len(items) == 0 || len(itemIDs) == 0 {
		return nil
	}
	batch := &pgx.Batch{}
	queueMetadataRelationsBatch(batch, itemIDs)
	br := sender.SendBatch(ctx, batch)
	defer func() { _ = br.Close() }()
	return readMetadataRelationsBatch(br, items)
}

// projectTaxonomyColumns normalizes canonical taxonomy slices into the indexed
// catalog_items.(studio_names, genres, tags) array columns in one place so zero-join
// RBAC and browse filters never drift from canonical metadata.
func projectTaxonomyColumns(doc *metacodec.CanonicalMetadata) (studios, genres, tags []string) {
	studios = nonNilStringSlice(doc.Studios)
	genres = pg.NormalizeLowerTags(doc.Genres)
	tags = pg.NormalizeLowerTags(doc.Tags)
	if len(genres) > 0 {
		doc.Genres = genres
	} else {
		doc.Genres = nil
	}
	if len(tags) > 0 {
		doc.Tags = tags
	} else {
		doc.Tags = nil
	}
	return studios, genres, tags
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

type entityRename struct {
	id   int64
	name string
}

// shouldRenameEntity reports whether an existing shared entity display name
// genuinely changed. Mere casing disagreements (e.g. "Sci-Fi" vs "sci-fi" or
// "McGregor" vs "Mcgregor") preserve the existing canonical display name so
// concurrent metadata syncs never flip-flop shared rows or trigger deadlocks.
func shouldRenameEntity(existingName, incomingName string) bool {
	if existingName == incomingName {
		return false
	}
	return !strings.EqualFold(existingName, incomingName)
}

// sortEntityRenames orders entity renames deterministically by entity ID ASC
// and deduplicates repeated IDs so concurrent transactions lock entities in
// identical global order.
func sortEntityRenames(renames []entityRename) ([]int64, []string) {
	if len(renames) == 0 {
		return nil, nil
	}
	sorted := slices.Clone(renames)
	slices.SortFunc(sorted, func(a, b entityRename) int {
		return cmp.Compare(a.id, b.id)
	})
	ids := make([]int64, 0, len(sorted))
	names := make([]string, 0, len(sorted))
	for _, r := range sorted {
		if r.id <= 0 {
			continue
		}
		if n := len(ids); n > 0 && ids[n-1] == r.id {
			names[n-1] = r.name
			continue
		}
		ids = append(ids, r.id)
		names = append(names, r.name)
	}
	return ids, names
}

const updateRenamedEntitiesOrderedSQL = `
	WITH ordered AS MATERIALIZED (
		SELECT id, name
		FROM unnest($1::bigint[], $2::text[]) AS t(id, name)
		ORDER BY id ASC
	),
	locked AS MATERIALIZED (
		SELECT e.id
		FROM entities e
		JOIN ordered o ON o.id = e.id
		ORDER BY e.id ASC
		FOR UPDATE OF e
	)
	UPDATE entities e
	SET name = o.name
	FROM ordered o
	JOIN locked l ON l.id = o.id
	WHERE e.id = o.id
	  AND e.name IS DISTINCT FROM o.name
	RETURNING e.id`

func syncItemEntitiesTx(ctx context.Context, tx pgx.Tx, itemID int64, entities []metacodec.EntityRef, allowCaseRename bool) ([]int64, error) {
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

	// Read existing matching entities lock-free first so unchanged shared entities
	// (common genres/actors/studios) never take FOR UPDATE locks or generate WAL.
	prevRows, err := tx.Query(ctx, `
		SELECT e.id, e.kind, e.norm_name, e.name
		FROM entities e
		JOIN unnest($1::text[], $2::text[]) AS u(kind, norm_name)
		  ON e.kind = u.kind AND e.norm_name = u.norm_name`,
		uKinds, uNormNames,
	)
	if err != nil {
		return nil, fmt.Errorf("metadata: lookup existing entities for item %d: %w", itemID, err)
	}
	entityIDs := make(map[entityLookupKey]int64, len(uKinds))
	prevNames := make(map[entityLookupKey]string, len(uKinds))
	for prevRows.Next() {
		var (
			id       int64
			k, nn, n string
		)
		if err := prevRows.Scan(&id, &k, &nn, &n); err != nil {
			prevRows.Close()
			return nil, fmt.Errorf("metadata: scan existing entity: %w", err)
		}
		lk := entityLookupKey{kind: k, normName: nn}
		entityIDs[lk] = id
		prevNames[lk] = n
	}
	prevRows.Close()
	if err := prevRows.Err(); err != nil {
		return nil, fmt.Errorf("metadata: iterate existing entities: %w", err)
	}

	var (
		insKinds, insNames, insNormNames []string
		renames                          []entityRename
		renamedEntityIDs                 []int64
	)
	for i := range uKinds {
		lk := entityLookupKey{kind: uKinds[i], normName: uNormNames[i]}
		id, exists := entityIDs[lk]
		if !exists {
			insKinds = append(insKinds, uKinds[i])
			insNames = append(insNames, uNames[i])
			insNormNames = append(insNormNames, uNormNames[i])
		} else if (allowCaseRename && prevNames[lk] != uNames[i]) || shouldRenameEntity(prevNames[lk], uNames[i]) {
			renames = append(renames, entityRename{id: id, name: uNames[i]})
		}
	}

	if len(insKinds) > 0 {
		if _, err := tx.Exec(ctx, `
			INSERT INTO entities (kind, name, norm_name)
			SELECT k, n, nn
			FROM unnest($1::text[], $2::text[], $3::text[]) AS u(k, n, nn)
			ON CONFLICT (kind, norm_name) DO NOTHING`,
			insKinds, insNames, insNormNames,
		); err != nil {
			return nil, fmt.Errorf("metadata: insert missing entities for item %d: %w", itemID, err)
		}
		insRows, err := tx.Query(ctx, `
			SELECT e.id, e.kind, e.norm_name, e.name
			FROM entities e
			JOIN unnest($1::text[], $2::text[]) AS u(kind, norm_name)
			  ON e.kind = u.kind AND e.norm_name = u.norm_name`,
			insKinds, insNormNames,
		)
		if err != nil {
			return nil, fmt.Errorf("metadata: resolve inserted entities for item %d: %w", itemID, err)
		}
		for insRows.Next() {
			var (
				id       int64
				k, nn, n string
			)
			if err := insRows.Scan(&id, &k, &nn, &n); err != nil {
				insRows.Close()
				return nil, fmt.Errorf("metadata: scan inserted entity: %w", err)
			}
			lk := entityLookupKey{kind: k, normName: nn}
			entityIDs[lk] = id
			if idx := uniqueIdx[lk]; (allowCaseRename && n != uNames[idx]) || shouldRenameEntity(n, uNames[idx]) {
				renames = append(renames, entityRename{id: id, name: uNames[idx]})
			}
		}
		insRows.Close()
		if err := insRows.Err(); err != nil {
			return nil, fmt.Errorf("metadata: iterate inserted entities: %w", err)
		}
	}

	if updIDs, updNames := sortEntityRenames(renames); len(updIDs) > 0 {
		renRows, err := tx.Query(ctx, updateRenamedEntitiesOrderedSQL, updIDs, updNames)
		if err != nil {
			return nil, fmt.Errorf("metadata: update renamed entities for item %d: %w", itemID, err)
		}
		for renRows.Next() {
			var id int64
			if err := renRows.Scan(&id); err != nil {
				renRows.Close()
				return nil, fmt.Errorf("metadata: scan renamed entity: %w", err)
			}
			renamedEntityIDs = append(renamedEntityIDs, id)
		}
		renRows.Close()
		if err := renRows.Err(); err != nil {
			return nil, fmt.Errorf("metadata: iterate renamed entities: %w", err)
		}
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

	// Return peer item IDs to touch AFTER tx.Commit so this item-locked transaction
	// never locks or updates arbitrary cross-library catalog_items rows.
	if len(renamedEntityIDs) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT ie.item_id
		FROM item_entities ie
		WHERE ie.entity_id = ANY($1::bigint[]) AND ie.item_id <> $2
		ORDER BY ie.item_id ASC`, renamedEntityIDs, itemID)
	if err != nil {
		return nil, fmt.Errorf("metadata: load items referencing renamed entities: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (int64, error) {
		var id int64
		err := row.Scan(&id)
		return id, err
	})
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanStoredMetadataRow(row rowScanner) (StoredMetadata, error) {
	var (
		stored          StoredMetadata
		releaseYear     *int16
		premiereDate    *time.Time
		parentalRating  *int16
		communityRating *float32
		itemUpdatedAt   time.Time
		metaUpdatedAt   *time.Time
		studios         []string
		genres          []string
		tags            []string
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
		&stored.Canonical.Overview,
		&stored.Canonical.Tagline,
		&studios,
		&genres,
		&tags,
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
	stored.Canonical.Version = metacodec.FormatVersion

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
		delete(m, extraSidecarArtworkStampsKey)
		delete(m, extraAutoArtworkSlotsKey)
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
