package subtitle

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"
)

// ErrPrecomputedManifestRequired is returned when a subtitle blob lacks the
// precomputed JSON sidecar manifest emitted by goby-cpu-worker (`extract_subs`).
var ErrPrecomputedManifestRequired = errors.New("subtitle: precomputed Rust manifest sidecar required")

// ASSFontAnalysis summarizes the font families and Unicode codepoints used by
// an ASS/SSA subtitle script for per-track font filtering and subsetting.
// Produced by Rust goby-cpu-worker (`extract_subs`) and stored as a sidecar
// `<blobKey>.ass-fonts.json` manifest.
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

// CollectScriptCodepoints collects sorted unique Unicode scalar values present
// in a UTF-8 subtitle payload (always retaining printable ASCII 0x20..0x7E and
// NBSP 0xA0). Used only as a lightweight fallback for font subsetting when a
// subtitle blob predates Rust precomputed `<blobKey>.ass-fonts.json` sidecars.
func CollectScriptCodepoints(raw []byte) []uint32 {
	seen := make(map[uint32]struct{}, 256)
	for cp := uint32(0x20); cp <= 0x7E; cp++ {
		seen[cp] = struct{}{}
	}
	seen[0x00A0] = struct{}{}
	for i := 0; i < len(raw); {
		r, sz := utf8.DecodeRune(raw[i:])
		if r == utf8.RuneError && sz == 1 {
			i++
			continue
		}
		if r >= 0x20 {
			seen[uint32(r)] = struct{}{}
		}
		i += sz
	}
	out := make([]uint32, 0, len(seen))
	for cp := range seen {
		out = append(out, cp)
	}
	slices.Sort(out)
	return out
}

// IsFontAttachment reports whether an embedded attachment carries a font file
// based on its MIME type or filename extension.
func IsFontAttachment(filename, mimeType string) bool {
	mime := strings.ToLower(strings.TrimSpace(mimeType))
	if strings.HasPrefix(mime, "font/") {
		return true
	}
	switch mime {
	case "application/x-truetype-font",
		"application/x-font-ttf",
		"application/x-font-otf",
		"application/x-font-truetype",
		"application/x-font-opentype",
		"application/vnd.ms-opentype",
		"application/font-sfnt",
		"application/font-woff",
		"application/font-woff2":
		return true
	}
	switch strings.ToLower(filepath.Ext(strings.TrimSpace(filename))) {
	case ".ttf", ".otf", ".ttc", ".woff", ".woff2":
		return true
	default:
		return false
	}
}

// CanonicalBitmapSubtitleCodec normalizes supported bitmap subtitle codec names
// ("pgs", "dvdsub", "dvbsub") and returns "" for non-bitmap/unsupported codecs.
func CanonicalBitmapSubtitleCodec(codec string) string {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "pgs", "hdmv_pgs_subtitle", "pgssub":
		return "pgs"
	case "dvdsub", "dvd_subtitle", "vobsub":
		return "dvdsub"
	case "dvbsub", "dvb_subtitle":
		return "dvbsub"
	default:
		return ""
	}
}
