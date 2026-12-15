package ingest

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

// Canonical item kinds aligned with RFC v1.2 catalog_items.kind.
const (
	ItemKindMovie   = "movie"
	ItemKindSeries  = "series"
	ItemKindSeason  = "season"
	ItemKindEpisode = "episode"
	ItemKindAlbum   = "album"
	ItemKindTrack   = "track"
	ItemKindOther   = "other"
)

// Library kinds aligned with RFC v1.2 libraries.kind.
const (
	LibraryKindMovie = "movie"
	LibraryKindTV    = "tv"
	LibraryKindMusic = "music"
	LibraryKindMixed = "mixed"
)

// DefaultVersionLabel is assigned when a media filename does not specify an edition or quality tag.
const DefaultVersionLabel = "default"

// DefaultOrderingScheme matches RFC v1.2 catalog_orderings.scheme default.
const DefaultOrderingScheme = "aired"

// ParsedMedia holds protocol-neutral identity and hierarchy attributes extracted
// purely from a media file's library kind and storage-relative path.
type ParsedMedia struct {
	RelPath            string
	Kind               string // movie, episode, track, other
	Title              string
	SortTitle          string
	ReleaseYear        int16
	VersionLabel       string
	PartIndex          int
	CanonicalKey       string
	OrderingScheme     string
	SeriesTitle        string
	SeriesSortTitle    string
	SeriesCanonicalKey string
	SeasonNumber       int
	HasSeason          bool
	SeasonTitle        string
	SeasonCanonicalKey string
	EpisodeNumber      int
	EndEpisodeNumber   int
	AirDate            string
	ExternalIDs        map[string]string
	ArtistName         string
	AlbumTitle         string
	AlbumSortTitle     string
	AlbumCanonicalKey  string
	DiscNumber         int
	TrackNumber        int
}

// ParsePath parses a storage-relative media path into a canonical ParsedMedia identity.
// Multiple editions/resolutions of the same underlying work (for example,
// "Movie (2024) - 4K.mkv" and "Movie (2024) - 1080p.mkv") deterministically produce
// the same CanonicalKey with distinct VersionLabels.
func ParsePath(libraryKind, relPath string) ParsedMedia {
	return parsePathClean(libraryKind, normalizeRelPath(relPath))
}

func parsePathClean(libraryKind, cleanPath string) ParsedMedia {
	libKind := libraryKind
	if libKind != LibraryKindMovie && libKind != LibraryKindTV && libKind != LibraryKindMusic && libKind != LibraryKindMixed && libKind != "" {
		libKind = strings.ToLower(strings.TrimSpace(libraryKind))
	}
	base := cleanBase(cleanPath)
	ext := cleanExt(base)
	rawStem := base[:len(base)-len(ext)]

	dir := cleanDir(cleanPath)
	var dirsBuf [8]string
	var dirs []string
	var externalIDs map[string]string
	if dir != "." && dir != "" {
		dirs = splitDirInto(dir, dirsBuf[:0])
		for i, d := range dirs {
			dirs[i], externalIDs = extractAndStripProviderIDs(d, externalIDs)
		}
	}
	stem, externalIDs := extractAndStripProviderIDs(rawStem, externalIDs)

	var extIdentity string
	if len(externalIDs) > 0 {
		extIdentity, _ = formatExtIdentity(externalIDs)
	}

	var parsed ParsedMedia
	switch {
	case libKind == LibraryKindMusic || isAudioExt(ext):
		parsed = parseTrack(cleanPath, stem, dirs)
	case libKind == LibraryKindTV:
		parsed = parseEpisode(cleanPath, stem, dirs, true, extIdentity)
	case libKind == "" || libKind == LibraryKindMixed:
		if ep, ok := tryParseEpisode(cleanPath, stem, dirs, extIdentity); ok {
			parsed = ep
		} else {
			parsed = parseMovie(cleanPath, stem, dirs, extIdentity)
		}
	default:
		parsed = parseMovie(cleanPath, stem, dirs, extIdentity)
	}
	if len(externalIDs) > 0 {
		parsed.ExternalIDs = externalIDs
	}
	return parsed
}

func parseMovie(cleanPath, stem string, dirs []string, extIdentity string) ParsedMedia {
	working := strings.TrimSpace(stem)
	partIdx := 0

	// Extract trailing bracket tags and trailing multi-part suffix in either order:
	// e.g. "Movie (2024) - CD1 [1080p]" or "Movie (2024) [1080p] - Part 2".
	working, partIdx = stripTrailingPart(working)

	var titlePart string
	var versionPart string
	var year int16

	// Use the last parenthesized/bracketed year so titles like "2001 (1968)" resolve cleanly.
	yStart, yEnd, yVal, hasYear := findLastParenYear(working)
	if !hasYear {
		yStart, yEnd, yVal, hasYear = findBareYearFast(working)
	}
	if hasYear {
		titlePart = working[:yStart]
		year = yVal
		after, p2 := stripTrailingPart(working[yEnd:])
		if partIdx == 0 && p2 > 0 {
			partIdx = p2
		}
		versionPart = cleanVersionLabel(after)
	} else {
		// Extract bracketed tags such as "[4K REMUX]" before splitting on " - ".
		var bracketTags []string
		stripped, bracketTags := extractBracketTags(working, bracketTags)
		stripped, p2 := stripTrailingPart(strings.TrimSpace(stripped))
		if partIdx == 0 && p2 > 0 {
			partIdx = p2
		}

		// If the filename uses "Title - Version" format, split when the suffix looks
		// like a version/edition label or matches the parent folder name.
		titlePart = stripped
		if dashIdx := strings.Index(stripped, " - "); dashIdx > 0 {
			left := strings.TrimSpace(stripped[:dashIdx])
			right := strings.TrimSpace(stripped[dashIdx+3:])
			if right != "" && (looksLikeVersion(right) || parentMatchesTitle(dirs, left)) {
				titlePart = left
				versionPart = cleanVersionLabel(right)
			}
		}
		if len(bracketTags) > 0 {
			joined := cleanVersionLabel(strings.Join(bracketTags, " "))
			if versionPart == "" {
				versionPart = joined
			} else if joined != "" {
				versionPart = versionPart + " " + joined
			}
		}
	}

	// Inherit release year from immediate parent directory if absent from filename.
	if year == 0 && len(dirs) > 0 {
		if py := extractYearFromDir(dirs[len(dirs)-1]); py > 0 {
			year = py
		}
	}

	title := cleanDisplayTitle(titlePart)
	if title == "" && len(dirs) > 0 {
		dirTitle, dirYear := splitTitleAndYear(dirs[len(dirs)-1])
		title = cleanDisplayTitle(dirTitle)
		if year == 0 && dirYear > 0 {
			year = dirYear
		}
	}
	if title == "" {
		title = cleanDisplayTitle(stem)
	}
	if versionPart == "" {
		versionPart = DefaultVersionLabel
	}

	var canonicalKey string
	if extIdentity != "" {
		canonicalKey = "movie:" + extIdentity
	} else {
		slug := slugify(title)
		if slug == "" {
			slug = slugify(cleanPath)
		}
		if year > 0 {
			var buf [128]byte
			b := append(buf[:0], "movie:"...)
			b = append(b, slug...)
			b = append(b, ':')
			b = strconv.AppendInt(b, int64(year), 10)
			canonicalKey = string(b)
		} else {
			canonicalKey = "movie:" + slug
		}
	}

	return ParsedMedia{
		RelPath:        cleanPath,
		Kind:           ItemKindMovie,
		Title:          title,
		SortTitle:      makeSortTitle(title),
		ReleaseYear:    year,
		VersionLabel:   versionPart,
		PartIndex:      partIdx,
		CanonicalKey:   canonicalKey,
		OrderingScheme: DefaultOrderingScheme,
	}
}

func tryParseEpisode(cleanPath, stem string, dirs []string, extIdentity string) (ParsedMedia, bool) {
	if matchSeasonEpisode(stem) || matchAltSeasonEpisode(stem) ||
		matchVerboseEpisode(stem) || matchDateEpisode(stem) {
		return parseEpisode(cleanPath, stem, dirs, false, extIdentity), true
	}
	stripped, hasSubGroup := stripLeadingSubGroup(stem)
	if hasSubGroup {
		if _, _, _, ok := matchAnimeAbsEpisode(stripped); ok {
			return parseEpisode(cleanPath, stem, dirs, false, extIdentity), true
		}
	}
	if _, ok := seasonFromDirs(dirs); ok {
		if hasByteFoldASCII(stem, 'e') && reEpisodeOnly.MatchString(stem) {
			return parseEpisode(cleanPath, stem, dirs, false, extIdentity), true
		}
		if _, _, _, ok := matchAnimeAbsEpisode(stripped); ok {
			return parseEpisode(cleanPath, stem, dirs, false, extIdentity), true
		}
	}
	return ParsedMedia{}, false
}

func parseEpisode(cleanPath, stem string, dirs []string, forceEpisode bool, extIdentity string) ParsedMedia {
	working, partIdx := stripTrailingPart(strings.TrimSpace(stem))
	working, _ = stripLeadingSubGroup(working)

	epMatch, matched := matchEpisodePattern(working)
	seasonNum := epMatch.seasonNum
	hasSeason := epMatch.hasSeason
	epNum := epMatch.epNum
	endEpNum := epMatch.endEpNum
	airDate := epMatch.airDate

	// Determine series directory and season directory from path hierarchy.
	dirSeason, hasDirSeason := seasonFromDirs(dirs)
	if hasDirSeason && (!hasSeason || airDate != "") {
		seasonNum = dirSeason
		hasSeason = true
	}

	var seriesDirRaw string
	if hasDirSeason && len(dirs) >= 2 {
		seriesDirRaw = dirs[len(dirs)-2]
	} else if !hasDirSeason && len(dirs) >= 1 {
		seriesDirRaw = dirs[len(dirs)-1]
	}

	var seriesTitle string
	var releaseYear int16
	if seriesDirRaw != "" {
		dt, dy := splitTitleAndYear(seriesDirRaw)
		seriesTitle = cleanDisplayTitle(dt)
		releaseYear = dy
	}

	prefixTitle, prefixYear := splitTitleAndYear(epMatch.beforeMatch)
	if seriesTitle == "" {
		seriesTitle = cleanDisplayTitle(prefixTitle)
	}
	if releaseYear == 0 && prefixYear > 0 {
		releaseYear = prefixYear
	}
	if seriesTitle == "" {
		seriesTitle = cleanDisplayTitle(working)
	}

	// Extract bracket tags and version suffixes from afterMatch to isolate episode title.
	epTitle, versionLabel := splitEpisodeTitleAndVersion(epMatch.afterMatch)
	if !matched && forceEpisode {
		if epTitle == "" {
			epTitle = cleanDisplayTitle(working)
		}
		if !hasSeason {
			seasonNum = 1
			hasSeason = true
		}
	}
	if epTitle == "" {
		switch {
		case airDate != "":
			epTitle = airDate
		case epNum > 0:
			epTitle = formatEpisodeTitle(epNum)
		default:
			epTitle = cleanDisplayTitle(working)
		}
	}
	if versionLabel == "" {
		versionLabel = DefaultVersionLabel
	}
	if !hasSeason {
		seasonNum = 1
		hasSeason = true
	}

	seriesIdentity := extIdentity
	if seriesIdentity == "" {
		seriesSlug := slugify(seriesTitle)
		if seriesSlug == "" {
			seriesSlug = slugify(cleanPath)
		}
		if releaseYear > 0 {
			var buf [128]byte
			b := append(buf[:0], seriesSlug...)
			b = append(b, ':')
			b = strconv.AppendInt(b, int64(releaseYear), 10)
			seriesIdentity = string(b)
		} else {
			seriesIdentity = seriesSlug
		}
	}

	seriesKey := "series:" + seriesIdentity
	seasonTitle := formatSeasonTitle(seasonNum)
	seasonKey := formatSeasonCanonicalKey(seriesIdentity, seasonNum)
	epKey := formatEpisodeCanonicalKey(seriesIdentity, airDate, seasonNum, epNum, epTitle)

	return ParsedMedia{
		RelPath:            cleanPath,
		Kind:               ItemKindEpisode,
		Title:              epTitle,
		SortTitle:          makeSortTitle(epTitle),
		ReleaseYear:        releaseYear,
		VersionLabel:       versionLabel,
		PartIndex:          partIdx,
		CanonicalKey:       epKey,
		OrderingScheme:     DefaultOrderingScheme,
		SeriesTitle:        seriesTitle,
		SeriesSortTitle:    makeSortTitle(seriesTitle),
		SeriesCanonicalKey: seriesKey,
		SeasonNumber:       seasonNum,
		HasSeason:          hasSeason,
		SeasonTitle:        seasonTitle,
		SeasonCanonicalKey: seasonKey,
		EpisodeNumber:      epNum,
		EndEpisodeNumber:   endEpNum,
		AirDate:            airDate,
	}
}

func parseTrack(cleanPath, stem string, dirs []string) ParsedMedia {
	working := strings.TrimSpace(stem)
	var discNum, trackNum int
	titleRaw := working

	if m := reTrackPrefix.FindStringSubmatch(working); m != nil {
		if m[1] != "" {
			discNum, _ = strconv.Atoi(m[1])
		}
		trackNum, _ = strconv.Atoi(m[2])
		titleRaw = m[3]
	}

	var artistName, albumTitle string
	var year int16
	if len(dirs) >= 1 {
		alRaw, y := splitTitleAndYear(dirs[len(dirs)-1])
		albumTitle = cleanDisplayTitle(alRaw)
		year = y
	}
	if len(dirs) >= 2 {
		artistName = cleanDisplayTitle(dirs[len(dirs)-2])
	}

	title := cleanDisplayTitle(titleRaw)
	if title == "" {
		title = cleanDisplayTitle(stem)
	}

	var albumKey string
	if albumTitle != "" {
		aSlug := slugify(albumTitle)
		if artistName != "" {
			albumKey = fmt.Sprintf("album:%s:%s", slugify(artistName), aSlug)
		} else {
			albumKey = "album:" + aSlug
		}
		if year > 0 {
			albumKey = fmt.Sprintf("%s:%d", albumKey, year)
		}
	}

	trackSlug := slugify(title)
	if trackSlug == "" {
		trackSlug = slugify(cleanPath)
	}
	var canonicalKey string
	switch {
	case albumKey != "" && trackNum > 0:
		canonicalKey = fmt.Sprintf("track:%s:d%02dt%02d:%s", strings.TrimPrefix(albumKey, "album:"), discNum, trackNum, trackSlug)
	case albumKey != "":
		canonicalKey = fmt.Sprintf("track:%s:%s", strings.TrimPrefix(albumKey, "album:"), trackSlug)
	default:
		canonicalKey = "track:" + trackSlug
	}

	return ParsedMedia{
		RelPath:           cleanPath,
		Kind:              ItemKindTrack,
		Title:             title,
		SortTitle:         makeSortTitle(title),
		ReleaseYear:       year,
		VersionLabel:      DefaultVersionLabel,
		CanonicalKey:      canonicalKey,
		OrderingScheme:    DefaultOrderingScheme,
		ArtistName:        artistName,
		AlbumTitle:        albumTitle,
		AlbumSortTitle:    makeSortTitle(albumTitle),
		AlbumCanonicalKey: albumKey,
		DiscNumber:        discNum,
		TrackNumber:       trackNum,
	}
}

func appendTwoDigits(dst []byte, n int) []byte {
	if n >= 0 && n < 10 {
		return append(dst, '0', byte('0'+n))
	}
	return strconv.AppendInt(dst, int64(n), 10)
}

func formatSeasonTitle(seasonNum int) string {
	if seasonNum == 0 {
		return "Specials"
	}
	var buf [24]byte
	b := append(buf[:0], "Season "...)
	b = strconv.AppendInt(b, int64(seasonNum), 10)
	return string(b)
}

func formatSeasonSortTitle(seasonNum int) string {
	var buf [24]byte
	b := append(buf[:0], "Season "...)
	if seasonNum >= 0 && seasonNum < 10000 {
		b = append(b,
			byte('0'+(seasonNum/1000)%10),
			byte('0'+(seasonNum/100)%10),
			byte('0'+(seasonNum/10)%10),
			byte('0'+seasonNum%10),
		)
	} else {
		b = strconv.AppendInt(b, int64(seasonNum), 10)
	}
	return string(b)
}

func formatEpisodeTitle(epNum int) string {
	var buf [24]byte
	b := append(buf[:0], "Episode "...)
	b = strconv.AppendInt(b, int64(epNum), 10)
	return string(b)
}

func formatSeasonCanonicalKey(seriesIdentity string, seasonNum int) string {
	var buf [128]byte
	b := append(buf[:0], "season:"...)
	b = append(b, seriesIdentity...)
	b = append(b, ":s"...)
	b = appendTwoDigits(b, seasonNum)
	return string(b)
}

func formatEpisodeCanonicalKey(seriesIdentity, airDate string, seasonNum, epNum int, epTitle string) string {
	var buf [160]byte
	b := append(buf[:0], "episode:"...)
	b = append(b, seriesIdentity...)
	switch {
	case airDate != "":
		b = append(b, ':')
		b = append(b, airDate...)
	case epNum > 0:
		b = append(b, ":s"...)
		b = appendTwoDigits(b, seasonNum)
		b = append(b, 'e')
		b = appendTwoDigits(b, epNum)
	default:
		b = append(b, ":s"...)
		b = appendTwoDigits(b, seasonNum)
		b = append(b, ':')
		b = append(b, slugify(epTitle)...)
	}
	return string(b)
}

func cleanDisplayTitle(s string) string {
	s = trimSeparators(s)
	if s == "" {
		return ""
	}
	// Replace underscores universally; replace dots when the string has no spaces
	// (typical scene-style filenames such as "Dune.Part.Two").
	if strings.IndexByte(s, '_') >= 0 {
		s = strings.ReplaceAll(s, "_", " ")
	}
	if strings.IndexByte(s, ' ') < 0 && strings.IndexByte(s, '.') >= 0 {
		s = strings.ReplaceAll(s, ".", " ")
	}
	return collapseSpaces(trimSeparators(s))
}

func cleanVersionLabel(s string) string {
	s = trimSeparators(s)
	if s == "" {
		return ""
	}
	// Remove wrapping brackets or parentheses while keeping inner content.
	if strings.ContainsAny(s, "[]()_") {
		s = versionLabelReplacer.Replace(s)
	}
	if strings.IndexByte(s, ' ') < 0 && strings.IndexByte(s, '.') >= 0 {
		s = strings.ReplaceAll(s, ".", " ")
	}
	return collapseSpaces(trimSeparators(s))
}

func trimSeparators(s string) string {
	return strings.Trim(s, " \t\r\n._-–—")
}

func collapseSpaces(s string) string {
	if s == "" {
		return ""
	}
	// Fast path: already normalized single-ASCII-space string with no leading/trailing
	// whitespace, tabs, newlines, or consecutive spaces.
	needsCollapse := false
	prevSpace := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 {
			needsCollapse = true
			break
		}
		if c == ' ' {
			if prevSpace {
				needsCollapse = true
				break
			}
			prevSpace = true
		} else if c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f' {
			needsCollapse = true
			break
		} else {
			prevSpace = false
		}
	}
	if !needsCollapse && !prevSpace {
		return s
	}
	return strings.Join(strings.Fields(s), " ")
}

func collapseSpacesBytes(src []byte) string {
	if len(src) == 0 {
		return ""
	}
	// Fast ASCII collapse in-place into src without intermediate string allocations.
	out := src[:0]
	prevSpace := true
	for i := 0; i < len(src); i++ {
		c := src[i]
		if c >= 0x80 {
			var b strings.Builder
			b.Grow(len(out) + len(src) - i)
			b.Write(out)
			b.Write(src[i:])
			return strings.Join(strings.Fields(b.String()), " ")
		}
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f' {
			if !prevSpace {
				out = append(out, ' ')
				prevSpace = true
			}
		} else {
			out = append(out, c)
			prevSpace = false
		}
	}
	if len(out) > 0 && out[len(out)-1] == ' ' {
		out = out[:len(out)-1]
	}
	return string(out)
}

func makeSortTitle(title string) string {
	t := strings.TrimSpace(title)
	switch {
	case len(t) > 4 && hasPrefixFoldASCII(t, "the "):
		return strings.TrimSpace(t[4:])
	case len(t) > 3 && hasPrefixFoldASCII(t, "an "):
		return strings.TrimSpace(t[3:])
	case len(t) > 2 && hasPrefixFoldASCII(t, "a "):
		return strings.TrimSpace(t[2:])
	default:
		return t
	}
}

func slugify(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var stackBuf [128]byte
	var buf []byte
	if len(s) <= len(stackBuf) {
		buf = stackBuf[:0]
	} else {
		buf = make([]byte, 0, len(s))
	}
	lastDash := true
	for i := 0; i < len(s); {
		c := s[i]
		if c < 0x80 {
			switch {
			case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
				buf = append(buf, c)
				lastDash = false
			case c >= 'A' && c <= 'Z':
				buf = append(buf, c+('a'-'A'))
				lastDash = false
			default:
				if !lastDash {
					buf = append(buf, '-')
					lastDash = true
				}
			}
			i++
			continue
		}
		// Non-ASCII rune fallback.
		var b strings.Builder
		b.Grow(len(s))
		b.Write(buf)
		for _, r := range s[i:] {
			lr := unicode.ToLower(r)
			if unicode.IsLetter(lr) || unicode.IsDigit(lr) {
				b.WriteRune(lr)
				lastDash = false
			} else if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
		out := b.String()
		if len(out) > 0 && out[len(out)-1] == '-' {
			out = out[:len(out)-1]
		}
		return out
	}
	if len(buf) > 0 && buf[len(buf)-1] == '-' {
		buf = buf[:len(buf)-1]
	}
	return string(buf)
}
