package subtitle

import (
	"encoding/binary"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"unicode/utf16"
)

const (
	sfntTagTrueType1 uint32 = 0x00010000
	sfntTagTrueType2 uint32 = 0x74727565 // "true"
	sfntTagOpenType  uint32 = 0x4F54544F // "OTTO"
	sfntTagTTC       uint32 = 0x74746366 // "ttcf"
	sfntTagName      uint32 = 0x6E616D65 // "name"

	maxTTCFaces      = 64
	maxSFNTNameBytes = 4 << 20 // 4 MiB sanity bound on name table parsing
)

// FontFaceNames holds the normalized family/full/PostScript names extracted
// from one SFNT face inside a TTF, OTF, or TTC container.
type FontFaceNames struct {
	FaceIndex uint32   `json:"face_index"`
	Names     []string `json:"names"`
}

// ParseSFNTNames is the pure-Go fallback parser for the OpenType/TrueType
// `name` table of a TTF, OTF, or TTC font payload (used in unit tests or when
// the resident goby-cpu-worker HarfBuzz `scan_font_names` op is unavailable).
// Returns normalized lowercase names (NameID 1 Family, 4 Full, 6 PostScript,
// 16 Typographic Family) across all languages (including UTF-16BE CJK entries).
// Returns (nil, false) for non-SFNT inputs (such as WOFF/WOFF2 or malformed data).
func ParseSFNTNames(data []byte) ([]FontFaceNames, bool) {
	if len(data) < 12 {
		return nil, false
	}
	tag := binary.BigEndian.Uint32(data[0:4])
	switch tag {
	case sfntTagTrueType1, sfntTagTrueType2, sfntTagOpenType:
		names, ok := parseSingleSFNTNames(data, 0)
		if !ok {
			return nil, false
		}
		return []FontFaceNames{{FaceIndex: 0, Names: names}}, true

	case sfntTagTTC:
		if len(data) < 12 {
			return nil, false
		}
		numFonts := binary.BigEndian.Uint32(data[8:12])
		if numFonts == 0 || numFonts > maxTTCFaces {
			return nil, false
		}
		if uint64(12)+uint64(numFonts)*4 > uint64(len(data)) {
			return nil, false
		}
		faces := make([]FontFaceNames, 0, numFonts)
		for i := uint32(0); i < numFonts; i++ {
			off := binary.BigEndian.Uint32(data[12+i*4 : 16+i*4])
			names, ok := parseSingleSFNTNames(data, int(off))
			if !ok {
				continue
			}
			faces = append(faces, FontFaceNames{
				FaceIndex: i,
				Names:     names,
			})
		}
		if len(faces) == 0 {
			return nil, false
		}
		return faces, true

	default:
		return nil, false
	}
}

// MatchReferencedFontFaces returns sorted unique face indices in faces whose
// extracted names (or filename stem for single-face fonts) match any entry in
// referencedFonts.
func MatchReferencedFontFaces(faces []FontFaceNames, filename string, referencedFonts []string) []uint32 {
	if len(referencedFonts) == 0 {
		return nil
	}
	refSet := make(map[string]struct{}, len(referencedFonts))
	for _, rf := range referencedFonts {
		if norm := NormalizeASSFontName(rf); norm != "" {
			refSet[norm] = struct{}{}
		}
	}
	if len(refSet) == 0 {
		return nil
	}

	var matched []uint32
	for _, face := range faces {
		hit := false
		for _, n := range face.Names {
			if _, ok := refSet[n]; ok {
				hit = true
				break
			}
		}
		if hit {
			matched = append(matched, face.FaceIndex)
		}
	}

	if len(matched) == 0 && len(faces) <= 1 && filename != "" {
		base := filepath.Base(filename)
		stem := strings.TrimSuffix(base, filepath.Ext(base))
		if norm := NormalizeASSFontName(stem); norm != "" {
			if _, ok := refSet[norm]; ok {
				if len(faces) == 1 {
					matched = append(matched, faces[0].FaceIndex)
				} else {
					matched = append(matched, 0)
				}
			}
		}
	}

	slices.Sort(matched)
	return slices.Compact(matched)
}

func parseSingleSFNTNames(data []byte, faceOffset int) ([]string, bool) {
	if faceOffset < 0 || faceOffset+12 > len(data) {
		return nil, false
	}
	sfntTag := binary.BigEndian.Uint32(data[faceOffset : faceOffset+4])
	if sfntTag != sfntTagTrueType1 && sfntTag != sfntTagTrueType2 && sfntTag != sfntTagOpenType {
		return nil, false
	}
	numTables := int(binary.BigEndian.Uint16(data[faceOffset+4 : faceOffset+6]))
	if numTables <= 0 || faceOffset+12+numTables*16 > len(data) {
		return nil, false
	}

	var nameOffset, nameLen int
	foundName := false
	for i := 0; i < numTables; i++ {
		rec := faceOffset + 12 + i*16
		tblTag := binary.BigEndian.Uint32(data[rec : rec+4])
		if tblTag == sfntTagName {
			off := uint64(binary.BigEndian.Uint32(data[rec+8 : rec+12]))
			length := uint64(binary.BigEndian.Uint32(data[rec+12 : rec+16]))
			if off+length > uint64(len(data)) || length < 6 || length > maxSFNTNameBytes {
				return nil, false
			}
			nameOffset = int(off)
			nameLen = int(length)
			foundName = true
			break
		}
	}
	if !foundName {
		return nil, false
	}

	tbl := data[nameOffset : nameOffset+nameLen]
	count := int(binary.BigEndian.Uint16(tbl[2:4]))
	strOffset := int(binary.BigEndian.Uint16(tbl[4:6]))
	if strOffset > len(tbl) || 6+count*12 > len(tbl) {
		return nil, false
	}

	seen := make(map[string]struct{}, 8)
	for i := 0; i < count; i++ {
		rec := tbl[6+i*12 : 6+(i+1)*12]
		platformID := binary.BigEndian.Uint16(rec[0:2])
		encodingID := binary.BigEndian.Uint16(rec[2:4])
		nameID := binary.BigEndian.Uint16(rec[6:8])
		length := int(binary.BigEndian.Uint16(rec[8:10]))
		offset := int(binary.BigEndian.Uint16(rec[10:12]))

		// Retain NameID 1 (Family), 4 (Full), 6 (PostScript), 16 (Typographic Family).
		if nameID != 1 && nameID != 4 && nameID != 6 && nameID != 16 {
			continue
		}
		if length <= 0 || strOffset+offset+length > len(tbl) {
			continue
		}
		rawStr := tbl[strOffset+offset : strOffset+offset+length]

		var decoded string
		switch platformID {
		case 0, 3:
			// Unicode (0) or Windows (3): UTF-16BE for BMP/full Unicode encodings.
			if platformID == 3 && encodingID != 0 && encodingID != 1 && encodingID != 10 {
				continue
			}
			if len(rawStr)%2 != 0 {
				continue
			}
			u16 := make([]uint16, len(rawStr)/2)
			for j := range u16 {
				u16[j] = binary.BigEndian.Uint16(rawStr[j*2 : j*2+2])
			}
			decoded = string(utf16.Decode(u16))
		case 1:
			// Macintosh Roman (encoding 0): ASCII/Latin-1 subset.
			if encodingID != 0 {
				continue
			}
			decoded = decodeMacRomanASCII(rawStr)
		default:
			continue
		}

		if norm := NormalizeASSFontName(decoded); norm != "" {
			seen[norm] = struct{}{}
		}
	}

	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return out, true
}

func decodeMacRomanASCII(raw []byte) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, c := range raw {
		if c >= 0x20 && c < 0x7F {
			b.WriteByte(c)
		}
	}
	return b.String()
}
