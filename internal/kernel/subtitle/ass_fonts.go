package subtitle

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"slices"
	"sort"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// ASSFontAnalysis summarizes the font families and Unicode codepoints used by
// an ASS/SSA subtitle script for per-track font filtering and subsetting.
type ASSFontAnalysis struct {
	// ReferencedFonts contains sorted, deduplicated normalized lowercase font
	// names referenced by active Dialogue styles or inline \fn / \r overrides
	// (with any leading '@' vertical-writing prefix stripped).
	ReferencedFonts []string `json:"referenced_fonts"`

	// Codepoints contains sorted, deduplicated Unicode scalar values needed to
	// render the script, always including printable ASCII (0x20..0x7E) and NBSP
	// (0xA0) for reliable libass metrics and fallback punctuation.
	Codepoints []uint32 `json:"codepoints"`

	// CodepointsHash is the lowercase hex SHA-256 digest of Codepoints (encoded
	// as big-endian uint32 values), forming a deterministic cache key segment.
	CodepointsHash string `json:"codepoints_hash,omitempty"`
}

// AnalyzeASS scans an ASS/SSA subtitle script (UTF-8, UTF-16LE, or UTF-16BE)
// and extracts every font family referenced by Dialogue lines (via [V4+ Styles]
// / [V4 Styles] and inline \fn / \r tags) together with the exact set of
// visible Unicode codepoints needed to render those lines. Vector drawing
// blocks (\p1..\p0) and Comment lines are excluded from glyph collection.
func AnalyzeASS(script []byte) ASSFontAnalysis {
	text := decodeSubtitleBytes(script)

	type sectionKind uint8
	const (
		secOther sectionKind = iota
		secStyles
		secEvents
	)

	var (
		section           = secOther
		styleFormatCols   int
		styleNameCol      = -1
		styleFontCol      = -1
		eventFormatCols   int
		eventStyleCol     = -1
		eventTextCol      = -1
		stylesByNormName  = make(map[string]string, 16)
		allStyleFonts     = make([]string, 0, 8)
		referencedFontSet = make(map[string]struct{}, 16)
		codepointSet      = make(map[uint32]struct{}, 1024)
		sawDialogue       bool
	)

	// Always retain printable ASCII + NBSP so libass whitespace metrics,
	// numbers, and Latin fallback punctuation never break.
	for cp := uint32(0x20); cp <= 0x7E; cp++ {
		codepointSet[cp] = struct{}{}
	}
	codepointSet[0x00A0] = struct{}{}

	addFont := func(raw string) {
		norm := NormalizeASSFontName(raw)
		if norm != "" {
			referencedFontSet[norm] = struct{}{}
		}
	}

	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, ";") {
			continue
		}
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			secName := strings.ToLower(strings.TrimSpace(trimmed[1 : len(trimmed)-1]))
			switch secName {
			case "v4+ styles", "v4 styles":
				section = secStyles
				styleFormatCols = 0
				styleNameCol = -1
				styleFontCol = -1
			case "events":
				section = secEvents
				eventFormatCols = 0
				eventStyleCol = -1
				eventTextCol = -1
			default:
				section = secOther
			}
			continue
		}

		switch section {
		case secStyles:
			if key, val, ok := splitASSField(trimmed); ok {
				switch key {
				case "format":
					cols := splitTrimmedCSV(val)
					styleFormatCols = len(cols)
					for i, c := range cols {
						switch strings.ToLower(c) {
						case "name":
							styleNameCol = i
						case "fontname":
							styleFontCol = i
						}
					}
				case "style":
					cols := splitASSRecord(val, styleFormatCols)
					nameIdx := styleNameCol
					fontIdx := styleFontCol
					if nameIdx < 0 {
						nameIdx = 0
					}
					if fontIdx < 0 {
						fontIdx = 1
					}
					if nameIdx < len(cols) && fontIdx < len(cols) {
						sName := strings.TrimSpace(cols[nameIdx])
						fName := strings.TrimSpace(cols[fontIdx])
						if sName != "" && fName != "" {
							stylesByNormName[strings.ToLower(sName)] = fName
							allStyleFonts = append(allStyleFonts, fName)
						}
					}
				}
			}

		case secEvents:
			if key, val, ok := splitASSField(trimmed); ok {
				switch key {
				case "format":
					cols := splitTrimmedCSV(val)
					eventFormatCols = len(cols)
					for i, c := range cols {
						switch strings.ToLower(c) {
						case "style":
							eventStyleCol = i
						case "text":
							eventTextCol = i
						}
					}
				case "dialogue":
					sawDialogue = true
					nCols := eventFormatCols
					if nCols <= 0 {
						nCols = 10
					}
					cols := splitASSRecord(val, nCols)
					styleIdx := eventStyleCol
					textIdx := eventTextCol
					if styleIdx < 0 {
						styleIdx = 3
					}
					if textIdx < 0 {
						textIdx = nCols - 1
					}
					var baseStyle string
					if styleIdx < len(cols) {
						baseStyle = strings.TrimSpace(cols[styleIdx])
						if f, ok := stylesByNormName[strings.ToLower(baseStyle)]; ok {
							addFont(f)
						}
					}
					if textIdx < len(cols) {
						scanASSDialogueText(cols[textIdx], baseStyle, stylesByNormName, addFont, codepointSet)
					}
				}
			}
		}
	}

	// If a script defines styles without matching Dialogue style names (e.g.
	// custom/empty event stream), retain style fonts as a safe fallback.
	if !sawDialogue || len(referencedFontSet) == 0 {
		for _, f := range allStyleFonts {
			addFont(f)
		}
	}

	referencedFonts := make([]string, 0, len(referencedFontSet))
	for f := range referencedFontSet {
		referencedFonts = append(referencedFonts, f)
	}
	sort.Strings(referencedFonts)

	codepoints := make([]uint32, 0, len(codepointSet))
	for cp := range codepointSet {
		codepoints = append(codepoints, cp)
	}
	slices.Sort(codepoints)

	return ASSFontAnalysis{
		ReferencedFonts: referencedFonts,
		Codepoints:      codepoints,
		CodepointsHash:  HashCodepoints(codepoints),
	}
}

// NormalizeASSFontName canonicalizes an ASS or SFNT font name for matching:
// trims whitespace, strips a leading '@' (ASS vertical-writing prefix), and
// lowercases ASCII/Unicode letters.
func NormalizeASSFontName(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "@")
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	return strings.ToLower(s)
}

func scanASSDialogueText(
	text string,
	baseStyle string,
	stylesByNormName map[string]string,
	addFont func(string),
	codepointSet map[uint32]struct{},
) {
	drawingMode := false
	i := 0
	for i < len(text) {
		if text[i] == '{' {
			end := strings.IndexByte(text[i+1:], '}')
			if end >= 0 {
				block := text[i+1 : i+1+end]
				scanASSOverrideBlock(block, baseStyle, stylesByNormName, addFont, &drawingMode)
				i = i + 1 + end + 1
				continue
			}
		}

		if text[i] == '\\' && i+1 < len(text) {
			next := text[i+1]
			switch next {
			case 'N', 'n':
				i += 2
				continue
			case 'h':
				codepointSet[0x00A0] = struct{}{}
				codepointSet[0x0020] = struct{}{}
				i += 2
				continue
			}
		}

		r, size := utf8.DecodeRuneInString(text[i:])
		if size <= 0 {
			i++
			continue
		}
		if !drawingMode && r != utf8.RuneError && r >= 0x20 {
			codepointSet[uint32(r)] = struct{}{}
		}
		i += size
	}
}

func scanASSOverrideBlock(
	block string,
	baseStyle string,
	stylesByNormName map[string]string,
	addFont func(string),
	drawingMode *bool,
) {
	i := 0
	for i < len(block) {
		if block[i] != '\\' {
			i++
			continue
		}
		i++ // skip '\'
		if i >= len(block) {
			break
		}

		// \fn<FontName>
		if strings.HasPrefix(block[i:], "fn") {
			i += 2
			start := i
			for i < len(block) && block[i] != '\\' && block[i] != '}' && block[i] != '(' {
				i++
			}
			fontName := strings.TrimSpace(block[start:i])
			if fontName != "" {
				addFont(fontName)
			}
			continue
		}

		// \r[<StyleName>] (must not match \rnd*, \r... other tags; in ASS \r is reset,
		// and there are no standard \r<letter> tags except \r itself, wait: \r resets style!)
		if block[i] == 'r' {
			// Check for \r followed by end/backslash (reset to base style) or style name.
			rest := block[i+1:]
			// Ignore non-standard VSFilter tags like \rnd if any? No, style names can start
			// with anything; look up in stylesByNormName safely.
			end := 0
			for end < len(rest) && rest[end] != '\\' && rest[end] != '}' {
				end++
			}
			styleTarget := strings.TrimSpace(rest[:end])
			if styleTarget == "" {
				if f, ok := stylesByNormName[strings.ToLower(baseStyle)]; ok {
					addFont(f)
				}
			} else if f, ok := stylesByNormName[strings.ToLower(styleTarget)]; ok {
				addFont(f)
			}
			i += 1 + end
			continue
		}

		// \p<digits> toggles vector drawing mode (must not match \pos, \pbo, \pax, \pay).
		if block[i] == 'p' && i+1 < len(block) && block[i+1] >= '0' && block[i+1] <= '9' {
			i++
			val := 0
			for i < len(block) && block[i] >= '0' && block[i] <= '9' {
				val = val*10 + int(block[i]-'0')
				i++
			}
			*drawingMode = val > 0
			continue
		}

		// Skip to next backslash or end of block.
		for i < len(block) && block[i] != '\\' {
			if block[i] == '(' {
				depth := 1
				i++
				for i < len(block) && depth > 0 {
					switch block[i] {
					case '(':
						depth++
					case ')':
						depth--
					}
					i++
				}
				continue
			}
			i++
		}
	}
}

func splitASSField(line string) (key, val string, ok bool) {
	idx := strings.IndexByte(line, ':')
	if idx <= 0 {
		return "", "", false
	}
	return strings.ToLower(strings.TrimSpace(line[:idx])), strings.TrimSpace(line[idx+1:]), true
}

func splitTrimmedCSV(s string) []string {
	parts := strings.Split(s, ",")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

func splitASSRecord(val string, maxCols int) []string {
	if maxCols <= 1 {
		return []string{val}
	}
	return strings.SplitN(val, ",", maxCols)
}

func decodeSubtitleBytes(raw []byte) string {
	if len(raw) >= 3 && raw[0] == 0xEF && raw[1] == 0xBB && raw[2] == 0xBF {
		return string(raw[3:])
	}
	if len(raw) >= 2 && raw[0] == 0xFF && raw[1] == 0xFE {
		return decodeUTF16(raw[2:], binary.LittleEndian)
	}
	if len(raw) >= 2 && raw[0] == 0xFE && raw[1] == 0xFF {
		return decodeUTF16(raw[2:], binary.BigEndian)
	}
	// Heuristic: if raw contains NUL bytes with UTF-16LE ASCII pattern, decode LE.
	if len(raw) >= 4 && bytes.IndexByte(raw[:min(len(raw), 64)], 0) >= 0 {
		if raw[0] != 0 && raw[1] == 0 {
			return decodeUTF16(raw, binary.LittleEndian)
		}
		if raw[0] == 0 && raw[1] != 0 {
			return decodeUTF16(raw, binary.BigEndian)
		}
	}
	return string(raw)
}

func decodeUTF16(raw []byte, order binary.ByteOrder) string {
	n := len(raw) / 2
	u16 := make([]uint16, n)
	for i := 0; i < n; i++ {
		u16[i] = order.Uint16(raw[i*2 : i*2+2])
	}
	return string(utf16.Decode(u16))
}

// HashCodepoints computes the deterministic lowercase hex SHA-256 digest of
// sorted big-endian uint32 codepoints used as the font subset cache key segment.
func HashCodepoints(codepoints []uint32) string {
	h := sha256.New()
	var buf [4]byte
	for _, cp := range codepoints {
		binary.BigEndian.PutUint32(buf[:], cp)
		_, _ = h.Write(buf[:])
	}
	return hex.EncodeToString(h.Sum(nil))
}
