package nfoparse

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"strings"
	"unicode/utf8"
)

// EpisodePairBindingField is the private JSON property storing merged
// multi-episode NFO source provenance inside a catalog item's local_metadata.
const EpisodePairBindingField = "_EpisodePairBinding"

// DigestHex returns the lowercase hex-encoded SHA-256 digest of raw NFO bytes.
func DigestHex(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

// DescribeFromDocument projects display name, folded sort name, and overview
// from an optional parsed NFO document with fallbackName as the default title.
// When sortFold is nil, strings.ToLower is used.
func DescribeFromDocument(fallbackName string, doc *Document, sortFold func(string) string) (name, sortName, overview string) {
	if sortFold == nil {
		sortFold = strings.ToLower
	}
	if doc == nil {
		return fallbackName, sortFold(fallbackName), ""
	}
	name = fallbackName
	if doc.Name != "" {
		name = doc.Name
	}
	sortName = name
	if doc.SortName != "" {
		sortName = doc.SortName
	}
	return name, sortFold(sortName), doc.Overview
}

// NormalizeEpisodeNumbering reconciles episode and season numbers from an NFO
// document against the hierarchy established by filenames and folders.
// Conflicting parent season numbers are stripped from the returned Document
// copy and reported via conflict=true.
func NormalizeEpisodeNumbering(doc *Document, index, parent int, parentDefined bool) (*Document, int, int, bool) {
	if doc == nil {
		return nil, index, parent, false
	}
	copied := *doc
	if copied.IndexNumber != nil {
		index = *copied.IndexNumber
	}
	conflict := copied.ParentIndexNumber != nil && parentDefined && *copied.ParentIndexNumber != parent
	if conflict {
		copied.ParentIndexNumber = nil
	} else if copied.ParentIndexNumber != nil {
		parent = *copied.ParentIndexNumber
	}
	return &copied, index, parent, conflict
}

// NormalizeSeasonNumbering strips a conflicting season IndexNumber from a
// Season NFO document and reports whether a conflict occurred.
func NormalizeSeasonNumbering(doc *Document, itemType string, index int) (*Document, bool) {
	if itemType != "Season" || doc == nil || doc.IndexNumber == nil || *doc.IndexNumber == index {
		return doc, false
	}
	copied := *doc
	copied.IndexNumber = nil
	return &copied, true
}

// MatchesTargetNumbering reports whether any explicit episode/season numbers in
// doc agree with expectedIndex and expectedParent.
func MatchesTargetNumbering(doc *Document, expectedIndex, expectedParent int) bool {
	if doc == nil {
		return false
	}
	if doc.IndexNumber != nil && *doc.IndexNumber != expectedIndex {
		return false
	}
	if doc.ParentIndexNumber != nil && *doc.ParentIndexNumber != expectedParent {
		return false
	}
	return true
}

// HasDescriptiveContent reports whether doc carries at least one non-empty
// descriptive metadata field. Empty or unknown-only NFO documents return false
// so local rereads do not trigger destructive metadata resets.
func HasDescriptiveContent(doc *Document) bool {
	if doc == nil {
		return false
	}
	if strings.TrimSpace(doc.Name+doc.SortName+doc.OriginalTitle+doc.Overview+doc.OfficialRating) != "" {
		return true
	}
	if doc.ProductionYear != nil || doc.PremiereDate != nil || doc.EndDate != nil ||
		doc.Status != nil || doc.CommunityRating != nil ||
		doc.AirsBeforeSeasonNumber != nil || doc.AirsAfterSeasonNumber != nil || doc.AirsBeforeEpisodeNumber != nil {
		return true
	}
	return len(doc.ProviderIDs)+len(doc.Genres)+len(doc.Tags)+len(doc.Studios)+len(doc.People) > 0
}

// ReusableProjectionMatch normalizes current for itemType and compares the
// resulting Document projection against previous.
func ReusableProjectionMatch(previous, current *Document, itemType string, index, parentIndex int, parentDefined bool) bool {
	projection := current
	switch itemType {
	case "Episode":
		projection, _, _, _ = NormalizeEpisodeNumbering(current, index, parentIndex, parentDefined)
	case "Season":
		projection, _ = NormalizeSeasonNumbering(current, itemType, index)
	}
	return reflect.DeepEqual(projection, previous)
}

// ParseJSONObject strictly decodes a single valid UTF-8 JSON object without
// duplicate keys, retaining raw JSON bytes so unknown integers avoid float64
// precision loss.
func ParseJSONObject(raw []byte) (map[string]json.RawMessage, error) {
	if !utf8.Valid(raw) {
		return nil, fmt.Errorf("must contain valid UTF-8 JSON")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return nil, fmt.Errorf("must be a JSON object")
	}
	object := make(map[string]json.RawMessage)
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, fmt.Errorf("must be a valid JSON object")
		}
		key, ok := token.(string)
		if !ok {
			return nil, fmt.Errorf("must have string object keys")
		}
		if _, exists := object[key]; exists {
			return nil, fmt.Errorf("must not contain duplicate object keys")
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, fmt.Errorf("must contain valid JSON values")
		}
		object[key] = value
	}
	if end, err := decoder.Token(); err != nil || end != json.Delim('}') {
		return nil, fmt.Errorf("must be a complete JSON object")
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, fmt.Errorf("must contain exactly one JSON object")
	}
	return object, nil
}

// SourceJSONObject decodes a stored local-metadata JSON object, returning an
// empty map when raw is blank or JSON null.
func SourceJSONObject(raw []byte) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return make(map[string]json.RawMessage), nil
	}
	object, err := ParseJSONObject(raw)
	if err != nil {
		return nil, fmt.Errorf("decode metadata source object: %w", err)
	}
	return object, nil
}

// EncodeLocalLayer refreshes every known Document field inside previousRaw
// while preserving unknown top-level fields and unchanged known fields
// (including nested extensions). Changed fields are replaced as a unit.
// If pairField is non-empty, pairJSON is stored under it when non-empty or
// deleted when empty. Returns (nil, nil) when doc is nil.
func EncodeLocalLayer(doc *Document, previousRaw []byte, pairField string, pairJSON json.RawMessage) ([]byte, error) {
	if doc == nil {
		return nil, nil
	}
	object, err := SourceJSONObject(previousRaw)
	if err != nil {
		return nil, err
	}
	known, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	values, err := SourceJSONObject(known)
	if err != nil {
		return nil, err
	}
	var previousKnown map[string]json.RawMessage
	if len(previousRaw) != 0 {
		var previous Document
		if err := json.Unmarshal(previousRaw, &previous); err != nil {
			return nil, err
		}
		encoded, err := json.Marshal(previous)
		if err != nil {
			return nil, err
		}
		previousKnown, err = SourceJSONObject(encoded)
		if err != nil {
			return nil, err
		}
	}
	for field, value := range values {
		if _, exists := object[field]; exists && bytes.Equal(previousKnown[field], value) {
			continue
		}
		object[field] = value
	}
	if pairField != "" {
		delete(object, pairField)
		if len(pairJSON) != 0 {
			object[pairField] = pairJSON
		}
	}
	return json.Marshal(object)
}

// DecodeLocalLayer decodes a stored local_metadata JSON blob into a Document,
// extracting the optional private EpisodePairBindingField raw JSON and
// returning a cloned copy of raw. Empty or "null" input returns all nils.
func DecodeLocalLayer(raw []byte) (*Document, json.RawMessage, []byte, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil, nil, nil
	}
	var decoded struct {
		Document
		Pair json.RawMessage `json:"_EpisodePairBinding"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, nil, nil, err
	}
	var pairRaw json.RawMessage
	if trimmed := bytes.TrimSpace(decoded.Pair); len(trimmed) != 0 && !bytes.Equal(trimmed, []byte("null")) {
		pairRaw = append(json.RawMessage(nil), trimmed...)
	}
	return &decoded.Document, pairRaw, append([]byte(nil), raw...), nil
}

// RecoveryBindingValid reports whether NFO recovery provenance fields are
// bounded and non-empty.
func RecoveryBindingValid(directory, root, path string, changeNS int64) bool {
	return directory != "" && root != "" && path != "" && len(path) <= 4096 && changeNS >= 0
}

// FormatRecoveryVersion builds the deterministic recovery version stamp for an
// observed NFO file from its identity, size, timestamps, and raw bytes.
func FormatRecoveryVersion(fileID string, size, modNS, changeNS int64, data []byte) string {
	if fileID == "" || changeNS <= 0 || int64(len(data)) != size {
		return ""
	}
	return fmt.Sprintf("%s:%d:%d:%d:%x", fileID, size, modNS, changeNS, sha256.Sum256(data))
}

// PrimaryRecoveryCandidate reports whether observedPath is the primary sidecar
// candidate eligible for NFO recovery. Movie fallback ("movie.nfo") and folder
// types other than Series/Season are excluded.
func PrimaryRecoveryCandidate(folder bool, itemType, observedPath string, candidates []string) bool {
	if folder && itemType != "Series" && itemType != "Season" {
		return false
	}
	return len(candidates) != 0 && filepath.ToSlash(candidates[0]) == observedPath &&
		!(itemType == "Movie" && strings.EqualFold(filepath.Base(observedPath), "movie.nfo"))
}

// TrustedRecoveryDocument enforces the stricter acceptance contract required
// before retaining original NFO bytes for future corruption recovery.
func TrustedRecoveryDocument(doc *Document, itemType string, isPrimary, isPairedFile, hasPairBinding, parentDefined bool,
	expectedIndex, expectedParent, physicalSeason int, physicalSeasonValid bool, rawData []byte) bool {
	if doc == nil || !isPrimary {
		return false
	}
	switch itemType {
	case "Episode":
		if isPairedFile {
			return hasPairBinding
		}
		return parentDefined && expectedIndex > 0 &&
			(doc.IndexNumber == nil || *doc.IndexNumber == expectedIndex) &&
			(doc.ParentIndexNumber == nil || *doc.ParentIndexNumber == expectedParent)
	case "Season":
		return physicalSeasonValid && physicalSeason == expectedIndex &&
			(doc.IndexNumber == nil || *doc.IndexNumber == physicalSeason) &&
			SeasonMatchesRecovery(rawData, physicalSeason)
	default:
		return true
	}
}
