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
}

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
const browseItemMediaColumn = `CASE WHEN jsonb_typeof(i.media) = 'object'
	THEN i.media - 'VideoSeekIndexes' ELSE i.media END`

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

func itemQueryColumns(query Query) string {
	columns := itemColumns
	if !query.expectedEpisodePopulation && len(query.IncludeItemTypes) > 0 {
		columns = itemColumnsForTypes(query.IncludeItemTypes)
	}
	return projectBrowseMediaSQL(columns, query.Projection)
}

func projectBrowseMediaSQL(statement string, projection QueryProjection) string {
	if !projection.Browse {
		return statement
	}
	return strings.Replace(statement, "i.created_at, i.media,", "i.created_at, "+browseItemMediaColumn+",", 1)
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
