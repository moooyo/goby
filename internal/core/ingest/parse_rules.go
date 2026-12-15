package ingest

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	reSeasonDir          = regexp.MustCompile(`(?i)^(?:season[\s._\-]*|s)(\d{1,3})$`)
	reSeasonEpisode      = regexp.MustCompile(`(?i)(?:^|[\s._\-\(\[])s(\d{1,3})[\s._\-]*e(\d{1,4})((?:[\s._\-]*e\d{1,4})+|-e?\d{1,3})?(?:$|[\s._\-\)\]])`)
	reAltSeasonEpisode   = regexp.MustCompile(`(?i)(?:^|[\s._\-\(\[])(\d{1,2})x(\d{1,3})((?:-\d{1,2}x\d{1,3})+|-?\d{1,3})?(?:$|[\s._\-\)\]])`)
	reVerboseEpisode     = regexp.MustCompile(`(?i)season[\s._\-]*(\d{1,3})[\s._\-]+(?:episode|ep\.?)[\s._\-]*(\d{1,4})`)
	reDateEpisode        = regexp.MustCompile(`(?:^|[\s._\-\(\[])((?:19|20)\d{2})[\._\-](0[1-9]|1[0-2])[\._\-](0[1-9]|[12]\d|3[01])(?:$|[\s._\-\)\]])`)
	reEpisodeOnly        = regexp.MustCompile(`(?i)(?:^|[\s._\-])(?:e|ep\.?|episode[\s._\-]*)(\d{1,4})(?:$|[\s._\-])`)
	reAnimeAbsEpisode    = regexp.MustCompile(`(?i)\s+-\s+(\d{1,4})(?:v\d+)?(\s*[\[\(]|\s+-\s+|\s+|$)`)
	reEndEpNum           = regexp.MustCompile(`(\d{1,4})`)
	reTrailingPart       = regexp.MustCompile(`(?i)[\s._\-]+(?:cd|disc|disk|dvd|part|pt)[\s._\-]*(\d{1,2})$`)
	reBracketedTag       = regexp.MustCompile(`\[([^\[\]]+)\]`)
	reParenTag           = regexp.MustCompile(`\(([^\(\)]+)\)`)
	reTrackPrefix        = regexp.MustCompile(`^(?:(\d{1,2})[\-])?(\d{1,3})(?:[\s._\-]+)(.+)$`)
	versionLabelReplacer = strings.NewReplacer("[", " ", "]", " ", "(", " ", ")", " ", "_", " ")
)

// externalIDPriority defines the canonical provider precedence order when
// deriving deterministic Stage-1 canonical keys from filename/directory tags.
var externalIDPriority = []string{"tmdb", "imdb", "tvdb", "anidb"}

// ExternalCanonicalKey returns a deterministic canonical identity key derived
// from the highest-priority provider ID in externalIDs (priority: tmdb, imdb,
// tvdb, anidb), such as "movie:ext:tmdb:129" or "series:ext:tvdb:81189".
// Returns ("", false) when kind is empty or no supported external ID is present.
func ExternalCanonicalKey(kind string, externalIDs map[string]string) (string, bool) {
	k := strings.ToLower(strings.TrimSpace(kind))
	if k == "" || len(externalIDs) == 0 {
		return "", false
	}
	extIdent, ok := formatExtIdentity(externalIDs)
	if !ok {
		return "", false
	}
	return k + ":" + extIdent, true
}

func formatExtIdentity(externalIDs map[string]string) (string, bool) {
	if len(externalIDs) == 0 {
		return "", false
	}
	for _, provider := range externalIDPriority {
		id := strings.TrimSpace(externalIDs[provider])
		if id == "" {
			continue
		}
		if provider == "imdb" {
			id = strings.ToLower(id)
		}
		var buf [64]byte
		b := append(buf[:0], "ext:"...)
		b = append(b, provider...)
		b = append(b, ':')
		b = append(b, id...)
		return string(b), true
	}
	return "", false
}

func matchProviderIDTagAt(s string, start int) (provider, id string, end int, ok bool) {
	n := len(s)
	p := start + 1
	for p < n && isRE2Space(s[p]) {
		p++
	}
	if p+5 > n {
		return "", "", 0, false
	}
	for _, cand := range externalIDPriority {
		if hasPrefixFoldASCII(s[p:], cand) {
			provider = cand
			p += len(cand)
			break
		}
	}
	if provider == "" {
		return "", "", 0, false
	}
	if p+2 <= n && hasPrefixFoldASCII(s[p:], "id") {
		p += 2
	}
	for p < n && isRE2Space(s[p]) {
		p++
	}
	if p >= n || (s[p] != '-' && s[p] != ':' && s[p] != '=') {
		return "", "", 0, false
	}
	p++
	for p < n && isRE2Space(s[p]) {
		p++
	}
	valStart := p
	if p+2 <= n && (s[p] == 't' || s[p] == 'T') && (s[p+1] == 't' || s[p+1] == 'T') {
		p += 2
	}
	digitStart := p
	for p < n && s[p] >= '0' && s[p] <= '9' {
		p++
	}
	if p == digitStart {
		return "", "", 0, false
	}
	valEnd := p
	for p < n && isRE2Space(s[p]) {
		p++
	}
	if p >= n || (s[p] != '}' && s[p] != ']' && s[p] != ')') {
		return "", "", 0, false
	}
	id = s[valStart:valEnd]
	if provider == "imdb" && (id[0] == 'T' || (len(id) > 1 && id[1] == 'T')) {
		id = strings.ToLower(id)
	}
	return provider, id, p + 1, true
}

func extractAndStripProviderIDs(s string, dst map[string]string) (string, map[string]string) {
	// All supported provider tags (tmdb, imdb, tvdb, anidb) are wrapped in
	// brackets/parens/braces and contain the letter 'b'/'B'.
	if !strings.ContainsAny(s, "{[(") || !hasByteFoldASCII(s, 'b') {
		return s, dst
	}
	var stackBuf [256]byte
	var buf []byte
	lastCopied := 0
	matchedAny := false

	for i := 0; i < len(s); {
		c := s[i]
		if c == '{' || c == '[' || c == '(' {
			if provider, id, end, ok := matchProviderIDTagAt(s, i); ok {
				if dst == nil {
					dst = make(map[string]string, 2)
				}
				dst[provider] = id
				if !matchedAny {
					buf = stackBuf[:0]
					matchedAny = true
				}
				buf = append(buf, s[lastCopied:i]...)
				buf = append(buf, ' ')
				lastCopied = end
				i = end
				continue
			}
		}
		i++
	}
	if !matchedAny {
		return s, dst
	}
	buf = append(buf, s[lastCopied:]...)
	return collapseSpacesBytes(buf), dst
}

func parseFourDigitYear(s string, pos int) (int16, bool) {
	d0, d1, d2, d3 := s[pos], s[pos+1], s[pos+2], s[pos+3]
	if !((d0 == '1' && d1 == '9') || (d0 == '2' && d1 == '0')) {
		return 0, false
	}
	if d2 < '0' || d2 > '9' || d3 < '0' || d3 > '9' {
		return 0, false
	}
	return int16(d0-'0')*1000 + int16(d1-'0')*100 + int16(d2-'0')*10 + int16(d3-'0'), true
}

// findLastParenYear finds the last parenthesized/bracketed 4-digit year in s
// matching [\(\[]((?:19|20)\d{2})[\)\]] without invoking regexp.
func findLastParenYear(s string) (start, end int, year int16, ok bool) {
	if len(s) < 6 {
		return 0, 0, 0, false
	}
	for i := len(s) - 6; i >= 0; i-- {
		if (s[i] != '(' && s[i] != '[') || (s[i+5] != ')' && s[i+5] != ']') {
			continue
		}
		if y, valid := parseFourDigitYear(s, i+1); valid {
			return i, i + 6, y, true
		}
	}
	return 0, 0, 0, false
}

func isBareYearSep(b byte) bool {
	return b == ' ' || b == '\t' || b == '.' || b == '_' || b == '-'
}

var processStartMaxBareYear = time.Now().Year() + 2

func isAcceptableBareYear(y int) bool {
	if y < 1900 {
		return false
	}
	if y <= processStartMaxBareYear {
		return true
	}
	return y <= time.Now().Year()+2
}

func findBareYearFast(s string) (matchStart, matchEnd int, year int16, ok bool) {
	if len(s) < 5 {
		return 0, 0, 0, false
	}
	type bareYearCand struct {
		start int
		end   int
		year  int16
	}
	var stackCands [8]bareYearCand
	cands := stackCands[:0]

	for i := 1; i+4 <= len(s); i++ {
		if !isBareYearSep(s[i-1]) {
			continue
		}
		y, valid := parseFourDigitYear(s, i)
		if !valid {
			continue
		}
		end := i + 4
		if end < len(s) && !isBareYearSep(s[end]) {
			continue
		}
		cands = append(cands, bareYearCand{start: i - 1, end: end, year: y})
		i = end // skip past this 4-digit year (next loop i++ moves past trailing sep)
	}
	if len(cands) == 0 {
		return 0, 0, 0, false
	}
	for i := len(cands) - 1; i >= 0; i-- {
		c := cands[i]
		// Do not consume a year at the very beginning of the title (e.g. "2001 A Space Odyssey").
		if strings.TrimSpace(s[:c.start]) == "" {
			continue
		}
		if !isAcceptableBareYear(int(c.year)) {
			continue
		}
		after := trimSeparators(s[c.end:])
		// Accept a bare year when followed by quality/edition tokens (e.g. "Dune.2021.2160p.WEB-DL")
		// or when it is a trailing release year following an embedded title year
		// (e.g. "Wonder.Woman.1984.2020" or "Blade.Runner.2049.2017").
		// Title-only names ending in a bare year (e.g. "Wonder.Woman.1984.mkv") keep the year in the title.
		if after != "" && looksLikeVersion(after) {
			return c.start, c.end, c.year, true
		}
		if after == "" && len(cands) >= 2 && i == len(cands)-1 {
			return c.start, c.end, c.year, true
		}
	}
	return 0, 0, 0, false
}

func extractYearFromDir(dirName string) int16 {
	_, y := splitTitleAndYear(dirName)
	return y
}

func splitTitleAndYear(s string) (string, int16) {
	trimmed := strings.TrimSpace(s)
	if start, _, y, ok := findLastParenYear(trimmed); ok {
		return strings.TrimSpace(trimmed[:start]), y
	}
	return trimmed, 0
}

func stripTrailingPart(s string) (string, int) {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) < 4 {
		return trimmed, 0
	}
	last := trimmed[len(trimmed)-1]
	if last < '0' || last > '9' {
		return trimmed, 0
	}
	if m := reTrailingPart.FindStringSubmatchIndex(trimmed); m != nil {
		idx, err := strconv.Atoi(trimmed[m[2]:m[3]])
		if err == nil && idx > 0 {
			return strings.TrimSpace(trimmed[:m[0]]), idx
		}
	}
	return trimmed, 0
}

func extractBracketTags(s string, dst []string) (string, []string) {
	if strings.IndexByte(s, '[') < 0 {
		return s, dst
	}
	cleaned := reBracketedTag.ReplaceAllStringFunc(s, func(match string) string {
		inner := strings.TrimSpace(match[1 : len(match)-1])
		if inner != "" {
			dst = append(dst, inner)
		}
		return " "
	})
	return cleaned, dst
}

func isEpMidSep(b byte) bool {
	return isRE2Space(b) || b == '.' || b == '_' || b == '-'
}

func isEpOpenDelim(b byte) bool {
	return isEpMidSep(b) || b == '(' || b == '['
}

func isEpCloseDelim(b byte) bool {
	return isEpMidSep(b) || b == ')' || b == ']'
}

func parseSmallASCIIInt(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		n = n*10 + int(s[i]-'0')
	}
	return n
}

func seasonFromDirName(dirName string) (int, bool) {
	last := strings.TrimSpace(dirName)
	if last == "" {
		return 0, false
	}
	if hasNonASCII(last) {
		if strings.EqualFold(last, "specials") {
			return 0, true
		}
		if m := reSeasonDir.FindStringSubmatch(last); m != nil {
			n, err := strconv.Atoi(m[1])
			if err == nil {
				return n, true
			}
		}
		return 0, false
	}
	if equalFoldASCII(last, "specials") {
		return 0, true
	}
	if last[0] != 's' && last[0] != 'S' {
		return 0, false
	}
	p := 1
	if len(last) > 6 && hasPrefixFoldASCII(last, "season") {
		p = 6
		for p < len(last) && isEpMidSep(last[p]) {
			p++
		}
	}
	digits := len(last) - p
	if digits < 1 || digits > 3 {
		return 0, false
	}
	n := 0
	for i := p; i < len(last); i++ {
		c := last[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
	}
	return n, true
}

func seasonFromDirs(dirs []string) (int, bool) {
	if len(dirs) == 0 {
		return 0, false
	}
	return seasonFromDirName(dirs[len(dirs)-1])
}

// findSeasonEpisode matches reSeasonEpisode without regexp backtracking on ASCII strings,
// falling back to reSeasonEpisode when non-ASCII Unicode folding may apply (e.g. U+017F 'ſ').
func findSeasonEpisode(s string) (matchStart, matchEnd, seasonNum, epNum int, extra string, ok bool) {
	if !hasByteFoldASCII(s, 'e') {
		return 0, 0, 0, 0, "", false
	}
	if hasNonASCII(s) {
		loc := reSeasonEpisode.FindStringSubmatchIndex(s)
		if loc == nil {
			return 0, 0, 0, 0, "", false
		}
		sn, _ := strconv.Atoi(s[loc[2]:loc[3]])
		en, _ := strconv.Atoi(s[loc[4]:loc[5]])
		var ex string
		if loc[6] >= 0 && loc[7] > loc[6] {
			ex = s[loc[6]:loc[7]]
		}
		return loc[0], loc[1], sn, en, ex, true
	}

	n := len(s)
	for i := 0; i+3 < n; i++ {
		c := s[i]
		if c != 's' && c != 'S' {
			continue
		}
		if i > 0 && !isEpOpenDelim(s[i-1]) {
			continue
		}
		p := i + 1
		sStart := p
		for p < n && p-sStart < 3 && s[p] >= '0' && s[p] <= '9' {
			p++
		}
		if p == sStart {
			continue
		}
		sEnd := p
		for p < n && isEpMidSep(s[p]) {
			p++
		}
		if p >= n || (s[p] != 'e' && s[p] != 'E') {
			continue
		}
		p++
		eStart := p
		for p < n && p-eStart < 4 && s[p] >= '0' && s[p] <= '9' {
			p++
		}
		if p == eStart {
			continue
		}
		eEnd := p

		// Evaluate optional group 3: ((?:[\s._\-]*e\d{1,4})+|-e?\d{1,3})? followed by ($|[\s._\-\)\]]).
		extraEnd := -1
		// Branch 1: (?:[\s._\-]*e\d{1,4})+ (greedy, longest valid ending at close boundary).
		q := eEnd
		for {
			r := q
			for r < n && isEpMidSep(s[r]) {
				r++
			}
			if r >= n || (s[r] != 'e' && s[r] != 'E') {
				break
			}
			r++
			dStart := r
			for r < n && r-dStart < 4 && s[r] >= '0' && s[r] <= '9' {
				r++
			}
			if r == dStart {
				break
			}
			q = r
			if q == n || isEpCloseDelim(s[q]) {
				extraEnd = q
			}
		}

		// Branch 2: -e?\d{1,3}
		if extraEnd < 0 && eEnd < n && s[eEnd] == '-' {
			r := eEnd + 1
			if r < n && (s[r] == 'e' || s[r] == 'E') {
				r++
			}
			dStart := r
			for r < n && r-dStart < 3 && s[r] >= '0' && s[r] <= '9' {
				r++
			}
			if r > dStart && (r == n || isEpCloseDelim(s[r])) {
				extraEnd = r
			}
		}

		var endPos int
		if extraEnd > eEnd {
			endPos = extraEnd
			extra = s[eEnd:extraEnd]
		} else if eEnd == n || isEpCloseDelim(s[eEnd]) {
			endPos = eEnd
		} else {
			continue
		}

		mStart := i
		if i > 0 {
			mStart = i - 1
		}
		mEnd := endPos
		if endPos < n {
			mEnd = endPos + 1
		}
		return mStart, mEnd, parseSmallASCIIInt(s[sStart:sEnd]), parseSmallASCIIInt(s[eStart:eEnd]), extra, true
	}
	return 0, 0, 0, 0, "", false
}

func matchSeasonEpisode(s string) bool {
	_, _, _, _, _, ok := findSeasonEpisode(s)
	return ok
}

func matchAltSeasonEpisode(s string) bool {
	return hasByteFoldASCII(s, 'x') && reAltSeasonEpisode.MatchString(s)
}

func matchVerboseEpisode(s string) bool {
	return hasByteFoldASCII(s, 'e') && reVerboseEpisode.MatchString(s)
}

func matchDateEpisode(s string) bool {
	return (strings.IndexByte(s, '1') >= 0 || strings.IndexByte(s, '2') >= 0) && reDateEpisode.MatchString(s)
}

func stripLeadingSubGroup(s string) (string, bool) {
	trimmed := strings.TrimLeft(s, " \t\n\f\r")
	if len(trimmed) < 3 || trimmed[0] != '[' {
		return s, false
	}
	closeIdx := strings.IndexByte(trimmed[1:], ']')
	if closeIdx <= 0 {
		return s, false
	}
	innerRaw := trimmed[1 : 1+closeIdx]
	if strings.IndexByte(innerRaw, '[') >= 0 {
		return s, false
	}
	inner := strings.TrimSpace(innerRaw)
	rest := strings.TrimSpace(trimmed[2+closeIdx:])
	if inner == "" || rest == "" {
		return s, false
	}
	// Do not strip if the bracketed tag itself is an episode marker (e.g. "[S01E01]").
	if matchSeasonEpisode(inner) || matchAltSeasonEpisode(inner) || matchDateEpisode(inner) {
		return s, false
	}
	return rest, true
}

func matchAnimeAbsEpisode(s string) (epNum int, beforeMatch, afterMatch string, ok bool) {
	if strings.IndexByte(s, '-') < 0 {
		return 0, "", "", false
	}
	loc := reAnimeAbsEpisode.FindStringSubmatchIndex(s)
	if loc == nil {
		return 0, "", "", false
	}
	n, err := strconv.Atoi(s[loc[2]:loc[3]])
	if err != nil || n <= 0 || (n >= 1900 && n <= 2099) {
		return 0, "", "", false
	}
	before := strings.TrimSpace(s[:loc[0]])
	if before == "" {
		return 0, "", "", false
	}
	return n, before, s[loc[4]:], true
}

func parseMultiEpRange(extra string, startEp int) (endEp int, ok bool) {
	if extra == "" {
		return 0, false
	}
	nums := reEndEpNum.FindAllString(extra, -1)
	if len(nums) == 0 {
		return 0, false
	}
	candEnd, err := strconv.Atoi(nums[len(nums)-1])
	if err != nil || candEnd <= startEp {
		return 0, false
	}
	hasMarker := strings.ContainsAny(extra, "eExX")
	if !hasMarker && candEnd-startEp > 20 {
		return 0, false
	}
	return candEnd, true
}

type episodeMatch struct {
	seasonNum   int
	hasSeason   bool
	epNum       int
	endEpNum    int
	airDate     string
	beforeMatch string
	afterMatch  string
}

func applyMultiEpExtra(m *episodeMatch, extra string) {
	if extra == "" {
		return
	}
	if parsedEnd, ok := parseMultiEpRange(extra, m.epNum); ok {
		m.endEpNum = parsedEnd
	} else {
		m.afterMatch = extra + m.afterMatch
	}
}

func matchEpisodePattern(working string) (episodeMatch, bool) {
	hasE := hasByteFoldASCII(working, 'e')
	if mStart, mEnd, sn, en, extra, ok := findSeasonEpisode(working); ok {
		m := episodeMatch{
			seasonNum:   sn,
			epNum:       en,
			hasSeason:   true,
			beforeMatch: working[:mStart],
			afterMatch:  working[mEnd:],
		}
		applyMultiEpExtra(&m, extra)
		return m, true
	}
	if hasByteFoldASCII(working, 'x') {
		if loc := reAltSeasonEpisode.FindStringSubmatchIndex(working); loc != nil {
			sn, _ := strconv.Atoi(working[loc[2]:loc[3]])
			en, _ := strconv.Atoi(working[loc[4]:loc[5]])
			m := episodeMatch{
				seasonNum:   sn,
				epNum:       en,
				hasSeason:   true,
				beforeMatch: working[:loc[0]],
				afterMatch:  working[loc[1]:],
			}
			if loc[6] >= 0 && loc[7] > loc[6] {
				applyMultiEpExtra(&m, working[loc[6]:loc[7]])
			}
			return m, true
		}
	}
	if hasE {
		if loc := reVerboseEpisode.FindStringSubmatchIndex(working); loc != nil {
			sn, _ := strconv.Atoi(working[loc[2]:loc[3]])
			en, _ := strconv.Atoi(working[loc[4]:loc[5]])
			return episodeMatch{
				seasonNum:   sn,
				epNum:       en,
				hasSeason:   true,
				beforeMatch: working[:loc[0]],
				afterMatch:  working[loc[1]:],
			}, true
		}
	}
	if strings.IndexByte(working, '1') >= 0 || strings.IndexByte(working, '2') >= 0 {
		if loc := reDateEpisode.FindStringSubmatchIndex(working); loc != nil {
			y, _ := strconv.Atoi(working[loc[2]:loc[3]])
			mo, _ := strconv.Atoi(working[loc[4]:loc[5]])
			d, _ := strconv.Atoi(working[loc[6]:loc[7]])
			return episodeMatch{
				airDate:     fmt.Sprintf("%04d-%02d-%02d", y, mo, d),
				seasonNum:   y,
				hasSeason:   true,
				epNum:       mo*100 + d,
				beforeMatch: working[:loc[0]],
				afterMatch:  working[loc[1]:],
			}, true
		}
	}
	if hasE {
		if loc := reEpisodeOnly.FindStringSubmatchIndex(working); loc != nil {
			en, _ := strconv.Atoi(working[loc[2]:loc[3]])
			return episodeMatch{
				epNum:       en,
				beforeMatch: working[:loc[0]],
				afterMatch:  working[loc[1]:],
			}, true
		}
	}
	if n, before, after, ok := matchAnimeAbsEpisode(working); ok {
		return episodeMatch{
			epNum:       n,
			beforeMatch: before,
			afterMatch:  after,
		}, true
	}
	return episodeMatch{}, false
}

func parentMatchesTitle(dirs []string, candidate string) bool {
	if len(dirs) == 0 || candidate == "" {
		return false
	}
	dirTitle, _ := splitTitleAndYear(dirs[len(dirs)-1])
	slug := slugify(dirTitle)
	return slug != "" && slug == slugify(candidate)
}

func matchWordTokenAt(s string, pos int, lowerTok string) bool {
	end := pos + len(lowerTok)
	return end <= len(s) && (end == len(s) || !isASCIIWordChar(s[end])) && equalFoldASCII(s[pos:end], lowerTok)
}

func matchMultiWordTail(s string, pos int, second string) bool {
	for pos < len(s) && isEpMidSep(s[pos]) {
		pos++
	}
	return matchWordTokenAt(s, pos, second)
}

type versionTokenRule struct {
	singleWord bool     // standalone word matches without a following token
	exactSep   byte     // if non-zero (e.g. '-', '.'), require exact byte; otherwise skip isEpMidSep*
	optAposS   bool     // allow optional "'" or "'s" before separator (e.g. "director's cut")
	tails      []string // lowercase second-word candidates
}

var versionTokenRules = func() map[string]versionTokenRule {
	singleWords := []string{
		"2160p", "1080p", "720p", "576p", "480p",
		"4k", "8k", "3d", "uhd", "fhd", "hd", "sd",
		"remux", "bluray", "bdrip", "brrip", "webdl", "webrip",
		"hdtv", "dvdrip", "hdr", "hdr10", "dv", "dovi", "sdr",
		"hevc", "h265", "x265", "h264", "x264", "av1", "vp9",
		"atmos", "truehd", "dts", "ac3", "eac3", "aac", "flac",
		"imax", "extended", "unrated", "theatrical", "remastered",
		"openmatte", "open_matte", "finalcut", "final_cut",
		"specialedition", "special_edition",
		"directorcut", "directorscut", "director_cut", "directors_cut",
	}
	m := make(map[string]versionTokenRule, len(singleWords)+8)
	for _, w := range singleWords {
		m[w] = versionTokenRule{singleWord: true}
	}
	m["blu"] = versionTokenRule{exactSep: '-', tails: []string{"ray"}}
	m["web"] = versionTokenRule{exactSep: '-', tails: []string{"dl"}}
	m["h"] = versionTokenRule{exactSep: '.', tails: []string{"265", "264"}}
	m["open"] = versionTokenRule{tails: []string{"matte"}}
	m["final"] = versionTokenRule{tails: []string{"cut"}}
	m["special"] = versionTokenRule{tails: []string{"edition"}}
	m["director"] = versionTokenRule{optAposS: true, tails: []string{"cut"}}
	m["directors"] = versionTokenRule{tails: []string{"cut"}}
	return m
}()

// findVersionTokenIndex returns the byte offset of the first version/quality/edition
// token matching word boundaries, or -1 if none is present.
func findVersionTokenIndex(s string) int {
	n := len(s)
	var wordBuf [16]byte
	for i := 0; i < n; {
		if !isASCIIWordChar(s[i]) {
			i++
			continue
		}
		start := i
		wlen := 0
		for i < n && isASCIIWordChar(s[i]) {
			if wlen < len(wordBuf) {
				c := s[i]
				if c >= 'A' && c <= 'Z' {
					c += 'a' - 'A'
				}
				wordBuf[wlen] = c
			}
			wlen++
			i++
		}
		if wlen > len(wordBuf) {
			continue
		}
		rule, ok := versionTokenRules[string(wordBuf[:wlen])]
		if !ok {
			continue
		}
		if rule.singleWord {
			return start
		}
		if rule.exactSep != 0 {
			if i < n && s[i] == rule.exactSep {
				for _, tail := range rule.tails {
					if matchWordTokenAt(s, i+1, tail) {
						return start
					}
				}
			}
			continue
		}
		p := i
		if rule.optAposS && p < n && s[p] == '\'' {
			p++
			if p < n && (s[p] == 's' || s[p] == 'S') {
				p++
			}
		}
		for _, tail := range rule.tails {
			if matchMultiWordTail(s, p, tail) {
				return start
			}
		}
	}
	return -1
}

func looksLikeVersion(s string) bool {
	return findVersionTokenIndex(s) >= 0
}

func splitEpisodeTitleAndVersion(after string) (title string, version string) {
	s := strings.TrimSpace(after)
	if s == "" {
		return "", DefaultVersionLabel
	}

	var versionParts []string
	// Extract bracketed tags such as [4K REMUX] or [1080p].
	s, versionParts = extractBracketTags(s, versionParts)
	// Extract parenthesized version tags such as (1080p) or (BD HEVC).
	if strings.IndexByte(s, '(') >= 0 {
		s = reParenTag.ReplaceAllStringFunc(s, func(match string) string {
			inner := strings.TrimSpace(match[1 : len(match)-1])
			if inner != "" && looksLikeVersion(inner) {
				versionParts = append(versionParts, inner)
				return " "
			}
			return match
		})
	}
	s = trimSeparators(s)

	// Handle " - " separated segments (e.g. "Episode Name - 1080p" or "4K").
	if s != "" {
		if strings.Contains(s, " - ") {
			segs := strings.Split(s, " - ")
			var kept []string
			for _, seg := range segs {
				seg = strings.TrimSpace(seg)
				if seg == "" {
					continue
				}
				if looksLikeVersion(seg) {
					versionParts = append(versionParts, seg)
				} else {
					kept = append(kept, seg)
				}
			}
			s = strings.Join(kept, " - ")
		} else if idx := findVersionTokenIndex(s); idx >= 0 {
			if idx == 0 {
				versionParts = append(versionParts, s)
				s = ""
			} else {
				// Scene-style suffix: "Pilot.1080p.WEB-DL" -> title "Pilot", version "1080p WEB-DL".
				before := trimSeparators(s[:idx])
				rest := trimSeparators(s[idx:])
				if rest != "" {
					versionParts = append(versionParts, rest)
					s = before
				}
			}
		}
	}

	title = cleanDisplayTitle(s)
	if len(versionParts) == 1 {
		version = cleanVersionLabel(versionParts[0])
	} else if len(versionParts) > 1 {
		version = cleanVersionLabel(strings.Join(versionParts, " "))
	}
	if version == "" {
		version = DefaultVersionLabel
	}
	return title, version
}
