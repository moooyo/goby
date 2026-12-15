// Package sidecar provides pure-stdlib classification, ranking, candidate
// generation, and matching rules for local media sidecar files (subtitles,
// .nfo metadata, and poster/backdrop/fanart/folder/season artwork).
package sidecar

import (
	"path"
	"strconv"
	"strings"
)

// Kind identifies the category of a recognized local sidecar file.
type Kind uint8

const (
	KindNone Kind = iota
	KindSubtitle
	KindMetadata
	KindArtwork
)

// ArtworkSlot identifies the canonical artwork slot populated by an image sidecar.
type ArtworkSlot uint8

const (
	SlotNone ArtworkSlot = iota
	SlotPoster
	SlotBackdrop
)

// Name returns the canonical slot string ("poster" or "backdrop"), or "".
func (s ArtworkSlot) Name() string {
	switch s {
	case SlotPoster:
		return "poster"
	case SlotBackdrop:
		return "backdrop"
	default:
		return ""
	}
}

// SubtitleInfo describes a sidecar subtitle matched to a media asset.
type SubtitleInfo struct {
	RelPath   string
	Codec     string
	Language  string
	Title     string
	IsDefault bool
	IsForced  bool
}

// ArtworkMatch holds the classification, priority rank, and target stem for a
// recognized artwork sidecar.
type ArtworkMatch struct {
	Slot          ArtworkSlot
	Rank          int
	ContainerRank int
	ExtRank       int
	TargetStem    string
	IsShared      bool
}

type extMapping struct {
	ext   string
	value string
}

var (
	subtitleExtTable = []extMapping{
		{".srt", "subrip"},
		{".ass", "ass"},
		{".ssa", "ssa"},
		{".vtt", "webvtt"},
		{".sup", "pgs"},
	}

	artworkExts               = []string{".jpg", ".jpeg", ".png", ".webp"}
	artworkExactStems         = []string{"poster", "folder", "backdrop", "fanart"}
	artworkSuffixStems        = []string{"-poster", "-backdrop", "-fanart"}
	dirMetadataFilenames      = []string{"movie.nfo", "tvshow.nfo", "season.nfo", "album.nfo", "artist.nfo"}
	parentSharedMetaFilenames = []string{"tvshow.nfo"}
	subtitleSkipFlagTokens    = []string{"sdh", "cc", "hi"}
)

// ArtworkExtensions returns the supported artwork image extensions in priority order.
func ArtworkExtensions() []string { return artworkExts }

// SharedArtworkStems returns the shared directory artwork stems in priority order.
func SharedArtworkStems() []string { return artworkExactStems }

// DirMetadataFilenames returns the shared directory-level .nfo filenames.
func DirMetadataFilenames() []string { return dirMetadataFilenames }

// ParentSharedMetadataFilenames returns the .nfo filenames inheritable from a parent directory.
func ParentSharedMetadataFilenames() []string { return parentSharedMetaFilenames }

// EqualFoldASCII reports whether s equals lowerTarget under ASCII case folding.
// lowerTarget must already be lowercase ASCII.
func EqualFoldASCII(s, lowerTarget string) bool {
	if len(s) != len(lowerTarget) {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lowerTarget[i] {
			return false
		}
	}
	return true
}

func hasSuffixFoldASCII(s, lowerSuffix string) bool {
	if len(s) < len(lowerSuffix) {
		return false
	}
	return EqualFoldASCII(s[len(s)-len(lowerSuffix):], lowerSuffix)
}

func containsFoldASCII(s string, candidates []string) bool {
	for _, cand := range candidates {
		if EqualFoldASCII(s, cand) {
			return true
		}
	}
	return false
}

func hasAnySuffixFoldASCII(s string, suffixes []string) bool {
	for _, suffix := range suffixes {
		if hasSuffixFoldASCII(s, suffix) {
			return true
		}
	}
	return false
}

// CleanDir returns the parent directory of an already-normalized relative path
// without invoking path.Clean.
func CleanDir(relPath string) string {
	if i := strings.LastIndexByte(relPath, '/'); i > 0 {
		return relPath[:i]
	}
	return "."
}

// CleanBase returns the final path element of an already-normalized relative path.
func CleanBase(relPath string) string {
	if i := strings.LastIndexByte(relPath, '/'); i >= 0 {
		return relPath[i+1:]
	}
	return relPath
}

// CleanExt returns the filename extension (including the leading '.') of relPath.
func CleanExt(relPath string) string {
	for i := len(relPath) - 1; i >= 0 && relPath[i] != '/'; i-- {
		if relPath[i] == '.' {
			return relPath[i:]
		}
	}
	return ""
}

func isCleanRelPath(p string) bool {
	n := len(p)
	if n == 0 || p[0] == '/' || p[n-1] == '/' {
		return false
	}
	if p == "." || p == ".." {
		return false
	}
	segStart := 0
	for i := 0; i < n; i++ {
		c := p[i]
		if c == '\\' {
			return false
		}
		if c == '/' {
			segLen := i - segStart
			if segLen == 0 {
				return false
			}
			if (segLen == 1 && p[segStart] == '.') || (segLen == 2 && p[segStart] == '.' && p[segStart+1] == '.') {
				return false
			}
			segStart = i + 1
		}
	}
	segLen := n - segStart
	if (segLen == 1 && p[segStart] == '.') || (segLen == 2 && p[segStart] == '.' && p[segStart+1] == '.') {
		return false
	}
	return true
}

// NormalizeRelPath returns a clean forward-slash relative path without leading '/'.
func NormalizeRelPath(p string) string {
	if isCleanRelPath(p) {
		return p
	}
	if strings.IndexByte(p, '\\') >= 0 {
		p = strings.ReplaceAll(p, "\\", "/")
	}
	p = strings.TrimPrefix(p, "/")
	cleaned := path.Clean(p)
	if cleaned == "." {
		return ""
	}
	return cleaned
}

// LowerStem returns the lowercase filename stem of an already-normalized relPath.
func LowerStem(relPath string) string {
	base := CleanBase(relPath)
	ext := CleanExt(base)
	return strings.ToLower(base[:len(base)-len(ext)])
}

// LowerStemInto lowers the filename stem of a normalized relPath into dst without
// heap allocation for ASCII filenames.
func LowerStemInto(relPath string, dst []byte) []byte {
	base := CleanBase(relPath)
	ext := CleanExt(base)
	stem := base[:len(base)-len(ext)]
	dst = dst[:0]
	for i := 0; i < len(stem); i++ {
		c := stem[i]
		if c >= 0x80 {
			return append(dst[:0], strings.ToLower(stem)...)
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		dst = append(dst, c)
	}
	return dst
}

// SubtitleCodecForExt returns the canonical subtitle codec name for ext (e.g. ".srt" -> "subrip").
func SubtitleCodecForExt(ext string) (string, bool) {
	if len(ext) != 4 {
		return "", false
	}
	for _, entry := range subtitleExtTable {
		if EqualFoldASCII(ext, entry.ext) {
			return entry.value, true
		}
	}
	return "", false
}

// IsArtworkExt reports whether ext is a supported artwork image extension.
func IsArtworkExt(ext string) bool {
	if len(ext) < 4 || len(ext) > 5 {
		return false
	}
	return containsFoldASCII(ext, artworkExts)
}

// ArtworkExtRank returns the tie-breaking priority rank for an artwork extension
// (lower is preferred: .jpg=0, .jpeg=1, .png=2, .webp=3, other=4).
func ArtworkExtRank(ext string) int {
	switch len(ext) {
	case 4:
		if EqualFoldASCII(ext, ".jpg") {
			return 0
		}
		if EqualFoldASCII(ext, ".png") {
			return 2
		}
	case 5:
		if EqualFoldASCII(ext, ".jpeg") {
			return 1
		}
		if EqualFoldASCII(ext, ".webp") {
			return 3
		}
	}
	return 4
}

func isArtworkStemClean(relPath string, extLen int) bool {
	base := CleanBase(relPath)
	stem := base[:len(base)-extLen]
	return containsFoldASCII(stem, artworkExactStems) || hasAnySuffixFoldASCII(stem, artworkSuffixStems)
}

// IsSubtitle reports whether relPath is a recognized external subtitle sidecar.
func IsSubtitle(relPath string) bool {
	_, ok := SubtitleCodecForExt(CleanExt(relPath))
	return ok
}

// IsMetadata reports whether relPath is a recognized local .nfo metadata sidecar.
func IsMetadata(relPath string) bool {
	return hasSuffixFoldASCII(relPath, ".nfo")
}

// IsArtwork reports whether relPath is a recognized local artwork sidecar
// (poster, folder, backdrop, or fanart image).
func IsArtwork(relPath string) bool {
	ext := CleanExt(relPath)
	if !IsArtworkExt(ext) {
		return false
	}
	return isArtworkStemClean(relPath, len(ext))
}

// IsSidecar reports whether relPath is a subtitle, metadata, or artwork sidecar.
func IsSidecar(relPath string) bool {
	return ClassifyClean(relPath) != KindNone
}

// ClassifyClean classifies an already-normalized relative path into its sidecar
// Kind in a single extension scan.
func ClassifyClean(cleanRelPath string) Kind {
	ext := CleanExt(cleanRelPath)
	if len(ext) < 4 || len(ext) > 5 {
		return KindNone
	}
	if _, ok := SubtitleCodecForExt(ext); ok {
		return KindSubtitle
	}
	if EqualFoldASCII(ext, ".nfo") {
		return KindMetadata
	}
	if IsArtworkExt(ext) && isArtworkStemClean(cleanRelPath, len(ext)) {
		return KindArtwork
	}
	return KindNone
}

// Classify normalizes relPath and returns its sidecar Kind.
func Classify(relPath string) Kind {
	return ClassifyClean(NormalizeRelPath(relPath))
}

// ClassifyMetadataBase returns the directory-shared rank and parent-inheritable
// rank for a lowercase metadata sidecar basename (e.g. "movie.nfo", "tvshow.nfo").
// Zero values indicate an exact-stem-only sidecar.
func ClassifyMetadataBase(lowerBase string) (sharedRank, parentRank int) {
	switch lowerBase {
	case "movie.nfo":
		return 20, 0
	case "season.nfo":
		return 25, 0
	case "tvshow.nfo":
		return 30, 55
	case "album.nfo", "artist.nfo":
		return 35, 0
	default:
		return 0, 0
	}
}

// ClassifyArtworkStem classifies a lowercase artwork stem and extension rank into
// its canonical slot, media-item rank, container rank, and optional target stem.
func ClassifyArtworkStem(lowerStem string, extRank int) (ArtworkMatch, bool) {
	switch {
	case lowerStem == "poster":
		return ArtworkMatch{Slot: SlotPoster, Rank: 20 + extRank, ContainerRank: 10 + extRank, ExtRank: extRank, IsShared: true}, true
	case lowerStem == "folder":
		return ArtworkMatch{Slot: SlotPoster, Rank: 30 + extRank, ContainerRank: 20 + extRank, ExtRank: extRank, IsShared: true}, true
	case lowerStem == "backdrop":
		return ArtworkMatch{Slot: SlotBackdrop, Rank: 20 + extRank, ContainerRank: 10 + extRank, ExtRank: extRank, IsShared: true}, true
	case lowerStem == "fanart":
		return ArtworkMatch{Slot: SlotBackdrop, Rank: 30 + extRank, ContainerRank: 20 + extRank, ExtRank: extRank, IsShared: true}, true
	case strings.HasSuffix(lowerStem, "-poster"):
		return ArtworkMatch{
			Slot:       SlotPoster,
			Rank:       10 + extRank,
			ExtRank:    extRank,
			TargetStem: lowerStem[:len(lowerStem)-len("-poster")],
		}, true
	case strings.HasSuffix(lowerStem, "-backdrop"):
		return ArtworkMatch{
			Slot:       SlotBackdrop,
			Rank:       10 + extRank,
			ExtRank:    extRank,
			TargetStem: lowerStem[:len(lowerStem)-len("-backdrop")],
		}, true
	case strings.HasSuffix(lowerStem, "-fanart"):
		return ArtworkMatch{
			Slot:       SlotBackdrop,
			Rank:       15 + extRank,
			ExtRank:    extRank,
			TargetStem: lowerStem[:len(lowerStem)-len("-fanart")],
		}, true
	default:
		return ArtworkMatch{}, false
	}
}

// IsSharedContainerArtworkStem reports whether a lowercase stem is a directory-shared
// container artwork stem (poster, folder, backdrop, fanart, or season*-poster).
func IsSharedContainerArtworkStem(lowerStem string) bool {
	switch lowerStem {
	case "poster", "folder", "backdrop", "fanart":
		return true
	}
	return strings.HasPrefix(lowerStem, "season") && strings.HasSuffix(lowerStem, "-poster")
}

// IsParentInheritable reports whether a sidecar can be inherited by child directories
// (e.g. tvshow.nfo or series/season artwork in a show root directory).
func IsParentInheritable(kind Kind, relPath string) bool {
	switch kind {
	case KindMetadata:
		return EqualFoldASCII(CleanBase(relPath), "tvshow.nfo")
	case KindArtwork:
		return IsSharedContainerArtworkStem(LowerStem(relPath))
	default:
		return false
	}
}

// IsDirShared reports whether a sidecar applies to all media items in its directory
// rather than a single media filename stem.
func IsDirShared(kind Kind, relPath string) bool {
	switch kind {
	case KindMetadata:
		return containsFoldASCII(CleanBase(relPath), dirMetadataFilenames)
	case KindArtwork:
		return IsSharedContainerArtworkStem(LowerStem(relPath))
	default:
		return false
	}
}

// MatchesMediaStem reports whether a non-shared sidecar at relPath targets
// mediaLowerStem (exact stem for .nfo, exact or dot-prefixed stem for subtitles,
// or <stem>-poster/-backdrop/-fanart for artwork).
func MatchesMediaStem(kind Kind, relPath, mediaLowerStem string) bool {
	if mediaLowerStem == "" {
		return false
	}
	stem := LowerStem(relPath)
	switch kind {
	case KindSubtitle:
		return stem == mediaLowerStem ||
			(len(stem) > len(mediaLowerStem) && stem[len(mediaLowerStem)] == '.' && strings.HasPrefix(stem, mediaLowerStem))
	case KindMetadata:
		return stem == mediaLowerStem
	case KindArtwork:
		m, ok := ClassifyArtworkStem(stem, 0)
		return ok && !m.IsShared && m.TargetStem == mediaLowerStem
	default:
		return false
	}
}

// MatchesMetadata reports whether metaRelPath applies to mediaRelPath.
// In addition to same-directory exact-stem or directory-shared .nfo sidecars,
// tvshow.nfo in an immediate parent series directory matches episodes inside a
// season subdirectory (e.g. "Show/tvshow.nfo" matches "Show/Season 1/S01E01.mkv").
func MatchesMetadata(mediaRelPath, metaRelPath string) bool {
	if !IsMetadata(metaRelPath) {
		return false
	}
	mediaPath := NormalizeRelPath(mediaRelPath)
	metaPath := NormalizeRelPath(metaRelPath)
	mediaDir := CleanDir(mediaPath)
	metaDir := CleanDir(metaPath)
	metaBase := CleanBase(metaPath)

	if mediaDir != metaDir {
		if mediaDir != "." && CleanDir(mediaDir) == metaDir {
			return EqualFoldASCII(metaBase, "tvshow.nfo")
		}
		return false
	}

	mediaBase := CleanBase(mediaPath)
	mediaStem := mediaBase[:len(mediaBase)-len(CleanExt(mediaBase))]
	metaStem := metaBase[:len(metaBase)-len(CleanExt(metaBase))]
	if strings.EqualFold(metaStem, mediaStem) {
		return true
	}
	return containsFoldASCII(metaBase, dirMetadataFilenames)
}

// ParseSubtitle checks whether sidecarRelPath belongs to mediaRelPath (same
// directory and matching filename stem) and extracts language/flag hints.
func ParseSubtitle(mediaRelPath, sidecarRelPath string) (SubtitleInfo, bool) {
	return ParseSubtitleClean(NormalizeRelPath(mediaRelPath), NormalizeRelPath(sidecarRelPath))
}

// ParseSubtitleClean is ParseSubtitle for already-normalized relative paths.
func ParseSubtitleClean(mediaPath, sidecarPath string) (SubtitleInfo, bool) {
	ext := CleanExt(sidecarPath)
	codec, ok := SubtitleCodecForExt(ext)
	if !ok {
		return SubtitleInfo{}, false
	}

	if CleanDir(mediaPath) != CleanDir(sidecarPath) {
		return SubtitleInfo{}, false
	}

	mediaBase := CleanBase(mediaPath)
	mediaExt := CleanExt(mediaBase)
	mediaStem := mediaBase[:len(mediaBase)-len(mediaExt)]
	sidecarBase := CleanBase(sidecarPath)
	sidecarStem := sidecarBase[:len(sidecarBase)-len(ext)]

	var remainder string
	switch {
	case len(sidecarStem) == len(mediaStem) && strings.EqualFold(sidecarStem, mediaStem):
		remainder = ""
	case len(sidecarStem) > len(mediaStem) && sidecarStem[len(mediaStem)] == '.' && strings.EqualFold(sidecarStem[:len(mediaStem)], mediaStem):
		remainder = sidecarStem[len(mediaStem)+1:]
	default:
		return SubtitleInfo{}, false
	}

	info := SubtitleInfo{
		RelPath: sidecarPath,
		Codec:   codec,
		Title:   sidecarBase,
	}

	for remainder != "" {
		var rawTok string
		if dot := strings.IndexByte(remainder, '.'); dot >= 0 {
			rawTok = remainder[:dot]
			remainder = remainder[dot+1:]
		} else {
			rawTok = remainder
			remainder = ""
		}
		tok := strings.TrimSpace(rawTok)
		if tok == "" {
			continue
		}
		switch {
		case EqualFoldASCII(tok, "forced"):
			info.IsForced = true
		case EqualFoldASCII(tok, "default"):
			info.IsDefault = true
		case containsFoldASCII(tok, subtitleSkipFlagTokens):
			continue
		default:
			if info.Language == "" {
				lower := strings.ToLower(tok)
				if looksLikeLangTag(lower) {
					info.Language = lower
				}
			}
		}
	}

	return info, true
}

func looksLikeLangTag(s string) bool {
	if len(s) < 2 || len(s) > 12 {
		return false
	}
	for i, r := range s {
		if r == '-' || r == '_' {
			if i == 0 || i == len(s)-1 {
				return false
			}
			continue
		}
		if r < 'a' || r > 'z' {
			return false
		}
	}
	return true
}

// FormatSeasonPosterTarget returns the target stem prefix for a season poster in
// a series root directory (e.g. 0 -> "season-specials", 1 -> "season01").
func FormatSeasonPosterTarget(seasonNum int) string {
	if seasonNum == 0 {
		return "season-specials"
	}
	var buf [24]byte
	b := append(buf[:0], "season"...)
	if seasonNum >= 0 && seasonNum < 10 {
		b = append(b, '0', byte('0'+seasonNum))
	} else {
		b = strconv.AppendInt(b, int64(seasonNum), 10)
	}
	return string(b)
}

func joinDirChild(dir, name string) string {
	if dir == "" || dir == "." {
		return name
	}
	return dir + "/" + name
}

// MetadataCandidates returns the ordered list of local .nfo metadata candidate
// paths adjacent to cleanMediaPath (used when pre-walked hints are unavailable).
func MetadataCandidates(cleanMediaPath string) []string {
	dir := CleanDir(cleanMediaPath)
	ext := CleanExt(cleanMediaPath)
	stem := cleanMediaPath[:len(cleanMediaPath)-len(ext)]
	return []string{
		stem + ".nfo",
		joinDirChild(dir, "movie.nfo"),
		joinDirChild(dir, "tvshow.nfo"),
		joinDirChild(dir, "season.nfo"),
	}
}

// PosterCandidates returns the ordered list of local poster artwork candidate
// paths adjacent to cleanMediaPath.
func PosterCandidates(cleanMediaPath string) []string {
	dir := CleanDir(cleanMediaPath)
	ext := CleanExt(cleanMediaPath)
	stem := cleanMediaPath[:len(cleanMediaPath)-len(ext)]
	out := make([]string, 0, len(artworkExts)*3)
	for _, e := range artworkExts {
		out = append(out, stem+"-poster"+e)
	}
	for _, e := range artworkExts {
		out = append(out, joinDirChild(dir, "poster"+e))
	}
	for _, e := range artworkExts {
		out = append(out, joinDirChild(dir, "folder"+e))
	}
	return out
}

// BackdropCandidates returns the ordered list of local backdrop artwork candidate
// paths adjacent to cleanMediaPath.
func BackdropCandidates(cleanMediaPath string) []string {
	dir := CleanDir(cleanMediaPath)
	ext := CleanExt(cleanMediaPath)
	stem := cleanMediaPath[:len(cleanMediaPath)-len(ext)]
	out := make([]string, 0, len(artworkExts)*4)
	for _, e := range artworkExts {
		out = append(out, stem+"-backdrop"+e)
	}
	for _, e := range artworkExts {
		out = append(out, stem+"-fanart"+e)
	}
	for _, e := range artworkExts {
		out = append(out, joinDirChild(dir, "backdrop"+e))
	}
	for _, e := range artworkExts {
		out = append(out, joinDirChild(dir, "fanart"+e))
	}
	return out
}
