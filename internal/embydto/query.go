package embydto

import (
	"errors"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrEmptyFilter indicates a Filters parameter contained an empty selector name.
	ErrEmptyFilter = errors.New("filters must contain nonempty selector names")
	// ErrUnsupportedFilter indicates an unrecognized Emby user-data filter selector.
	ErrUnsupportedFilter = errors.New("unsupported user-data filter")
	// ErrConflictingFilter indicates mutually exclusive user-data filter selectors.
	ErrConflictingFilter = errors.New("conflicting user-data filters")
	// ErrInvalidQuery indicates a malformed or out-of-range Emby query parameter.
	ErrInvalidQuery = errors.New("invalid emby query parameter")
)

// QueryValues splits comma-separated query values across repeated parameter
// entries, trimming whitespace and dropping empty elements.
func QueryValues(values []string) []string {
	var result []string
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			if part = strings.TrimSpace(part); part != "" {
				result = append(result, part)
			}
		}
	}
	return result
}

// HasField reports whether name is present in fields using case-insensitive
// matching.
func HasField(fields []string, name string) bool {
	for _, field := range fields {
		if strings.EqualFold(field, name) {
			return true
		}
	}
	return false
}

// EntityNameValues splits pipe-separated Emby entity name lists (Genres, Tags,
// Studios), trimming whitespace and dropping empty entries.
func EntityNameValues(values []string) []string {
	var names []string
	for _, value := range values {
		for _, name := range strings.Split(value, "|") {
			if name = strings.TrimSpace(name); name != "" {
				names = append(names, name)
			}
		}
	}
	return names
}

// EntityIDValues parses pipe- or comma-separated positive decimal 64-bit entity
// IDs (GenreIds, TagIds, StudioIds, PersonIds, ArtistIds, AlbumArtistIds).
func EntityIDValues(values []string) ([]int64, bool) {
	var ids []int64
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			continue
		}
		for _, raw := range strings.Split(strings.ReplaceAll(value, "|", ","), ",") {
			id, valid := PositiveEntityID(strings.TrimSpace(raw))
			if !valid {
				return nil, false
			}
			ids = append(ids, id)
		}
	}
	return ids, true
}

// PositiveEntityID reports whether value is a strict ASCII decimal positive
// 64-bit integer and returns its numeric value.
func PositiveEntityID(value string) (int64, bool) {
	if value == "" {
		return 0, false
	}
	for _, digit := range value {
		if digit < '0' || digit > '9' {
			return 0, false
		}
	}
	id, err := strconv.ParseInt(value, 10, 64)
	return id, err == nil && id > 0
}

// ParsePagination parses Emby StartIndex and Limit query parameters, clamping
// Limit to maxLimit when maxLimit > 0.
func ParsePagination(values url.Values, defaultLimit, maxLimit int) (startIndex, limit int, ok bool) {
	limit = defaultLimit
	if raw := values.Get("StartIndex"); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 0 {
			return 0, 0, false
		}
		startIndex = value
	}
	if raw := values.Get("Limit"); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 0 {
			return 0, 0, false
		}
		limit = value
	}
	if maxLimit > 0 && limit > maxLimit {
		limit = maxLimit
	}
	return startIndex, limit, true
}

// ParseSortOrder parses a strict Emby SortOrder value ("Ascending" or
// "Descending", case-insensitive).
func ParseSortOrder(raw string) (descending bool, ok bool) {
	switch {
	case strings.EqualFold(raw, "Ascending"):
		return false, true
	case strings.EqualFold(raw, "Descending"):
		return true, true
	default:
		return false, false
	}
}

// ParseSortOrderFlexible parses an Emby SortOrder value accepting both full
// ("Ascending"/"Descending") and short ("ASC"/"DESC") spellings.
func ParseSortOrderFlexible(raw string) (descending bool, ok bool) {
	switch {
	case raw == "", strings.EqualFold(raw, "Ascending"), strings.EqualFold(raw, "ASC"):
		return false, true
	case strings.EqualFold(raw, "Descending"), strings.EqualFold(raw, "DESC"):
		return true, true
	default:
		return false, false
	}
}

// UserDataFilters holds the parsed Emby Filters=... user-data boolean flags.
type UserDataFilters struct {
	IsPlayed          *bool
	IsFavorite        *bool
	IsFavoriteOrLikes *bool
	Likes             *bool
	IsFolder          *bool
	Resumable         bool
}

// ParseFilters validates and merges Emby Filters query values into initial,
// rejecting empty entries, unsupported filter names, and conflicting selectors.
func ParseFilters(rawFilters []string, initial UserDataFilters) (UserDataFilters, error) {
	result := initial
	for _, raw := range rawFilters {
		for _, part := range strings.Split(raw, ",") {
			if strings.TrimSpace(part) == "" {
				return result, ErrEmptyFilter
			}
		}
	}
	for _, filter := range QueryValues(rawFilters) {
		var target **bool
		var value bool
		switch strings.ToLower(filter) {
		case "isplayed":
			target, value = &result.IsPlayed, true
		case "isunplayed":
			target, value = &result.IsPlayed, false
		case "isfavorite":
			target, value = &result.IsFavorite, true
		case "isfavoriteorlikes":
			target, value = &result.IsFavoriteOrLikes, true
		case "likes":
			target, value = &result.Likes, true
		case "dislikes":
			target, value = &result.Likes, false
		case "isfolder":
			target, value = &result.IsFolder, true
		case "isnotfolder":
			target, value = &result.IsFolder, false
		case "isresumable":
			result.Resumable = true
			continue
		default:
			return result, ErrUnsupportedFilter
		}
		if *target != nil && **target != value {
			return result, ErrConflictingFilter
		}
		*target = &value
	}
	return result, nil
}

// NavigationFilters captures the validated catalog navigation filter parameters
// accepted on Emby item listing routes.
type NavigationFilters struct {
	ExcludeItemTypes               []string
	Years                          []int
	ExtendedVideoTypes             []string
	MinPremiereDate                *time.Time
	MaxPremiereDate                *time.Time
	MinDateCreated                 *time.Time
	MaxDateCreated                 *time.Time
	MinCommunityRating             *float64
	NameStartsWith                 string
	NameStartsWithOrGreater        string
	NameLessThan                   string
	ArtistStartsWithOrGreater      string
	AlbumArtistStartsWithOrGreater string
	HasOverview                    *bool
	HasSubtitles                   *bool
	IsHD                           *bool
	Is4K                           *bool
	GobyAggregateVideoFilters      *bool
	IsMissing                      *bool
	IsVirtualUnaired               *bool
	IsPlaceHolder                  *bool
	IsUnaired                      *bool
	IsStandaloneSpecial            *bool
}

// HasAny reports whether at least one navigation filter selector is populated.
func (f NavigationFilters) HasAny() bool {
	return len(f.ExcludeItemTypes) > 0 || len(f.Years) > 0 || f.MinPremiereDate != nil || f.MaxPremiereDate != nil ||
		f.MinDateCreated != nil || f.MaxDateCreated != nil || f.MinCommunityRating != nil || f.NameStartsWith != "" ||
		f.NameStartsWithOrGreater != "" || f.NameLessThan != "" || f.HasOverview != nil || f.HasSubtitles != nil || f.IsHD != nil ||
		f.Is4K != nil || len(f.ExtendedVideoTypes) > 0 || f.GobyAggregateVideoFilters != nil ||
		f.ArtistStartsWithOrGreater != "" || f.AlbumArtistStartsWithOrGreater != "" || f.IsMissing != nil || f.IsVirtualUnaired != nil ||
		f.IsPlaceHolder != nil || f.IsUnaired != nil || f.IsStandaloneSpecial != nil
}

var navigationFilterCanonicalNames = map[string]string{
	"excludeitemtypes":               "ExcludeItemTypes",
	"years":                          "Years",
	"minpremieredate":                "MinPremiereDate",
	"maxpremieredate":                "MaxPremiereDate",
	"mindatecreated":                 "MinDateCreated",
	"maxdatecreated":                 "MaxDateCreated",
	"mincommunityrating":             "MinCommunityRating",
	"namestartswith":                 "NameStartsWith",
	"namestartswithorgreater":        "NameStartsWithOrGreater",
	"namelessthan":                   "NameLessThan",
	"hasoverview":                    "HasOverview",
	"hassubtitles":                   "HasSubtitles",
	"ishd":                           "IsHD",
	"is4k":                           "Is4K",
	"extendedvideotypes":             "ExtendedVideoTypes",
	"gobyaggregatevideofilters":      "GobyAggregateVideoFilters",
	"artiststartswithorgreater":      "ArtistStartsWithOrGreater",
	"albumartiststartswithorgreater": "AlbumArtistStartsWithOrGreater",
	"ismissing":                      "IsMissing",
	"isvirtualunaired":               "IsVirtualUnaired",
	"isplaceholder":                  "IsPlaceHolder",
	"isunaired":                      "IsUnaired",
	"isstandalonespecial":            "IsStandaloneSpecial",
}

// ParseNavigationFilters validates and extracts Emby navigation filter query
// parameters from rawQuery.
func ParseNavigationFilters(rawQuery string) (NavigationFilters, error) {
	var result NavigationFilters
	rawValues, err := url.ParseQuery(rawQuery)
	if err != nil {
		return result, ErrInvalidQuery
	}
	values := make(map[string]string)
	for name, entries := range rawValues {
		canonical := navigationFilterCanonicalNames[strings.ToLower(name)]
		if canonical == "" {
			continue
		}
		if _, duplicate := values[canonical]; duplicate || len(entries) != 1 || entries[0] == "" {
			return result, ErrInvalidQuery
		}
		values[canonical] = entries[0]
	}
	if raw := values["ExcludeItemTypes"]; raw != "" {
		parts := strings.Split(raw, ",")
		if len(parts) > 32 {
			return result, ErrInvalidQuery
		}
		for _, part := range parts {
			if strings.TrimSpace(part) == "" {
				return result, ErrInvalidQuery
			}
		}
		result.ExcludeItemTypes = QueryValues([]string{raw})
	}
	if raw := values["Years"]; raw != "" {
		parts := strings.Split(raw, ",")
		if len(parts) > 256 {
			return result, ErrInvalidQuery
		}
		for _, part := range parts {
			year, err := strconv.Atoi(strings.TrimSpace(part))
			if err != nil || year < 1 || year > 9999 {
				return result, ErrInvalidQuery
			}
			result.Years = append(result.Years, year)
		}
	}
	if raw := values["ExtendedVideoTypes"]; raw != "" {
		parts := strings.Split(raw, ",")
		if len(parts) > 5 {
			return result, ErrInvalidQuery
		}
		for _, part := range parts {
			switch strings.ToLower(strings.TrimSpace(part)) {
			case "none", "hdr10", "hdr10plus", "hyperloggamma", "dolbyvision":
			default:
				return result, ErrInvalidQuery
			}
		}
		result.ExtendedVideoTypes = parts
	}
	for _, field := range []struct {
		name   string
		target **time.Time
	}{
		{"MinPremiereDate", &result.MinPremiereDate},
		{"MaxPremiereDate", &result.MaxPremiereDate},
		{"MinDateCreated", &result.MinDateCreated},
		{"MaxDateCreated", &result.MaxDateCreated},
	} {
		if raw := values[field.name]; raw != "" {
			value, err := ParseISO8601Date(raw)
			if err != nil {
				return result, ErrInvalidQuery
			}
			*field.target = &value
		}
	}
	for _, interval := range [][2]*time.Time{
		{result.MinPremiereDate, result.MaxPremiereDate},
		{result.MinDateCreated, result.MaxDateCreated},
	} {
		if interval[0] != nil && interval[1] != nil && interval[0].After(*interval[1]) {
			return result, ErrInvalidQuery
		}
	}
	if raw := values["MinCommunityRating"]; raw != "" {
		value, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 10 {
			return result, ErrInvalidQuery
		}
		result.MinCommunityRating = &value
	}
	result.NameStartsWith = values["NameStartsWith"]
	result.NameStartsWithOrGreater = values["NameStartsWithOrGreater"]
	result.NameLessThan = values["NameLessThan"]
	result.ArtistStartsWithOrGreater = values["ArtistStartsWithOrGreater"]
	result.AlbumArtistStartsWithOrGreater = values["AlbumArtistStartsWithOrGreater"]
	for _, field := range []struct {
		name   string
		target **bool
	}{
		{"HasOverview", &result.HasOverview},
		{"HasSubtitles", &result.HasSubtitles},
		{"IsHD", &result.IsHD},
		{"Is4K", &result.Is4K},
		{"GobyAggregateVideoFilters", &result.GobyAggregateVideoFilters},
		{"IsMissing", &result.IsMissing},
		{"IsVirtualUnaired", &result.IsVirtualUnaired},
		{"IsPlaceHolder", &result.IsPlaceHolder},
		{"IsUnaired", &result.IsUnaired},
		{"IsStandaloneSpecial", &result.IsStandaloneSpecial},
	} {
		if raw := values[field.name]; raw != "" {
			value, err := strconv.ParseBool(raw)
			if err != nil {
				return result, ErrInvalidQuery
			}
			*field.target = &value
		}
	}
	return result, nil
}

// UserQueryParams holds validated query parameters for /emby/Users/Query.
type UserQueryParams struct {
	IsHidden                *bool
	IsDisabled              *bool
	StartIndex              int
	Limit                   int
	NameStartsWithOrGreater string
	Descending              bool
}

// ParseUserQueryValues validates business query values for /emby/Users/Query,
// clamping Limit to maxLimit when maxLimit > 0.
func ParseUserQueryValues(values url.Values, defaultLimit, maxLimit int) (UserQueryParams, error) {
	query := UserQueryParams{Limit: defaultLimit}
	seen := make(map[string]bool, len(values))
	for name, entries := range values {
		field := strings.ToLower(name)
		if len(entries) != 1 || seen[field] {
			return query, ErrInvalidQuery
		}
		seen[field] = true
		value := entries[0]
		switch field {
		case "ishidden", "isdisabled":
			if !strings.EqualFold(value, "true") && !strings.EqualFold(value, "false") {
				return query, ErrInvalidQuery
			}
			flag := strings.EqualFold(value, "true")
			if field == "ishidden" {
				query.IsHidden = &flag
			} else {
				query.IsDisabled = &flag
			}
		case "startindex", "limit":
			number, err := strconv.ParseInt(value, 10, 32)
			if err != nil || number < 0 {
				return query, ErrInvalidQuery
			}
			if field == "startindex" {
				query.StartIndex = int(number)
			} else {
				limit := int(number)
				if maxLimit > 0 && limit > maxLimit {
					limit = maxLimit
				}
				query.Limit = limit
			}
		case "namestartswithorgreater":
			query.NameStartsWithOrGreater = value
		case "sortorder":
			desc, ok := ParseSortOrder(value)
			if !ok {
				return query, ErrInvalidQuery
			}
			query.Descending = desc
		default:
			return query, ErrInvalidQuery
		}
	}
	return query, nil
}
