package server

import (
	"net/http"

	"github.com/moooyo/goby/internal/embydto"
	"github.com/moooyo/goby/internal/library"
)

// Historical item-query keys and unimplemented Fields remain explicitly inert
// compatibility hints. Supported Filters/SortBy and these named selectors are
// validated; recognizing a key never silently accepts an invalid selector.
func readNavigationFilters(w http.ResponseWriter, r *http.Request, query *library.Query) bool {
	nav, err := embydto.ParseNavigationFilters(r.URL.RawQuery)
	if err != nil {
		apiError(w, r, http.StatusBadRequest, "invalid_navigation_filter", "Check the supported catalog filter values and ranges.")
		return false
	}
	query.ExcludeItemTypes = nav.ExcludeItemTypes
	query.Years = nav.Years
	query.ExtendedVideoTypes = nav.ExtendedVideoTypes
	query.MinPremiereDate = nav.MinPremiereDate
	query.MaxPremiereDate = nav.MaxPremiereDate
	query.MinDateCreated = nav.MinDateCreated
	query.MaxDateCreated = nav.MaxDateCreated
	query.MinCommunityRating = nav.MinCommunityRating
	query.NameStartsWith = nav.NameStartsWith
	query.NameStartsWithOrGreater = nav.NameStartsWithOrGreater
	query.NameLessThan = nav.NameLessThan
	query.ArtistStartsWithOrGreater = nav.ArtistStartsWithOrGreater
	query.AlbumArtistStartsWithOrGreater = nav.AlbumArtistStartsWithOrGreater
	query.HasOverview = nav.HasOverview
	query.HasSubtitles = nav.HasSubtitles
	query.IsHD = nav.IsHD
	query.Is4K = nav.Is4K
	query.GobyAggregateVideoFilters = nav.GobyAggregateVideoFilters
	query.IsMissing = nav.IsMissing
	query.IsVirtualUnaired = nav.IsVirtualUnaired
	query.IsPlaceHolder = nav.IsPlaceHolder
	query.IsUnaired = nav.IsUnaired
	query.IsStandaloneSpecial = nav.IsStandaloneSpecial
	return true
}

func hasNavigationFilters(query library.Query) bool {
	return embydto.NavigationFilters{
		ExcludeItemTypes:               query.ExcludeItemTypes,
		Years:                          query.Years,
		ExtendedVideoTypes:             query.ExtendedVideoTypes,
		MinPremiereDate:                query.MinPremiereDate,
		MaxPremiereDate:                query.MaxPremiereDate,
		MinDateCreated:                 query.MinDateCreated,
		MaxDateCreated:                 query.MaxDateCreated,
		MinCommunityRating:             query.MinCommunityRating,
		NameStartsWith:                 query.NameStartsWith,
		NameStartsWithOrGreater:        query.NameStartsWithOrGreater,
		NameLessThan:                   query.NameLessThan,
		ArtistStartsWithOrGreater:      query.ArtistStartsWithOrGreater,
		AlbumArtistStartsWithOrGreater: query.AlbumArtistStartsWithOrGreater,
		HasOverview:                    query.HasOverview,
		HasSubtitles:                   query.HasSubtitles,
		IsHD:                           query.IsHD,
		Is4K:                           query.Is4K,
		GobyAggregateVideoFilters:      query.GobyAggregateVideoFilters,
		IsMissing:                      query.IsMissing,
		IsVirtualUnaired:               query.IsVirtualUnaired,
		IsPlaceHolder:                  query.IsPlaceHolder,
		IsUnaired:                      query.IsUnaired,
		IsStandaloneSpecial:            query.IsStandaloneSpecial,
	}.HasAny()
}
