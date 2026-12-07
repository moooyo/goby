package library

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/artwork"
)

// A manifest is computed from the same policy snapshot as its selected member
// images. It never contains paths, user secrets, or another subject's members.
// Changing membership, source precedence, bytes, or source version changes Tag.
const collageManifestVersion = "collage-v1-512-center-cover"

type collageMember struct {
	ItemID   string
	Source   string
	Tag      string
	Revision string
}

type collageManifest struct {
	Version string
	Kind    string
	ID      string
	Members []collageMember
	Tag     string    `json:"-"`
	Changed time.Time `json:"-"`
}

// Members retain the exact source selected in the authorized manifest snapshot.
// Filesystem admission and physical source checks start only after its commit.
type preparedCollageMember struct {
	member   collageMember
	image    Image
	data     []byte
	sidecar  storedImage
	embedded embeddedArtworkContent
}

func (manifest *collageManifest) image() Image {
	return Image{ImageType: "Primary", MIMEType: "image/png", Width: 512, Height: 512,
		Tag: manifest.Tag, Source: "generated", SourceRevision: manifest.Tag, ModifiedAt: manifest.Changed}
}

func hasPrimaryImage(images []Image) bool {
	for _, image := range images {
		if image.ImageType == "Primary" && image.ImageIndex == 0 {
			return true
		}
	}
	return false
}

// Image selection remains in SQL so an arbitrarily long prefix of items with
// no artwork cannot starve later usable members. Managed Primary ownership,
// including a deletion tombstone, suppresses every automatic member source.
const collageMemberImageSQL = ` JOIN LATERAL (
	SELECT source,source_hash,version,modified_at FROM (
		SELECT 0 AS priority,'managed' AS source,im.source_hash,
			jsonb_build_array(state.revision,im.modified_at,im.source_hash)::text AS version,im.modified_at
		FROM artwork_state state JOIN artwork_images im ON im.state_id=state.id
		WHERE state.item_id=i.id AND 'Primary'=ANY(state.managed_types) AND im.image_type='Primary' AND im.image_index=0
		UNION ALL
		SELECT 1,'provider',im.source_hash,jsonb_build_array(im.provider,im.provider_id,im.image_id,im.source_hash,im.mime_type,im.width,im.height,im.fetched_at)::text,im.fetched_at
		FROM item_provider_images im WHERE im.item_id=i.id AND im.image_type='Primary' AND im.image_index=0
		AND NOT EXISTS (SELECT 1 FROM artwork_state state WHERE state.item_id=i.id AND 'Primary'=ANY(state.managed_types))
		UNION ALL
		SELECT 2,'sidecar',im.source_hash,jsonb_build_array(to_jsonb(im),r.binding_revision,r.storage_binding)::text,im.modified_at
		FROM item_images im JOIN library_roots r ON r.id=im.root_id AND r.id=i.root_id AND r.library_id=i.library_id
		WHERE im.item_id=i.id AND im.image_type='Primary' AND im.image_index=0
		AND NOT EXISTS (SELECT 1 FROM artwork_state state WHERE state.item_id=i.id AND 'Primary'=ANY(state.managed_types))
		UNION ALL
		SELECT 3,'embedded',e.source_hash,jsonb_build_array(e.source_revision,e.extraction_version,e.stream_index,e.picture_type,e.source_hash,e.mime_type,e.width,e.height,e.inspected_at)::text,e.inspected_at
		FROM item_embedded_artwork e WHERE e.item_id=i.id AND ` + embeddedArtworkCurrentSQL + `
		AND NOT EXISTS (SELECT 1 FROM artwork_state state WHERE state.item_id=i.id AND 'Primary'=ANY(state.managed_types))
	) choices ORDER BY priority LIMIT 1
) selected ON true `

func readCollageManifest(ctx context.Context, tx pgx.Tx, access libraryAccess, target ArtworkTarget) (*collageManifest, error) {
	stored, err := target.stored()
	if err != nil {
		return nil, err
	}
	manifest := &collageManifest{Version: collageManifestVersion, Kind: stored.Kind, ID: stored.ID, Members: []collageMember{}}
	cacheCollage := access.hasShareablePolicySQL()
	var filter string
	var argument any
	var sidecarOnly bool
	if target.ItemID != "" {
		var libraryID string
		var automatic, managedPrimary bool
		var hasArtworkState, hasProviderImages, hasEmbeddedArtwork bool
		err := txQueryRowCached(ctx, tx, cacheCollage, `SELECT i.library_id, i.updated_at,
			(EXISTS (SELECT 1 FROM item_provider_images WHERE item_id=i.id AND image_type='Primary' AND image_index=0)
			 OR EXISTS (SELECT 1 FROM item_images im JOIN library_roots r ON r.id=im.root_id AND r.id=i.root_id AND r.library_id=i.library_id
				WHERE im.item_id=i.id AND im.image_type='Primary' AND im.image_index=0)),
			EXISTS (SELECT 1 FROM artwork_state state WHERE state.item_id=i.id AND 'Primary'=ANY(state.managed_types)),
			EXISTS (SELECT 1 FROM artwork_state WHERE item_id IS NOT NULL LIMIT 1),
			EXISTS (SELECT 1 FROM item_provider_images WHERE image_type='Primary' AND image_index=0 LIMIT 1),
			EXISTS (SELECT 1 FROM item_embedded_artwork WHERE status='ready' LIMIT 1)
			FROM items i WHERE i.id=$1 AND i.type='CollectionFolder' AND `+access.directSQL("i"),
			target.ItemID).Scan(&libraryID, &manifest.Changed, &automatic, &managedPrimary,
			&hasArtworkState, &hasProviderImages, &hasEmbeddedArtwork)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if automatic || managedPrimary {
			return nil, nil
		}
		filter, argument = "i.library_id=$1", libraryID
		sidecarOnly = !hasArtworkState && !hasProviderImages && !hasEmbeddedArtwork
	} else {
		var kind string
		if err := txQueryRowCached(ctx, tx, true, `SELECT kind FROM catalog_entities WHERE id=$1`, target.EntityID).Scan(&kind); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, nil
			}
			return nil, err
		}
		if kind != "Genre" {
			return nil, nil
		}
		if err := visibleEntityForState(ctx, tx, access, target.EntityID, false); err != nil {
			if errors.Is(err, ErrNotFound) {
				return nil, nil
			}
			return nil, err
		}
		set, err := artwork.ReadManagedSet(ctx, tx, stored, false, false)
		if err != nil {
			return nil, err
		}
		if set.Manages("Primary") {
			return nil, nil
		}
		filter, argument = "EXISTS (SELECT 1 FROM item_entities association WHERE association.item_id=i.id AND association.entity_id=$1)", target.EntityID
	}
	const collagePrefixLimit = 64
	scanMembers := func(mode string, limit int) (int, error) {
		manifest.Members = manifest.Members[:0]
		manifest.Changed = time.Time{}
		limitClause := ""
		if limit > 0 {
			limitClause = fmt.Sprintf(` LIMIT %d`, limit)
		}
		var querySQL string
		switch mode {
		case "library-index-prefix-sidecar":
			// Fast path for sidecar-only libraries: walk items_library_sort_idx
			// for 64 rows and probe item_images_pkey per item (avoiding a full
			// item_images Seq Scan).
			querySQL = `WITH prefix_items AS MATERIALIZED (
				SELECT i.id, i.root_id, i.library_id, i.updated_at, lower(i.sort_name) COLLATE "C" AS norm_sort_name
				FROM items i
				WHERE i.library_id=$1 AND i.type<>'CollectionFolder' AND ` + access.ordinarySQL("i") + `
				ORDER BY lower(i.sort_name) COLLATE "C", i.id COLLATE "C"` + limitClause + `
			), eligible AS (
				SELECT i.id, i.norm_sort_name AS sort_name, 'sidecar'::text AS source, im.source_hash,
					jsonb_build_array(i.updated_at, jsonb_build_array(to_jsonb(im), r.binding_revision, r.storage_binding)::text)::text AS version,
					im.modified_at
				FROM prefix_items i
				JOIN LATERAL (
					SELECT im.* FROM item_images im
					WHERE im.item_id=i.id AND im.root_id=i.root_id AND im.image_type='Primary' AND im.image_index=0
					LIMIT 1
				) im ON true
				JOIN library_roots r ON r.id=im.root_id AND r.library_id=i.library_id
			), representatives AS (
				SELECT DISTINCT ON (source_hash) * FROM eligible ORDER BY source_hash,sort_name,id COLLATE "C"
			) SELECT id,source,source_hash,version,modified_at,(SELECT count(*) FROM prefix_items) FROM representatives ORDER BY sort_name,id COLLATE "C" LIMIT 4`
		case "library-imaged-sidecar":
			// Fast path for sidecar-only TV/mixed libraries whose sort-order
			// prefix consists of image-less episodes/seasons: materialize the
			// root's Primary sidecar rows and probe items_pkey via LATERAL so
			// PostgreSQL neither walks image-less episodes nor Seq-Scans items.
			querySQL = `WITH root_images AS MATERIALIZED (
				SELECT im.item_id, im.root_id, r.library_id, im.source_hash, im.modified_at,
					jsonb_build_array(to_jsonb(im), r.binding_revision, r.storage_binding)::text AS img_version
				FROM library_roots r
				JOIN item_images im ON im.root_id=r.id AND im.image_type='Primary' AND im.image_index=0
				WHERE r.library_id=$1
			), eligible AS (
				SELECT i.id, i.norm_sort_name AS sort_name, 'sidecar'::text AS source, rim.source_hash,
					jsonb_build_array(i.updated_at, rim.img_version)::text AS version,
					rim.modified_at
				FROM root_images rim
				JOIN LATERAL (
					SELECT i.id, i.updated_at, lower(i.sort_name) COLLATE "C" AS norm_sort_name
					FROM items i
					WHERE i.id=rim.item_id AND i.root_id=rim.root_id AND i.library_id=rim.library_id
						AND i.type<>'CollectionFolder' AND ` + access.ordinarySQL("i") + `
					LIMIT 1
				) i ON true
				ORDER BY i.norm_sort_name COLLATE "C", i.id COLLATE "C"` + limitClause + `
			), representatives AS (
				SELECT DISTINCT ON (source_hash) * FROM eligible ORDER BY source_hash,sort_name,id COLLATE "C"
			) SELECT id,source,source_hash,version,modified_at,(SELECT count(*) FROM eligible) FROM representatives ORDER BY sort_name,id COLLATE "C" LIMIT 4`
		case "library-index-prefix":
			// Fast path: walk items_library_sort_idx for the first 64 visible items
			// and evaluate collageMemberImageSQL only on those 64 rows. Movie
			// libraries resolve all 4 distinct members in <1 ms without touching
			// the rest of the catalog.
			querySQL = `WITH prefix_items AS MATERIALIZED (
				SELECT i.*, lower(i.sort_name) COLLATE "C" AS norm_sort_name
				FROM items i
				WHERE i.library_id=$1 AND i.type<>'CollectionFolder' AND ` + access.ordinarySQL("i") + `
				ORDER BY lower(i.sort_name) COLLATE "C", i.id COLLATE "C"` + limitClause + `
			), eligible AS (
				SELECT i.id, i.norm_sort_name AS sort_name, selected.source, selected.source_hash,
					jsonb_build_array(i.updated_at,selected.version)::text AS version, selected.modified_at
				FROM prefix_items i ` + collageMemberImageSQL + `
			), representatives AS (
				SELECT DISTINCT ON (source_hash) * FROM eligible ORDER BY source_hash,sort_name,id COLLATE "C"
			) SELECT id,source,source_hash,version,modified_at,(SELECT count(*) FROM prefix_items) FROM representatives ORDER BY sort_name,id COLLATE "C" LIMIT 4`
		case "library-imaged":
			// Fallback for TV/mixed libraries whose sort-order prefix consists of
			// image-less episodes/seasons: drive directly from items that carry a
			// usable Primary image.
			querySQL = `WITH lib_roots AS MATERIALIZED (
				SELECT id FROM library_roots WHERE library_id=$1
			), imaged_ids AS (
				SELECT state.item_id FROM artwork_state state
				JOIN artwork_images im ON im.state_id=state.id
				WHERE state.item_id IS NOT NULL AND 'Primary'=ANY(state.managed_types)
					AND im.image_type='Primary' AND im.image_index=0
				UNION
				SELECT im.item_id FROM item_provider_images im
				WHERE im.image_type='Primary' AND im.image_index=0
					AND NOT EXISTS (SELECT 1 FROM artwork_state state WHERE state.item_id=im.item_id AND 'Primary'=ANY(state.managed_types))
				UNION
				SELECT im.item_id FROM item_images im
				JOIN items ii ON ii.id=im.item_id
				WHERE im.root_id IN (SELECT id FROM lib_roots)
					AND im.root_id=ii.root_id AND ii.library_id=$1
					AND im.image_type='Primary' AND im.image_index=0
					AND NOT EXISTS (SELECT 1 FROM artwork_state state WHERE state.item_id=im.item_id AND 'Primary'=ANY(state.managed_types))
				UNION
				SELECT e.item_id FROM item_embedded_artwork e
				JOIN items i ON i.id=e.item_id
				WHERE i.library_id=$1 AND ` + embeddedArtworkCurrentSQL + `
					AND NOT EXISTS (SELECT 1 FROM artwork_state state WHERE state.item_id=e.item_id AND 'Primary'=ANY(state.managed_types))
			), top_items AS MATERIALIZED (
				SELECT i.*, lower(i.sort_name) COLLATE "C" AS norm_sort_name
				FROM imaged_ids cand
				JOIN items i ON i.id=cand.item_id
				WHERE i.library_id=$1 AND i.type<>'CollectionFolder' AND ` + access.ordinarySQL("i") + `
				ORDER BY lower(i.sort_name) COLLATE "C", i.id COLLATE "C"` + limitClause + `
			), eligible AS (
				SELECT i.id, i.norm_sort_name AS sort_name, selected.source, selected.source_hash,
					jsonb_build_array(i.updated_at,selected.version)::text AS version, selected.modified_at
				FROM top_items i ` + collageMemberImageSQL + `
			), representatives AS (
				SELECT DISTINCT ON (source_hash) * FROM eligible ORDER BY source_hash,sort_name,id COLLATE "C"
			) SELECT id,source,source_hash,version,modified_at,(SELECT count(*) FROM eligible) FROM representatives ORDER BY sort_name,id COLLATE "C" LIMIT 4`
		default:
			eligibleSQL := `SELECT i.id,lower(i.sort_name) COLLATE "C" AS sort_name,selected.source,selected.source_hash,
				jsonb_build_array(i.updated_at,selected.version)::text AS version,selected.modified_at
				FROM items i ` + collageMemberImageSQL + ` WHERE ` + filter + ` AND i.type<>'CollectionFolder' AND ` + access.ordinarySQL("i")
			if limit > 0 {
				eligibleSQL += fmt.Sprintf(` ORDER BY lower(i.sort_name) COLLATE "C",i.id COLLATE "C" LIMIT %d`, limit)
			}
			querySQL = `WITH eligible AS (` + eligibleSQL + `), representatives AS (
				SELECT DISTINCT ON (source_hash) * FROM eligible ORDER BY source_hash,sort_name,id COLLATE "C"
			) SELECT id,source,source_hash,version,modified_at,(SELECT count(*) FROM eligible) FROM representatives ORDER BY sort_name,id COLLATE "C" LIMIT 4`
		}
		rows, err := txQueryCached(ctx, tx, cacheCollage, querySQL, argument)
		if err != nil {
			return 0, fmt.Errorf("select authorized collage members: %w", err)
		}
		defer rows.Close()
		eligibleCount := 0
		for rows.Next() {
			var member collageMember
			var version string
			var modified time.Time
			if err := rows.Scan(&member.ItemID, &member.Source, &member.Tag, &version, &modified, &eligibleCount); err != nil {
				return 0, err
			}
			digest := sha256.Sum256([]byte(version))
			member.Revision = hex.EncodeToString(digest[:])
			if modified.After(manifest.Changed) {
				manifest.Changed = modified
			}
			manifest.Members = append(manifest.Members, member)
		}
		return eligibleCount, rows.Err()
	}
	if target.ItemID != "" {
		prefixMode, imagedMode := "library-index-prefix", "library-imaged"
		if sidecarOnly {
			prefixMode, imagedMode = "library-index-prefix-sidecar", "library-imaged-sidecar"
		}
		prefixCount, err := scanMembers(prefixMode, collagePrefixLimit)
		if err != nil {
			return nil, err
		}
		if len(manifest.Members) < 4 && (prefixCount >= collagePrefixLimit || len(manifest.Members) == 0) {
			imagedCount, err := scanMembers(imagedMode, collagePrefixLimit)
			if err != nil {
				return nil, err
			}
			if len(manifest.Members) < 4 && imagedCount >= collagePrefixLimit {
				if _, err := scanMembers(imagedMode, 0); err != nil {
					return nil, err
				}
			}
		}
	} else {
		eligibleCount, err := scanMembers("entity", collagePrefixLimit)
		if err != nil {
			return nil, err
		}
		if len(manifest.Members) < 4 && eligibleCount >= collagePrefixLimit {
			if _, err := scanMembers("entity", 0); err != nil {
				return nil, err
			}
		}
	}
	encoded, err := json.Marshal(manifest)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(encoded)
	manifest.Tag = hex.EncodeToString(digest[:])
	return manifest, nil
}

// Genre pages share one policy snapshot and select members in one query. The
// final left join retains visible genres with no usable images, whose empty
// manifests still produce a stable placeholder and cache identity.
func readGenreCollageManifests(ctx context.Context, tx pgx.Tx, access libraryAccess, ids []int64) (map[int64]*collageManifest, error) {
	manifests := make(map[int64]*collageManifest, len(ids))
	if len(ids) == 0 {
		return manifests, nil
	}
	cacheCollage := access.hasShareablePolicySQL()
	scanGenreManifestRows := func(rows pgx.Rows, targetMap map[int64]*collageManifest) (bool, error) {
		defer rows.Close()
		watermarkTruncated := false
		for rows.Next() {
			var id int64
			var itemID, source, tag, version *string
			var modified *time.Time
			var truncated bool
			if err := rows.Scan(&id, &itemID, &source, &tag, &version, &modified, &truncated); err != nil {
				return false, err
			}
			if truncated {
				watermarkTruncated = true
			}
			manifest := targetMap[id]
			if manifest == nil {
				manifest = &collageManifest{Version: collageManifestVersion, Kind: "entity", ID: strconv.FormatInt(id, 10), Members: []collageMember{}}
				targetMap[id] = manifest
			}
			if itemID == nil {
				continue
			}
			digest := sha256.Sum256([]byte(*version))
			manifest.Members = append(manifest.Members, collageMember{
				ItemID: *itemID, Source: *source, Tag: *tag, Revision: hex.EncodeToString(digest[:]),
			})
			if modified.After(manifest.Changed) {
				manifest.Changed = *modified
			}
		}
		return watermarkTruncated, rows.Err()
	}
	// Single-query genre collage selection: check catalog-wide artwork source
	// flags inside the query so sidecar-only catalogs take the fast per-library
	// items_library_sort_idx prefix path (bounded by the global 128th-row
	// watermark across non-exhausted libraries), while mixed catalogs with
	// managed/provider/embedded artwork evaluate collageMemberImageSQL once per
	// distinct candidate item — both in a single SQL round-trip.
	const genrePrefixPerLibrary = 128
	singleQuerySQL := fmt.Sprintf(`WITH flags AS MATERIALIZED (
		SELECT NOT (
			EXISTS (SELECT 1 FROM artwork_state WHERE item_id IS NOT NULL LIMIT 1)
			OR EXISTS (SELECT 1 FROM item_provider_images WHERE image_type='Primary' AND image_index=0 LIMIT 1)
			OR EXISTS (SELECT 1 FROM item_embedded_artwork WHERE status='ready' LIMIT 1)
		) AS sidecar_only
	), targets AS MATERIALIZED (
		SELECT entity.id FROM catalog_entities entity WHERE entity.id=ANY($1::bigint[]) AND entity.kind='Genre'
		AND NOT EXISTS (SELECT 1 FROM artwork_state state WHERE state.entity_id=entity.id AND 'Primary'=ANY(state.managed_types))
		AND EXISTS (SELECT 1 FROM item_entities association JOIN items i ON i.id=association.item_id
			WHERE association.entity_id=entity.id AND i.type<>'CollectionFolder' AND `+access.ordinarySQL("i")+` AND `+validEntityAssociationSQL+`)
	), imaged_libs AS MATERIALIZED (
		SELECT DISTINCT r.library_id FROM library_roots r
		WHERE (SELECT sidecar_only FROM flags)
		AND ($2::boolean OR r.library_id=ANY($3::text[]))
		AND EXISTS (SELECT 1 FROM item_images im WHERE im.root_id=r.id AND im.image_type='Primary' AND im.image_index=0)
	), per_lib_prefix AS MATERIALIZED (
		SELECT p.id, p.root_id, p.library_id, p.updated_at, p.sort_name,
			row_number() OVER (PARTITION BY l.library_id ORDER BY p.sort_name, p.id COLLATE "C") AS lib_rn
		FROM imaged_libs l
		CROSS JOIN LATERAL (
			SELECT i.id, i.root_id, i.library_id, i.updated_at,
				lower(i.sort_name) COLLATE "C" AS sort_name
			FROM items i
			WHERE i.library_id=l.library_id AND i.type<>'CollectionFolder' AND `+access.ordinarySQL("i")+`
			ORDER BY lower(i.sort_name) COLLATE "C", i.id COLLATE "C"
			LIMIT %d
		) p
	), watermark AS MATERIALIZED (
		SELECT sort_name AS bound_sort, id AS bound_id
		FROM per_lib_prefix
		WHERE lib_rn=%d
		ORDER BY sort_name, id COLLATE "C"
		LIMIT 1
	), bounded_sidecars AS MATERIALIZED (
		SELECT p.id, p.root_id, p.library_id, p.updated_at, p.sort_name,
			im.source_hash, im.modified_at
		FROM per_lib_prefix p
		LEFT JOIN watermark w ON true
		JOIN LATERAL (
			SELECT im.source_hash, im.modified_at FROM item_images im
			WHERE im.item_id=p.id AND im.root_id=p.root_id AND im.image_type='Primary' AND im.image_index=0
			LIMIT 1
		) im ON true
		WHERE w.bound_sort IS NULL OR (p.sort_name, p.id COLLATE "C") <= (w.bound_sort, w.bound_id COLLATE "C")
	), sidecar_reps AS (
		SELECT DISTINCT ON (association.entity_id, s.source_hash)
			association.entity_id, s.id, s.root_id, s.library_id, s.updated_at, s.sort_name, s.source_hash, s.modified_at
		FROM bounded_sidecars s
		JOIN item_entities association ON association.item_id=s.id
		JOIN targets t ON t.id=association.entity_id
		ORDER BY association.entity_id, s.source_hash, s.sort_name, s.id COLLATE "C"
	), sidecar_ranked AS (
		SELECT *, row_number() OVER (PARTITION BY entity_id ORDER BY sort_name, id COLLATE "C") AS position
		FROM sidecar_reps
	), sidecar_winners AS MATERIALIZED (
		SELECT entity_id, id, root_id, library_id, updated_at, source_hash, modified_at, position
		FROM sidecar_ranked WHERE position<=4
	), full_pairs AS MATERIALIZED (
		SELECT DISTINCT target.id AS entity_id, association.item_id
		FROM targets target
		JOIN item_entities association ON association.entity_id=target.id
		WHERE NOT (SELECT sidecar_only FROM flags)
	), full_artwork AS MATERIALIZED (
		SELECT i.id, lower(i.sort_name) COLLATE "C" AS sort_name, selected.source, selected.source_hash,
			jsonb_build_array(i.updated_at, selected.version)::text AS version, selected.modified_at
		FROM (SELECT DISTINCT item_id FROM full_pairs) d
		JOIN items i ON i.id=d.item_id `+collageMemberImageSQL+`
		WHERE i.type<>'CollectionFolder' AND `+access.ordinarySQL("i")+`
	), full_reps AS (
		SELECT DISTINCT ON (tp.entity_id, a.source_hash)
			tp.entity_id, a.id, a.sort_name, a.source, a.source_hash, a.version, a.modified_at
		FROM full_pairs tp
		JOIN full_artwork a ON a.id=tp.item_id
		ORDER BY tp.entity_id, a.source_hash, a.sort_name, a.id COLLATE "C"
	), full_ranked AS (
		SELECT *, row_number() OVER (PARTITION BY entity_id ORDER BY sort_name, id COLLATE "C") AS position
		FROM full_reps
	)
	SELECT entity_id, item_id, source, source_hash, version, modified_at, truncated FROM (
		SELECT target.id AS entity_id, w.id AS item_id,
			CASE WHEN w.id IS NOT NULL THEN 'sidecar'::text END AS source,
			w.source_hash,
			CASE WHEN w.id IS NOT NULL THEN
				jsonb_build_array(w.updated_at, jsonb_build_array(to_jsonb(im), r.binding_revision, r.storage_binding)::text)::text
			END AS version,
			w.modified_at,
			EXISTS (SELECT 1 FROM watermark) AS truncated,
			w.position
		FROM targets target
		LEFT JOIN sidecar_winners w ON w.entity_id=target.id
		LEFT JOIN item_images im ON im.item_id=w.id AND im.root_id=w.root_id AND im.image_type='Primary' AND im.image_index=0
		LEFT JOIN library_roots r ON r.id=w.root_id AND r.library_id=w.library_id
		WHERE (SELECT sidecar_only FROM flags)
		UNION ALL
		SELECT target.id, member.id, member.source, member.source_hash, member.version, member.modified_at, false, member.position
		FROM targets target
		LEFT JOIN full_ranked member ON member.entity_id=target.id AND member.position<=4
		WHERE NOT (SELECT sidecar_only FROM flags)
	) combined
	ORDER BY entity_id, position`, genrePrefixPerLibrary, genrePrefixPerLibrary)
	rows, err := txQueryCached(ctx, tx, cacheCollage, singleQuerySQL, ids, access.all, access.folders)
	if err != nil {
		return nil, fmt.Errorf("select authorized genre collage members: %w", err)
	}
	truncated, err := scanGenreManifestRows(rows, manifests)
	if err != nil {
		return nil, err
	}
	if truncated {
		fallbackIDs := make([]int64, 0)
		for id, manifest := range manifests {
			if len(manifest.Members) < 4 {
				fallbackIDs = append(fallbackIDs, id)
			}
		}
		if len(fallbackIDs) != 0 {
			fallbackSQL := `WITH targets AS MATERIALIZED (
				SELECT entity.id FROM catalog_entities entity WHERE entity.id=ANY($1::bigint[]) AND entity.kind='Genre'
				AND NOT EXISTS (SELECT 1 FROM artwork_state state WHERE state.entity_id=entity.id AND 'Primary'=ANY(state.managed_types))
				AND EXISTS (SELECT 1 FROM item_entities association JOIN items i ON i.id=association.item_id
					WHERE association.entity_id=entity.id AND i.type<>'CollectionFolder' AND ` + access.ordinarySQL("i") + ` AND ` + validEntityAssociationSQL + `)
			), target_pairs AS MATERIALIZED (
				SELECT DISTINCT target.id AS entity_id, association.item_id
				FROM targets target
				JOIN item_entities association ON association.entity_id=target.id
			), item_sidecars AS MATERIALIZED (
				SELECT i.id, i.root_id, i.library_id, i.updated_at,
					lower(i.sort_name) COLLATE "C" AS sort_name,
					im.source_hash, im.modified_at
				FROM (SELECT DISTINCT item_id FROM target_pairs) d
				JOIN items i ON i.id=d.item_id
				JOIN item_images im ON im.item_id=i.id AND im.root_id=i.root_id AND im.image_type='Primary' AND im.image_index=0
				JOIN library_roots r ON r.id=im.root_id AND r.library_id=i.library_id
				WHERE i.type<>'CollectionFolder' AND ` + access.ordinarySQL("i") + `
			), representatives AS (
				SELECT DISTINCT ON (tp.entity_id, s.source_hash)
					tp.entity_id, s.id, s.root_id, s.library_id, s.updated_at, s.sort_name, s.source_hash, s.modified_at
				FROM target_pairs tp
				JOIN item_sidecars s ON s.id=tp.item_id
				ORDER BY tp.entity_id, s.source_hash, s.sort_name, s.id COLLATE "C"
			), ranked AS (
				SELECT *, row_number() OVER (PARTITION BY entity_id ORDER BY sort_name, id COLLATE "C") AS position
				FROM representatives
			), winners AS MATERIALIZED (
				SELECT entity_id, id, root_id, library_id, updated_at, source_hash, modified_at, position
				FROM ranked WHERE position<=4
			)
			SELECT target.id, w.id,
				CASE WHEN w.id IS NOT NULL THEN 'sidecar'::text END,
				w.source_hash,
				CASE WHEN w.id IS NOT NULL THEN
					jsonb_build_array(w.updated_at, jsonb_build_array(to_jsonb(im), r.binding_revision, r.storage_binding)::text)::text
				END,
				w.modified_at,
				false
			FROM targets target
			LEFT JOIN winners w ON w.entity_id=target.id
			LEFT JOIN item_images im ON im.item_id=w.id AND im.root_id=w.root_id AND im.image_type='Primary' AND im.image_index=0
			LEFT JOIN library_roots r ON r.id=w.root_id AND r.library_id=w.library_id
			ORDER BY target.id, w.position`
			fallbackRows, err := txQueryCached(ctx, tx, cacheCollage, fallbackSQL, fallbackIDs)
			if err != nil {
				return nil, fmt.Errorf("select authorized genre collage members: %w", err)
			}
			for _, id := range fallbackIDs {
				delete(manifests, id)
			}
			if _, err := scanGenreManifestRows(fallbackRows, manifests); err != nil {
				return nil, err
			}
		}
	}
	for _, manifest := range manifests {
		encoded, err := json.Marshal(manifest)
		if err != nil {
			return nil, err
		}
		digest := sha256.Sum256(encoded)
		manifest.Tag = hex.EncodeToString(digest[:])
	}
	return manifests, nil
}

func mergeCollageImageListing(ctx context.Context, tx pgx.Tx, access libraryAccess, ids []string, result map[string][]Image) error {
	if len(ids) == 0 {
		return nil
	}
	var entityIDs []int64
	for _, id := range ids {
		parsed, err := strconv.ParseInt(id, 10, 64)
		if err == nil && parsed > 0 && strconv.FormatInt(parsed, 10) == id {
			entityIDs = append(entityIDs, parsed)
		}
	}
	// Resolve only aggregate targets in one query; ordinary image-less pages
	// must not trigger a new database query for each movie or music track.
	rows, err := tx.Query(ctx, `SELECT i.id,'item' FROM items i WHERE i.id=ANY($1::text[]) AND i.type='CollectionFolder' AND `+access.directSQL("i")+`
		UNION ALL SELECT entity.id::text,'entity' FROM catalog_entities entity WHERE entity.id=ANY($2::bigint[]) AND entity.kind='Genre'
		AND NOT EXISTS(SELECT 1 FROM items collision WHERE collision.id=entity.id::text)
		AND EXISTS(SELECT 1 FROM item_entities association JOIN items i ON i.id=association.item_id WHERE association.entity_id=entity.id
		AND i.type<>'CollectionFolder' AND `+access.ordinarySQL("i")+`) ORDER BY 1`, ids, entityIDs)
	if err != nil {
		return err
	}
	var targets []ArtworkTarget
	var genreIDs []int64
	for rows.Next() {
		var id, kind string
		if err := rows.Scan(&id, &kind); err != nil {
			rows.Close()
			return err
		}
		if hasPrimaryImage(result[id]) {
			continue
		}
		target := ArtworkTarget{ItemID: id}
		if kind == "entity" {
			entityID, err := strconv.ParseInt(id, 10, 64)
			if err != nil {
				rows.Close()
				return err
			}
			genreIDs = append(genreIDs, entityID)
			continue
		}
		targets = append(targets, target)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	manifests, err := readGenreCollageManifests(ctx, tx, access, genreIDs)
	if err != nil {
		return err
	}
	for _, manifest := range manifests {
		result[manifest.ID] = append([]Image{manifest.image()}, result[manifest.ID]...)
	}
	for _, target := range targets {
		manifest, err := readCollageManifest(ctx, tx, access, target)
		if err != nil {
			return err
		}
		if manifest != nil {
			result[manifest.ID] = append([]Image{manifest.image()}, result[manifest.ID]...)
		}
	}
	return nil
}

// genreCollageManifestCache stores linearizable, catalog_epoch-validated genre
// collage manifests keyed by canonical policy scope and sorted entity IDs.
// Every table contributing to genre collage selection bumps catalog_epoch via
// statement triggers, and entries are populated only when the reading snapshot
// observes zero concurrent uncommitted writers (xmin == xmax) and unchanged
// pre/post catalog_epoch.
type genreCollageManifestCache struct {
	mu      sync.RWMutex
	epoch   int64
	entries map[string]map[int64]*collageManifest
}

const maxGenreCollageCacheEntries = 64

func genreCollageCacheKey(access libraryAccess, ids []int64) (string, bool) {
	if !access.hasUnrestrictedContentPolicy() || (!access.administrator && !access.noCollections) {
		return "", false
	}
	var b strings.Builder
	if access.all {
		b.WriteString("all")
	} else {
		folders := slices.Clone(access.folders)
		slices.Sort(folders)
		b.WriteString("f:")
		for _, f := range folders {
			b.WriteString(f)
			b.WriteByte(0)
		}
	}
	if access.administrator {
		b.WriteString("|adm")
	}
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	b.WriteString("|ids:")
	for i, id := range sorted {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatInt(id, 10))
	}
	return b.String(), true
}

func (c *genreCollageManifestCache) lookup(epoch int64, key string) (map[int64]*collageManifest, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.epoch != epoch || c.entries == nil {
		return nil, false
	}
	hit, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	out := make(map[int64]*collageManifest, len(hit))
	for k, v := range hit {
		out[k] = v
	}
	return out, true
}

func (c *genreCollageManifestCache) store(epoch int64, key string, manifests map[int64]*collageManifest) {
	if c == nil {
		return
	}
	cloned := make(map[int64]*collageManifest, len(manifests))
	for k, v := range manifests {
		cloned[k] = v
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if epoch < c.epoch {
		return
	}
	if epoch > c.epoch || c.entries == nil || len(c.entries) >= maxGenreCollageCacheEntries {
		c.epoch = epoch
		c.entries = make(map[string]map[int64]*collageManifest, 8)
	}
	c.entries[key] = cloned
}

const readCatalogEpochSnapshotSQL = `SELECT
	(SELECT last_value FROM runtime_invalidation_epochs_catalog_epoch_seq),
	(pg_snapshot_xmin(pg_current_snapshot()) = pg_snapshot_xmax(pg_current_snapshot()))`

const readCatalogEpochOnlySQL = `SELECT last_value FROM runtime_invalidation_epochs_catalog_epoch_seq`

func readGenreCollageManifestsCached(ctx context.Context, tx pgx.Tx, cache *genreCollageManifestCache, access libraryAccess, ids []int64) (map[int64]*collageManifest, error) {
	if len(ids) == 0 {
		return map[int64]*collageManifest{}, nil
	}
	key, cacheable := genreCollageCacheKey(access, ids)
	if cache == nil || !cacheable {
		return readGenreCollageManifests(ctx, tx, access, ids)
	}
	var preEpoch int64
	var snapshotClean bool
	if err := txQueryRowCached(ctx, tx, true, readCatalogEpochSnapshotSQL).Scan(&preEpoch, &snapshotClean); err != nil {
		return nil, fmt.Errorf("read catalog epoch for genre collage: %w", err)
	}
	if hit, ok := cache.lookup(preEpoch, key); ok {
		return hit, nil
	}
	manifests, err := readGenreCollageManifests(ctx, tx, access, ids)
	if err != nil {
		return nil, err
	}
	if snapshotClean {
		var postEpoch int64
		if err := txQueryRowCached(ctx, tx, true, readCatalogEpochOnlySQL).Scan(&postEpoch); err == nil && postEpoch == preEpoch {
			cache.store(preEpoch, key, manifests)
		}
	}
	return manifests, nil
}

// mergeAuthorizedCollageImageListing resolves collage manifests using already
// authorized CollectionFolder IDs and candidate numeric entity IDs in the same
// repeatable-read snapshot.
func mergeAuthorizedCollageImageListing(ctx context.Context, tx pgx.Tx, access libraryAccess, folderIDs []string, entityIDs []int64, result map[string][]Image, caches ...*genreCollageManifestCache) error {
	if len(folderIDs) == 0 && len(entityIDs) == 0 {
		return nil
	}
	var cache *genreCollageManifestCache
	if len(caches) != 0 {
		cache = caches[0]
	}
	if len(entityIDs) != 0 {
		rows, err := tx.Query(ctx, `SELECT entity.id FROM catalog_entities entity WHERE entity.id=ANY($1::bigint[]) AND entity.kind='Genre'
			AND NOT EXISTS(SELECT 1 FROM items collision WHERE collision.id=entity.id::text)
			AND EXISTS(SELECT 1 FROM item_entities association JOIN items i ON i.id=association.item_id WHERE association.entity_id=entity.id
			AND i.type<>'CollectionFolder' AND `+access.ordinarySQL("i")+`) ORDER BY 1`, entityIDs)
		if err != nil {
			return err
		}
		var genreIDs []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			if !hasPrimaryImage(result[strconv.FormatInt(id, 10)]) {
				genreIDs = append(genreIDs, id)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		manifests, err := readGenreCollageManifestsCached(ctx, tx, cache, access, genreIDs)
		if err != nil {
			return err
		}
		for _, manifest := range manifests {
			result[manifest.ID] = append([]Image{manifest.image()}, result[manifest.ID]...)
		}
	}
	for _, id := range folderIDs {
		if hasPrimaryImage(result[id]) {
			continue
		}
		manifest, err := readCollageManifest(ctx, tx, access, ArtworkTarget{ItemID: id})
		if err != nil {
			return err
		}
		if manifest != nil {
			result[manifest.ID] = append([]Image{manifest.image()}, result[manifest.ID]...)
		}
	}
	return nil
}

func (s *Store) openCollageFor(ctx context.Context, subject Subject, target ArtworkTarget) (io.ReadCloser, Image, error) {
	tx, access, err := s.beginSubjectRead(ctx, subject)
	if err != nil {
		return nil, Image{}, err
	}
	defer rollback(tx)
	return s.openCollageInSnapshot(ctx, tx, access, target)
}

func (s *Store) openCollageInSnapshot(ctx context.Context, tx pgx.Tx, access libraryAccess, target ArtworkTarget) (io.ReadCloser, Image, error) {
	manifest, err := readCollageManifest(ctx, tx, access, target)
	if err != nil {
		return nil, Image{}, err
	}
	if manifest == nil {
		return nil, Image{}, ErrNotFound
	}
	prepared := make([]preparedCollageMember, 0, len(manifest.Members))
	for _, member := range manifest.Members {
		content, err := s.prepareCollageMember(ctx, tx, member)
		if err != nil {
			return nil, Image{}, err
		}
		prepared = append(prepared, content)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, Image{}, err
	}
	sources := make([][]byte, 0, len(prepared))
	for _, content := range prepared {
		data, err := s.readPreparedCollageMember(ctx, content)
		if err != nil {
			return nil, Image{}, err
		}
		sources = append(sources, data)
	}
	// Every source descriptor and digest has been checked before this lookup.
	// The response handler repeats authorization/selection after rendering.
	rendered, err := s.collagePixels.render(ctx, manifest.Tag, sources)
	if err != nil {
		return nil, Image{}, err
	}
	image := manifest.image()
	image.ContentTag, image.Size = rendered.Source.Tag, int64(len(rendered.Bytes))
	return io.NopCloser(bytes.NewReader(rendered.Bytes)), image, nil
}

func (s *Store) prepareCollageMember(ctx context.Context, tx pgx.Tx, member collageMember) (preparedCollageMember, error) {
	prepared := preparedCollageMember{member: member}
	switch member.Source {
	case "managed":
		image, owned, err := artwork.ReadManagedImage(ctx, tx, artwork.Target{Kind: "item", ID: member.ItemID}, "Primary", 0)
		if err != nil {
			return preparedCollageMember{}, err
		}
		if !owned || image.Tag == "" {
			return preparedCollageMember{}, ErrRevisionConflict
		}
		prepared.data, prepared.image = image.Content, imageFromManaged(image)
	case "embedded":
		content, err := s.readEmbeddedArtworkContent(ctx, tx, member.ItemID)
		if err != nil {
			return preparedCollageMember{}, err
		}
		prepared.embedded, prepared.data, prepared.image = content, content.data, content.image
	case "provider":
		var data []byte
		image := Image{ImageType: "Primary", Source: "provider"}
		err := tx.QueryRow(ctx, `SELECT content,mime_type,width,height,source_hash,fetched_at FROM item_provider_images WHERE item_id=$1 AND image_type='Primary' AND image_index=0`, member.ItemID).
			Scan(&data, &image.MIMEType, &image.Width, &image.Height, &image.Tag, &image.ModifiedAt)
		if err != nil {
			return preparedCollageMember{}, err
		}
		if len(data) == 0 || int64(len(data)) > storedImageReadLimit {
			return preparedCollageMember{}, ErrUnavailable
		}
		digest := sha256.Sum256(data)
		if hex.EncodeToString(digest[:]) != image.Tag {
			return preparedCollageMember{}, ErrUnavailable
		}
		image.Size = int64(len(data))
		prepared.data, prepared.image = data, image
	case "sidecar":
		stored, err := scanStoredImage(tx.QueryRow(ctx, "SELECT "+storedImageColumns+storedImageSource+` WHERE i.id=$1 AND im.image_type='Primary' AND im.image_index=0`, member.ItemID))
		if err != nil {
			return preparedCollageMember{}, err
		}
		prepared.sidecar, prepared.image = stored, stored.Image
	default:
		return preparedCollageMember{}, ErrUnavailable
	}
	if prepared.image.Tag != member.Tag {
		return preparedCollageMember{}, ErrRevisionConflict
	}
	return prepared, nil
}

func (s *Store) readPreparedCollageMember(ctx context.Context, prepared preparedCollageMember) ([]byte, error) {
	switch prepared.member.Source {
	case "sidecar":
		// Root routing is refreshed by the content helper, while both snapshot
		// callbacks retain this manifest's selected metadata and source identity.
		reader, _, err := s.openSidecarImageContent(ctx, func(context.Context) (storedImage, error) {
			return prepared.sidecar, nil
		})
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(io.LimitReader(imageContextReader{ctx: ctx, reader: reader}, storedImageReadLimit+1))
		err = errors.Join(err, reader.Close())
		if err != nil {
			return nil, err
		}
		digest := sha256.Sum256(data)
		if int64(len(data)) > storedImageReadLimit || int64(len(data)) != prepared.image.Size || hex.EncodeToString(digest[:]) != prepared.image.Tag {
			return nil, ErrUnavailable
		}
		return data, nil
	case "embedded":
		if err := s.checkEmbeddedArtworkContentSource(ctx, prepared.embedded); err != nil {
			return nil, err
		}
		return prepared.data, nil
	case "managed", "provider":
		return prepared.data, nil
	default:
		return nil, ErrUnavailable
	}
}

const (
	collagePixelCacheMaxEntries    = 32
	collagePixelCacheMaxItemBytes  = 2 << 20
	collagePixelCacheMaxTotalBytes = 16 << 20
)

// collagePixelCache contains only bounded, immutable rendered pixels, not a
// retained authorization decision. Shared subjects can reuse identical manifests
// only after selecting and validating those members in their own current snapshot.
type collagePixelCache struct {
	mu      sync.Mutex
	entries map[string]artwork.Result
	order   []string
	bytes   int
}

func (c *collagePixelCache) render(ctx context.Context, tag string, sources [][]byte) (artwork.Result, error) {
	if err := ctx.Err(); err != nil {
		return artwork.Result{}, err
	}
	if c == nil {
		return artwork.Collage(ctx, sources)
	}
	c.mu.Lock()
	result, found := c.entries[tag]
	c.mu.Unlock()
	if found {
		return result, nil
	}
	result, err := artwork.Collage(ctx, sources)
	if err != nil {
		return artwork.Result{}, err
	}
	if cap(result.Bytes) > collagePixelCacheMaxItemBytes {
		return result, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]artwork.Result, 8)
	}
	if _, exists := c.entries[tag]; !exists {
		for len(c.order) > 0 && (len(c.order) >= collagePixelCacheMaxEntries || c.bytes+cap(result.Bytes) > collagePixelCacheMaxTotalBytes) {
			oldest := c.order[0]
			c.order = c.order[1:]
			c.bytes -= cap(c.entries[oldest].Bytes)
			delete(c.entries, oldest)
		}
		c.entries[tag] = result
		c.order = append(c.order, tag)
		c.bytes += cap(result.Bytes)
	}
	return result, nil
}

func (c *collagePixelCache) clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	clear(c.entries)
	clear(c.order)
	c.order = c.order[:0]
	c.bytes = 0
	c.mu.Unlock()
}
