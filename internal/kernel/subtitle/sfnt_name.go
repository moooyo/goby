package subtitle

import (
	"path/filepath"
	"slices"
	"strings"
)

// FontFaceNames holds the normalized family/full/PostScript names extracted
// from one SFNT face inside a TTF, OTF, or TTC container by HarfBuzz
// (`scan_font_names` in goby-cpu-worker).
type FontFaceNames struct {
	FaceIndex uint32   `json:"face_index"`
	Names     []string `json:"names"`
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
