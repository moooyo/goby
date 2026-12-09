package library

import (
	"github.com/moooyo/goby/internal/library/catalogmodel"
	"github.com/moooyo/goby/internal/library/policyeval"
)

func normalizeItemSort(query Query) (Query, error) {
	sortBy, sortOrder, ok := catalogmodel.NormalizeSortSpec(query.SortBy, query.SortOrder)
	if !ok {
		return Query{}, ErrInvalidInput
	}
	query.SortBy, query.SortOrder = sortBy, sortOrder
	if itemSortUsesUserData(query.SortBy) && query.UserID == "" {
		return Query{}, ErrInvalidInput
	}
	return query, nil
}

func itemSortUsesUserData(fields string) bool {
	return catalogmodel.SortUsesUserData(fields)
}

func itemOrderSQL(query Query, userParameter int) string {
	return itemOrderSQLWithDisplayOrder(query, userParameter, seriesDisplayOrderBrowseQuery(query))
}

func itemOrderSQLWithDisplayOrder(query Query, userParameter int, useDisplayOrder bool) string {
	displayRank := ""
	if useDisplayOrder {
		displayRank = seriesDisplayOrderBrowseRankSQL()
	}
	return policyeval.BuildItemOrderSQL(policyeval.OrderSQLSpec{
		SortBy:                           query.SortBy,
		SortOrder:                        query.SortOrder,
		UserParameter:                    userParameter,
		DisplayRankSQL:                   displayRank,
		ItemMetadataColumn:               itemMetadataColumn,
		PhysicalMusicAlbumIDSQL:          physicalMusicAlbumIDSQL,
		EffectiveMusicAlbumArtistItemSQL: effectiveMusicAlbumArtistItemSQL,
	})
}

// itemMusicArtistSortSQL chooses the first effective display credit, using the
// same ordered relationship and album inheritance as the music DTO. Prefix
// bounds reuse this scalar so jumping to a bucket cannot use a second credit
// that disagrees with the row's sort position. The role is package-owned.
func itemMusicArtistSortSQL(role string) string {
	return policyeval.MusicArtistSortSQL(role, effectiveMusicAlbumArtistItemSQL)
}
