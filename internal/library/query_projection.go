package library

import "strings"

// QueryProjection opts browse callers into narrower response-only data. Its
// zero value preserves complete domain items, entity counts, and attachments.
type QueryProjection struct {
	Browse         bool
	ImagesDisabled bool
	// UserDataDisabled leaves user-state filtering, ordering, and authority intact.
	UserDataDisabled bool
	// EntitySourceCountsDisabled leaves Entity.Count zero without changing membership.
	EntitySourceCountsDisabled bool
	// EntitiesDisabled omits non-music item_entities aggregation when the caller
	// did not request Genres, Tags, Studios, or People fields.
	EntitiesDisabled bool
	// PeopleDisabled omits Person entity aggregation for non-music items when
	// Genres/Tags/Studios were requested without People.
	PeopleDisabled bool
	// MarkersDisabled omits item_intro_state and item_credits_state subqueries
	// when the caller did not request MediaSources or Chapters fields.
	MarkersDisabled bool
	// SubtitlesDisabled skips external/owned/bitmap subtitle attachment when
	// the caller did not request MediaSources or MediaStreams fields.
	SubtitlesDisabled bool
	// MediaSummaryOnly projects only DurationTicks from i.media instead of
	// copying and stripping the full streams/chapters JSONB payload.
	MediaSummaryOnly bool
	// CollectionSharesDisabled omits loading media_collection_shares for
	// collection items when the caller DTO does not expose sharing rosters.
	CollectionSharesDisabled bool
}

const itemEntitiesNoPeopleColumn = `(SELECT jsonb_build_object(
	'Genres', COALESCE(jsonb_agg(jsonb_build_object('ID', entity.id, 'Name', association.display_name)
		ORDER BY association.position, entity.id) FILTER (WHERE entity.kind = 'Genre'), '[]'::jsonb),
	'Tags', COALESCE(jsonb_agg(jsonb_build_object('ID', entity.id, 'Name', association.display_name)
		ORDER BY lower(association.display_name), entity.id, association.position) FILTER (WHERE entity.kind = 'Tag'), '[]'::jsonb),
	'Studios', COALESCE(jsonb_agg(jsonb_build_object('ID', entity.id, 'Name', association.display_name)
		ORDER BY association.position, entity.id) FILTER (WHERE entity.kind = 'Studio'), '[]'::jsonb),
	'Artists', '[]'::jsonb,
	'AlbumArtists', '[]'::jsonb,
	'People', '[]'::jsonb
	) FROM item_entities association JOIN catalog_entities entity ON entity.id = association.entity_id
	WHERE association.item_id = i.id AND entity.kind IN ('Genre', 'Tag', 'Studio'))`

const itemEntitiesMusicOnlyColumn = `CASE WHEN i.type IN ('Audio', 'MusicAlbum') THEN ` + itemEntitiesColumn + ` ELSE '{}'::jsonb END`

const itemEntitiesNoPeopleOrMusicColumn = `CASE WHEN i.type IN ('Audio', 'MusicAlbum') THEN ` + itemEntitiesColumn + ` ELSE ` + itemEntitiesNoPeopleColumn + ` END`

// Source counts are response data. Grouping still retains one row per entity
// and requires the same authorized association when the aggregate is omitted.
func entitySourceCountSQL(projection QueryProjection) string {
	if projection.EntitySourceCountsDisabled {
		return "0::bigint"
	}
	return "count(DISTINCT i.id)"
}

// Playback restart evidence is never part of a public item DTO. Preserve SQL
// NULL, JSON null, and invalid non-object snapshots for the normal scan decoder.
const browseItemMediaColumn = `CASE WHEN jsonb_typeof(i.media) = 'object' AND i.media ? 'VideoSeekIndexes'
	THEN i.media - 'VideoSeekIndexes' ELSE i.media END`

const browseSummaryMediaColumn = `CASE WHEN jsonb_typeof(i.media) = 'object'
	THEN jsonb_build_object('DurationTicks', i.media->'DurationTicks') ELSE i.media END`

var specializedItemColumns = func() [8]string {
	var table [8]string
	for mask := range table {
		pairs := make([]string, 0, 6)
		if mask&1 == 0 {
			pairs = append(pairs, itemAlbumChildCountColumn, "NULL::bigint")
		}
		if mask&2 == 0 {
			pairs = append(pairs, itemAlbumColumn, "NULL::jsonb")
		}
		if mask&4 == 0 {
			pairs = append(pairs, itemTVParentsColumn, "NULL::jsonb")
		}
		if len(pairs) == 0 {
			table[mask] = itemColumns
		} else {
			table[mask] = strings.NewReplacer(pairs...).Replace(itemColumns)
		}
	}
	return table
}()

// itemColumnsForCapabilities drops optional parent/album CASE subqueries that
// are provably SQL NULL for the target item population while preserving column
// positions and types for scanItem. Apply scopeSQL afterwards so every retained
// nested authorization predicate remains intact.
func itemColumnsForCapabilities(needsAlbumCount, needsAlbum, needsTVParents bool) string {
	mask := 0
	if needsAlbumCount {
		mask |= 1
	}
	if needsAlbum {
		mask |= 2
	}
	if needsTVParents {
		mask |= 4
	}
	return specializedItemColumns[mask]
}

func itemColumnsForItem(itemType string, isFolder bool) string {
	return itemColumnsForCapabilities(
		itemType == "MusicAlbum" && isFolder,
		itemType == "Audio" || itemType == "MusicVideo",
		(itemType == "Episode" && !isFolder) || (itemType == "Season" && isFolder),
	)
}

func itemColumnsForTypes(types []string) string {
	if len(types) == 0 {
		return itemColumns
	}
	var needsAlbumCount, needsAlbum, needsTVParents bool
	for _, kind := range types {
		switch kind {
		case "MusicAlbum":
			needsAlbumCount = true
		case "Audio", "MusicVideo":
			needsAlbum = true
		case "Episode", "Season":
			needsTVParents = true
		case "Movie", "Series", "Video", "Trailer", "CollectionFolder", "Folder", "MusicArtist", "Playlist", "BoxSet":
		default:
			return itemColumns
		}
	}
	return itemColumnsForCapabilities(needsAlbumCount, needsAlbum, needsTVParents)
}

func queryCanIncludeMusicEntities(query Query) bool {
	if len(query.IncludeItemTypes) > 0 {
		for _, kind := range query.IncludeItemTypes {
			if kind == "Audio" || kind == "MusicAlbum" {
				return true
			}
		}
		return false
	}
	if len(query.MediaTypes) > 0 {
		for _, kind := range query.MediaTypes {
			if kind == "Audio" {
				return true
			}
		}
		return false
	}
	return true
}

func itemQueryColumns(query Query) string {
	columns := itemColumns
	if !query.expectedEpisodePopulation && len(query.IncludeItemTypes) > 0 {
		columns = itemColumnsForTypes(query.IncludeItemTypes)
	}
	return projectBrowseColumnsSQL(columns, query.Projection, queryCanIncludeMusicEntities(query))
}

func projectBrowseMediaSQL(statement string, projection QueryProjection) string {
	return projectBrowseColumnsSQL(statement, projection, true)
}

func projectBrowseColumnsSQL(statement string, projection QueryProjection, mayIncludeMusic bool) string {
	if !projection.Browse {
		return statement
	}
	mediaColumn := browseItemMediaColumn
	if projection.MediaSummaryOnly {
		mediaColumn = browseSummaryMediaColumn
	}
	statement = strings.Replace(statement, "i.created_at, i.media,", "i.created_at, "+mediaColumn+",", 1)
	if projection.EntitiesDisabled {
		replacement := itemEntitiesMusicOnlyColumn
		if !mayIncludeMusic {
			replacement = `'{}'::jsonb`
		}
		statement = strings.Replace(statement, itemEntitiesColumn, replacement, 1)
	} else if projection.PeopleDisabled {
		replacement := itemEntitiesNoPeopleOrMusicColumn
		if !mayIncludeMusic {
			replacement = itemEntitiesNoPeopleColumn
		}
		statement = strings.Replace(statement, itemEntitiesColumn, replacement, 1)
	}
	if projection.MarkersDisabled {
		statement = strings.Replace(statement, itemIntroColumn, "NULL::jsonb", 1)
		statement = strings.Replace(statement, itemCreditsColumn, "NULL::jsonb", 1)
	}
	return statement
}

// itemPageQuerySQL keeps result-only subqueries and TOASTed media projection
// behind the pagination boundary for ordinary items queries. The candidate
// query retains all visibility, filter, and ordering clauses; a primary-key
// join in the same snapshot avoids projecting skipped rows.
func itemPageQuerySQL(query Query, prefix, population, columns, filter, order, pagination string) string {
	if population != "items" || query.expectedEpisodePopulation || len(query.Ids) != 0 {
		return prefix + "SELECT " + columns + " FROM " + population + " i WHERE " + filter +
			" ORDER BY " + order + pagination
	}
	selected := `selected_page AS MATERIALIZED (
		SELECT id, row_number() OVER () AS page_ord FROM (
			SELECT i.id FROM items i WHERE ` + filter + " ORDER BY " + order + pagination + `
		) ordered_page
	)`
	return appendItemQueryCTE(prefix, selected) + "SELECT " + columns +
		" FROM selected_page page JOIN items i ON i.id = page.id ORDER BY page.page_ord"
}

// itemPageQuerySQLWithCount folds TotalRecordCount into selected_page for
// SearchTerm queries that must evaluate all matching candidates before sorting,
// eliminating a duplicate GIN/filter pass.
func itemPageQuerySQLWithCount(prefix, columns, filter, order, pagination string) string {
	selected := `selected_page AS MATERIALIZED (
		SELECT id, total_count, row_number() OVER () AS page_ord FROM (
			SELECT i.id, count(*) OVER () AS total_count FROM items i WHERE ` + filter + " ORDER BY " + order + pagination + `
		) ordered_page
	)`
	return appendItemQueryCTE(prefix, selected) + "SELECT " + columns +
		", page.total_count FROM selected_page page JOIN items i ON i.id = page.id ORDER BY page.page_ord"
}
