package subtitle

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// ErrUnsupportedCodec is returned by ToWebVTT when the source subtitle codec
// cannot be converted to WebVTT.
var ErrUnsupportedCodec = errors.New("subtitle: unsupported codec")

// SidecarInfo holds parsed metadata extracted from a sidecar subtitle filename.
type SidecarInfo struct {
	Codec     string // "srt", "ass", "ssa", "vtt"
	Language  string // normalized lowercase ISO-639-1/BCP-47 tag (e.g. "zh", "en", "ja")
	Title     string // human-readable label (e.g. "Simplified Chinese", "English") or descriptor
	IsDefault bool
	IsForced  bool
	IsSDH     bool
}

type langEntry struct {
	code  string
	label string
}

var languageTable = map[string]langEntry{
	// Chinese (Simplified)
	"chs":     {code: "zh", label: "Simplified Chinese"},
	"sc":      {code: "zh", label: "Simplified Chinese"},
	"zh-cn":   {code: "zh", label: "Simplified Chinese"},
	"zh-sg":   {code: "zh", label: "Simplified Chinese"},
	"zh-hans": {code: "zh", label: "Simplified Chinese"},
	"hans":    {code: "zh", label: "Simplified Chinese"},
	"gb":      {code: "zh", label: "Simplified Chinese"},
	"简体":      {code: "zh", label: "Simplified Chinese"},
	"简中":      {code: "zh", label: "Simplified Chinese"},

	// Chinese (Traditional)
	"cht":     {code: "zh", label: "Traditional Chinese"},
	"tc":      {code: "zh", label: "Traditional Chinese"},
	"zh-tw":   {code: "zh", label: "Traditional Chinese"},
	"zh-hk":   {code: "zh", label: "Traditional Chinese"},
	"zh-mo":   {code: "zh", label: "Traditional Chinese"},
	"zh-hant": {code: "zh", label: "Traditional Chinese"},
	"hant":    {code: "zh", label: "Traditional Chinese"},
	"big5":    {code: "zh", label: "Traditional Chinese"},
	"繁体":      {code: "zh", label: "Traditional Chinese"},
	"繁中":      {code: "zh", label: "Traditional Chinese"},

	// Chinese (Generic)
	"zh":      {code: "zh", label: "Chinese"},
	"chi":     {code: "zh", label: "Chinese"},
	"zho":     {code: "zh", label: "Chinese"},
	"cmn":     {code: "zh", label: "Chinese"},
	"chinese": {code: "zh", label: "Chinese"},
	"中文":      {code: "zh", label: "Chinese"},

	// English
	"en":      {code: "en", label: "English"},
	"eng":     {code: "en", label: "English"},
	"en-us":   {code: "en", label: "English"},
	"en-gb":   {code: "en", label: "English"},
	"en-au":   {code: "en", label: "English"},
	"english": {code: "en", label: "English"},

	// Japanese
	"ja":       {code: "ja", label: "Japanese"},
	"jpn":      {code: "ja", label: "Japanese"},
	"jp":       {code: "ja", label: "Japanese"},
	"japanese": {code: "ja", label: "Japanese"},

	// Korean
	"ko":     {code: "ko", label: "Korean"},
	"kor":    {code: "ko", label: "Korean"},
	"kr":     {code: "ko", label: "Korean"},
	"korean": {code: "ko", label: "Korean"},

	// French
	"fr":     {code: "fr", label: "French"},
	"fre":    {code: "fr", label: "French"},
	"fra":    {code: "fr", label: "French"},
	"fr-fr":  {code: "fr", label: "French"},
	"fr-ca":  {code: "fr", label: "French"},
	"french": {code: "fr", label: "French"},

	// Spanish
	"es":      {code: "es", label: "Spanish"},
	"spa":     {code: "es", label: "Spanish"},
	"es-es":   {code: "es", label: "Spanish"},
	"es-mx":   {code: "es", label: "Spanish"},
	"es-419":  {code: "es", label: "Spanish"},
	"spanish": {code: "es", label: "Spanish"},

	// German
	"de":     {code: "de", label: "German"},
	"ger":    {code: "de", label: "German"},
	"deu":    {code: "de", label: "German"},
	"german": {code: "de", label: "German"},

	// Italian
	"it":      {code: "it", label: "Italian"},
	"ita":     {code: "it", label: "Italian"},
	"italian": {code: "it", label: "Italian"},

	// Portuguese
	"pt":         {code: "pt", label: "Portuguese"},
	"por":        {code: "pt", label: "Portuguese"},
	"pt-pt":      {code: "pt", label: "Portuguese"},
	"pt-br":      {code: "pt", label: "Brazilian Portuguese"},
	"portuguese": {code: "pt", label: "Portuguese"},

	// Russian
	"ru":      {code: "ru", label: "Russian"},
	"rus":     {code: "ru", label: "Russian"},
	"russian": {code: "ru", label: "Russian"},

	// Other common languages
	"ar":         {code: "ar", label: "Arabic"},
	"ara":        {code: "ar", label: "Arabic"},
	"arabic":     {code: "ar", label: "Arabic"},
	"nl":         {code: "nl", label: "Dutch"},
	"dut":        {code: "nl", label: "Dutch"},
	"nld":        {code: "nl", label: "Dutch"},
	"dutch":      {code: "nl", label: "Dutch"},
	"pl":         {code: "pl", label: "Polish"},
	"pol":        {code: "pl", label: "Polish"},
	"polish":     {code: "pl", label: "Polish"},
	"tr":         {code: "tr", label: "Turkish"},
	"tur":        {code: "tr", label: "Turkish"},
	"turkish":    {code: "tr", label: "Turkish"},
	"th":         {code: "th", label: "Thai"},
	"tha":        {code: "th", label: "Thai"},
	"thai":       {code: "th", label: "Thai"},
	"vi":         {code: "vi", label: "Vietnamese"},
	"vie":        {code: "vi", label: "Vietnamese"},
	"vietnamese": {code: "vi", label: "Vietnamese"},
	"id":         {code: "id", label: "Indonesian"},
	"ind":        {code: "id", label: "Indonesian"},
	"indonesian": {code: "id", label: "Indonesian"},
	"sv":         {code: "sv", label: "Swedish"},
	"swe":        {code: "sv", label: "Swedish"},
	"swedish":    {code: "sv", label: "Swedish"},
	"no":         {code: "no", label: "Norwegian"},
	"nor":        {code: "no", label: "Norwegian"},
	"nb":         {code: "no", label: "Norwegian"},
	"nob":        {code: "no", label: "Norwegian"},
	"nn":         {code: "no", label: "Norwegian"},
	"nno":        {code: "no", label: "Norwegian"},
	"norwegian":  {code: "no", label: "Norwegian"},
	"da":         {code: "da", label: "Danish"},
	"dan":        {code: "da", label: "Danish"},
	"danish":     {code: "da", label: "Danish"},
	"fi":         {code: "fi", label: "Finnish"},
	"fin":        {code: "fi", label: "Finnish"},
	"finnish":    {code: "fi", label: "Finnish"},
	"cs":         {code: "cs", label: "Czech"},
	"cze":        {code: "cs", label: "Czech"},
	"ces":        {code: "cs", label: "Czech"},
	"czech":      {code: "cs", label: "Czech"},
	"hu":         {code: "hu", label: "Hungarian"},
	"hun":        {code: "hu", label: "Hungarian"},
	"hungarian":  {code: "hu", label: "Hungarian"},
	"hin":        {code: "hi", label: "Hindi"},
	"hi-in":      {code: "hi", label: "Hindi"},
	"hindi":      {code: "hi", label: "Hindi"},
}

// DisplayLanguage returns a human-readable language name for common ISO-639 /
// BCP-47 / subtitle tags (e.g., "eng" -> "English", "chs" -> "Simplified Chinese").
// Returns "" when code is unrecognized.
func DisplayLanguage(code string) string {
	norm := strings.ToLower(strings.TrimSpace(code))
	norm = strings.ReplaceAll(norm, "_", "-")
	if entry, ok := languageTable[norm]; ok {
		return entry.label
	}
	return ""
}

// ParseSidecarFilename extracts codec, normalized language, title, and track
// flags from a sidecar subtitle filename relative to its video mediaPath.
func ParseSidecarFilename(mediaPath, subPath string) SidecarInfo {
	subBase := baseFilename(subPath)
	ext := fileExt(subBase)
	info := SidecarInfo{
		Codec: normalizeCodec(strings.TrimPrefix(ext, ".")),
	}

	subStem := strings.TrimSuffix(subBase, ext)
	suffix := subStem
	if mediaPath != "" {
		mediaBase := baseFilename(mediaPath)
		mediaStem := strings.TrimSuffix(mediaBase, fileExt(mediaBase))
		if mediaStem != "" && len(subStem) >= len(mediaStem) && strings.EqualFold(subStem[:len(mediaStem)], mediaStem) {
			rest := subStem[len(mediaStem):]
			if rest == "" || isTokenBoundary(rest[0]) {
				suffix = rest
			}
		}
	}

	rawTokens := tokenizeSidecarSuffix(suffix)
	var (
		langLabel   string
		descriptors []string
	)

	for _, tok := range rawTokens {
		lower := strings.ToLower(tok)
		if applyFlag(&info, lower) {
			continue
		}
		if entry, ok := languageTable[lower]; ok {
			if info.Language == "" || (info.Language == entry.code && isMoreSpecificLabel(entry.label, langLabel)) {
				info.Language = entry.code
				langLabel = entry.label
			}
			continue
		}
		// Handle bilingual tokens such as "chs&eng" or "sc+en".
		if strings.ContainsAny(lower, "&+") {
			if code, label, ok := parseBilingualToken(lower); ok {
				if info.Language == "" {
					info.Language = code
				}
				if langLabel == "" || isMoreSpecificLabel(label, langLabel) {
					langLabel = label
				}
				continue
			}
		}
		descriptors = append(descriptors, tok)
	}

	desc := strings.Join(descriptors, " ")
	switch {
	case langLabel != "" && desc != "":
		info.Title = langLabel + " (" + desc + ")"
	case langLabel != "":
		info.Title = langLabel
	case desc != "":
		info.Title = desc
	}

	return info
}

func applyFlag(info *SidecarInfo, lower string) bool {
	switch lower {
	case "default", "def":
		info.IsDefault = true
		return true
	case "forced", "force":
		info.IsForced = true
		return true
	case "sdh", "hi", "cc", "hearingimpaired", "hearing-impaired":
		info.IsSDH = true
		return true
	default:
		return false
	}
}

func isMoreSpecificLabel(cand, existing string) bool {
	if existing == "" {
		return true
	}
	if existing == "Chinese" && (cand == "Simplified Chinese" || cand == "Traditional Chinese") {
		return true
	}
	return false
}

func parseBilingualToken(lower string) (code, label string, ok bool) {
	parts := strings.FieldsFunc(lower, func(r rune) bool { return r == '&' || r == '+' })
	if len(parts) < 2 {
		return "", "", false
	}
	var (
		codes  []string
		labels []string
	)
	for _, p := range parts {
		entry, found := languageTable[strings.TrimSpace(p)]
		if !found {
			return "", "", false
		}
		codes = append(codes, entry.code)
		labels = append(labels, entry.label)
	}
	primary := codes[0]
	for _, c := range codes {
		if c == "zh" {
			primary = "zh"
			break
		}
	}
	return primary, strings.Join(labels, " & "), true
}

// tokenizeSidecarSuffix splits the filename suffix on ., _, [...], (...), and
// whitespace first so BCP-47 hyphenated tags (e.g., zh-cn, zh-Hans, pt-br) are
// preserved intact, then splits non-compound chunks on -.
func tokenizeSidecarSuffix(suffix string) []string {
	primary := strings.FieldsFunc(suffix, func(r rune) bool {
		switch r {
		case '.', '_', '[', ']', '(', ')', ' ', '\t':
			return true
		default:
			return false
		}
	})
	var out []string
	for _, chunk := range primary {
		chunk = strings.Trim(chunk, "-")
		if chunk == "" {
			continue
		}
		lower := strings.ToLower(chunk)
		if _, isLang := languageTable[lower]; isLang || lower == "hearing-impaired" {
			out = append(out, chunk)
			continue
		}
		if strings.ContainsRune(chunk, '-') {
			for _, sub := range strings.Split(chunk, "-") {
				sub = strings.TrimSpace(sub)
				if sub != "" {
					out = append(out, sub)
				}
			}
			continue
		}
		out = append(out, chunk)
	}
	return out
}

func baseFilename(p string) string {
	p = strings.TrimRight(p, "/\\")
	if idx := strings.LastIndexAny(p, "/\\"); idx >= 0 {
		return p[idx+1:]
	}
	return p
}

func fileExt(name string) string {
	idx := strings.LastIndexByte(name, '.')
	if idx <= 0 {
		return ""
	}
	return name[idx:]
}

func isTokenBoundary(b byte) bool {
	switch b {
	case '.', '_', '-', ' ', '[', '(':
		return true
	default:
		return false
	}
}

func normalizeCodec(raw string) string {
	switch strings.ToLower(strings.TrimPrefix(strings.TrimSpace(raw), ".")) {
	case "srt", "subrip":
		return "srt"
	case "ass":
		return "ass"
	case "ssa":
		return "ssa"
	case "vtt", "webvtt":
		return "vtt"
	default:
		return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(raw), "."))
	}
}

// ContentType returns the HTTP Content-Type header value for a subtitle format.
func ContentType(format string) string {
	switch strings.ToLower(strings.TrimPrefix(strings.TrimSpace(format), ".")) {
	case "vtt", "webvtt":
		return "text/vtt; charset=utf-8"
	case "srt", "subrip":
		return "application/x-subrip; charset=utf-8"
	case "ass", "ssa":
		return "text/x-ssa; charset=utf-8"
	default:
		return "text/plain; charset=utf-8"
	}
}

// ToWebVTT converts supported text subtitle formats (vtt, srt, ass, ssa) into
// UTF-8 WebVTT bytes with normalized LF line endings.
func ToWebVTT(codec string, src []byte) ([]byte, error) {
	norm := normalizeUTF8Newlines(src)
	switch normalizeCodec(codec) {
	case "vtt":
		return normalizeWebVTT(norm), nil
	case "srt":
		return srtToWebVTT(norm), nil
	case "ass", "ssa":
		return assToWebVTT(norm), nil
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedCodec, codec)
	}
}

func normalizeUTF8Newlines(src []byte) string {
	src = bytes.TrimPrefix(src, []byte{0xEF, 0xBB, 0xBF})
	s := string(src)
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return s
}

func normalizeWebVTT(s string) []byte {
	trimmed := strings.TrimLeft(s, "\n")
	if strings.HasPrefix(trimmed, "WEBVTT") &&
		(len(trimmed) == 6 || trimmed[6] == '\n' || trimmed[6] == ' ' || trimmed[6] == '\t') {
		nl := strings.IndexByte(trimmed, '\n')
		if nl < 0 {
			return []byte("WEBVTT\n\n")
		}
		rest := trimmed[nl+1:]
		if rest == "" {
			return []byte(trimmed[:nl] + "\n\n")
		}
		// Ensure a blank line separates the WEBVTT header from an immediate timing cue.
		nextNL := strings.IndexByte(rest, '\n')
		nextLine := rest
		if nextNL >= 0 {
			nextLine = rest[:nextNL]
		}
		if strings.Contains(nextLine, "-->") {
			return []byte(trimmed[:nl] + "\n\n" + rest)
		}
		return []byte(trimmed)
	}
	if strings.TrimSpace(trimmed) == "" {
		return []byte("WEBVTT\n\n")
	}
	var buf strings.Builder
	buf.Grow(len(trimmed) + 9)
	buf.WriteString("WEBVTT\n\n")
	buf.WriteString(trimmed)
	if !strings.HasSuffix(trimmed, "\n") {
		buf.WriteByte('\n')
	}
	return []byte(buf.String())
}

// --- SRT -> WebVTT ---

type vttCue struct {
	startMS  int64
	endMS    int64
	timing   string
	textLine []string
}

func srtToWebVTT(s string) []byte {
	lines := strings.Split(s, "\n")
	var cues []vttCue
	var cur *vttCue

	flush := func() {
		if cur != nil && len(cur.textLine) > 0 {
			cues = append(cues, *cur)
		}
		cur = nil
	}

	for i := 0; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)

		// Drop optional numeric cue index immediately preceding a timing line.
		if isDigitsOnly(trimmed) && i+1 < len(lines) {
			if _, _, _, ok := parseSRTTimingLine(lines[i+1]); ok {
				flush()
				continue
			}
		}

		if timing, startMS, endMS, ok := parseSRTTimingLine(line); ok {
			flush()
			cur = &vttCue{
				startMS: startMS,
				endMS:   endMS,
				timing:  timing,
			}
			continue
		}

		if cur == nil {
			continue
		}
		if trimmed == "" {
			flush()
			continue
		}
		cur.textLine = append(cur.textLine, line)
	}
	flush()

	return renderWebVTT(cues)
}

func isDigitsOnly(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func parseSRTTimingLine(line string) (vttTiming string, startMS, endMS int64, ok bool) {
	arrow := strings.Index(line, "-->")
	if arrow < 0 {
		return "", 0, 0, false
	}
	left := strings.TrimSpace(line[:arrow])
	rightRaw := strings.TrimSpace(line[arrow+3:])
	if left == "" || rightRaw == "" {
		return "", 0, 0, false
	}

	// Preserve optional WebVTT cue settings after the end timestamp.
	right := rightRaw
	settings := ""
	if sp := strings.IndexAny(rightRaw, " \t"); sp >= 0 {
		right = rightRaw[:sp]
		settings = strings.TrimSpace(rightRaw[sp+1:])
	}

	sMS, sFmt, sOK := parseFlexibleTimestamp(left)
	eMS, eFmt, eOK := parseFlexibleTimestamp(right)
	if !sOK || !eOK {
		return "", 0, 0, false
	}
	timing := sFmt + " --> " + eFmt
	if settings != "" {
		timing += " " + settings
	}
	return timing, sMS, eMS, true
}

// parseFlexibleTimestamp parses HH:MM:SS,mmm, H:MM:SS.mmm, HH:MM:SS.cc, or MM:SS.mmm
// into canonical milliseconds and "HH:MM:SS.mmm" format.
func parseFlexibleTimestamp(raw string) (int64, string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, "", false
	}
	// Separate fractional seconds (',' or '.').
	fracStr := "0"
	mainPart := raw
	if sep := strings.LastIndexAny(raw, ",."); sep >= 0 {
		mainPart = raw[:sep]
		fracStr = raw[sep+1:]
	}
	if fracStr == "" || !isDigitsOnly(fracStr) {
		return 0, "", false
	}

	parts := strings.Split(mainPart, ":")
	var h, m, sec int
	var err error
	switch len(parts) {
	case 3:
		h, err = strconv.Atoi(parts[0])
		if err != nil || h < 0 {
			return 0, "", false
		}
		m, err = strconv.Atoi(parts[1])
		if err != nil || m < 0 || m > 59 {
			return 0, "", false
		}
		sec, err = strconv.Atoi(parts[2])
		if err != nil || sec < 0 || sec > 59 {
			return 0, "", false
		}
	case 2:
		m, err = strconv.Atoi(parts[0])
		if err != nil || m < 0 {
			return 0, "", false
		}
		sec, err = strconv.Atoi(parts[1])
		if err != nil || sec < 0 || sec > 59 {
			return 0, "", false
		}
	default:
		return 0, "", false
	}

	// Normalize fractional digits to 3-digit milliseconds (e.g., "5"->500, "25"->250, "125"->125).
	switch len(fracStr) {
	case 1:
		fracStr += "00"
	case 2:
		fracStr += "0"
	default:
		fracStr = fracStr[:3]
	}
	ms, err := strconv.Atoi(fracStr)
	if err != nil || ms < 0 || ms > 999 {
		return 0, "", false
	}

	totalMS := int64(h)*3_600_000 + int64(m)*60_000 + int64(sec)*1_000 + int64(ms)
	return totalMS, fmt.Sprintf("%02d:%02d:%02d.%03d", h, m, sec, ms), true
}

// --- ASS / SSA -> WebVTT ---

func assToWebVTT(s string) []byte {
	lines := strings.Split(s, "\n")

	inEvents := false
	// Default ASS v4+ column layout only used if Dialogue appears without Format.
	startIdx := 1
	endIdx := 2
	textIdx := 9
	numCols := 10
	hasFormat := false

	var cues []vttCue

	for _, rawLine := range lines {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" || strings.HasPrefix(trimmed, ";") {
			continue
		}
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			inEvents = strings.EqualFold(trimmed, "[Events]")
			continue
		}
		if !inEvents {
			continue
		}

		colon := strings.IndexByte(trimmed, ':')
		if colon <= 0 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(trimmed[:colon]))
		val := strings.TrimSpace(trimmed[colon+1:])

		switch key {
		case "format":
			cols := strings.Split(val, ",")
			sIdx, eIdx, tIdx := -1, -1, -1
			for idx, col := range cols {
				switch strings.ToLower(strings.TrimSpace(col)) {
				case "start":
					sIdx = idx
				case "end":
					eIdx = idx
				case "text":
					tIdx = idx
				}
			}
			if sIdx >= 0 && eIdx >= 0 && tIdx >= 0 {
				startIdx = sIdx
				endIdx = eIdx
				textIdx = tIdx
				numCols = len(cols)
				hasFormat = true
			}

		case "dialogue":
			if !hasFormat && numCols <= 0 {
				continue
			}
			fields := splitASSDialogueFields(val, numCols, textIdx)
			if len(fields) <= startIdx || len(fields) <= endIdx || len(fields) <= textIdx {
				continue
			}

			sMS, sFmt, sOK := parseFlexibleTimestamp(fields[startIdx])
			eMS, eFmt, eOK := parseFlexibleTimestamp(fields[endIdx])
			if !sOK || !eOK || eMS <= sMS {
				continue
			}

			cleaned := cleanASSText(fields[textIdx])
			if cleaned == "" {
				continue
			}

			cues = append(cues, vttCue{
				startMS:  sMS,
				endMS:    eMS,
				timing:   sFmt + " --> " + eFmt,
				textLine: strings.Split(cleaned, "\n"),
			})
		}
	}

	sort.SliceStable(cues, func(i, j int) bool {
		if cues[i].startMS != cues[j].startMS {
			return cues[i].startMS < cues[j].startMS
		}
		return cues[i].endMS < cues[j].endMS
	})

	return renderWebVTT(cues)
}

func splitASSDialogueFields(val string, numCols, textIdx int) []string {
	if textIdx == numCols-1 {
		return strings.SplitN(val, ",", numCols)
	}
	return strings.Split(val, ",")
}

// cleanASSText strips ASS override blocks {...} (and vector drawing spans
// introduced by \p1..\p9), converts \N/\n to newline and \h to space, and
// collapses empty lines.
func cleanASSText(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))

	drawing := false
	for i := 0; i < len(raw); {
		if raw[i] == '{' {
			end := strings.IndexByte(raw[i+1:], '}')
			if end < 0 {
				// Unclosed brace: drop remainder.
				break
			}
			tagBlock := raw[i+1 : i+1+end]
			if mode, changed := detectASSDrawingMode(tagBlock); changed {
				drawing = mode
			}
			i = i + 1 + end + 1
			continue
		}
		if drawing {
			i++
			continue
		}
		if raw[i] == '\\' && i+1 < len(raw) {
			switch raw[i+1] {
			case 'N', 'n':
				b.WriteByte('\n')
				i += 2
				continue
			case 'h':
				b.WriteByte(' ')
				i += 2
				continue
			}
		}
		b.WriteByte(raw[i])
		i++
	}

	rawLines := strings.Split(b.String(), "\n")
	outLines := make([]string, 0, len(rawLines))
	for _, ln := range rawLines {
		ln = strings.TrimSpace(ln)
		if ln != "" {
			outLines = append(outLines, ln)
		}
	}
	return strings.Join(outLines, "\n")
}

// detectASSDrawingMode checks whether an ASS override tag block contains a
// \p<N> vector-drawing toggle (N>0 enables drawing, N=0 disables).
func detectASSDrawingMode(tagBlock string) (drawing bool, changed bool) {
	for i := 0; i+2 < len(tagBlock); i++ {
		if tagBlock[i] != '\\' || tagBlock[i+1] != 'p' {
			continue
		}
		next := tagBlock[i+2]
		if next < '0' || next > '9' {
			continue
		}
		// Ensure it's purely \p<digits> (not \pos or \pbo).
		j := i + 2
		for j < len(tagBlock) && tagBlock[j] >= '0' && tagBlock[j] <= '9' {
			j++
		}
		level, err := strconv.Atoi(tagBlock[i+2 : j])
		if err == nil {
			drawing = level > 0
			changed = true
		}
	}
	return drawing, changed
}

func renderWebVTT(cues []vttCue) []byte {
	var buf strings.Builder
	buf.WriteString("WEBVTT\n\n")
	for idx, cue := range cues {
		if idx > 0 {
			buf.WriteByte('\n')
		}
		buf.WriteString(cue.timing)
		buf.WriteByte('\n')
		for _, ln := range cue.textLine {
			buf.WriteString(ln)
			buf.WriteByte('\n')
		}
	}
	return []byte(buf.String())
}
