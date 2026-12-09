// Package metadatamodel provides pure, bounded, stdlib-only metadata domain
// rules, field-lock and override normalization, credit/person/genre/studio/tag
// and provider-ID sanitization, source merging, and detached-metadata manifest
// and conflict helpers with zero OS, database, or HTTP dependencies.
package metadatamodel

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// EditMaxBytes caps the serialized size of a single metadata edit request.
	EditMaxBytes = 1024 * 1024
	// ValueMaxBytes caps bounded free-text metadata fields (Overview, Role, etc.).
	ValueMaxBytes = 64 * 1024
	// ValueMaxName caps catalog-indexed title, sort-title, album, and music credit strings.
	ValueMaxName = 1024
	// ValueMaxEntries caps per-collection metadata entries (genres, tags, people, provider IDs).
	ValueMaxEntries = 1024
	// MaxProviderKeyBytes caps a provider identifier key in UTF-8 bytes.
	MaxProviderKeyBytes = 64
	// MaxProviderIDBytes caps a provider identifier value in UTF-8 bytes.
	MaxProviderIDBytes = 256
	// MaxIdentifierBytes caps catalog item, library, and session identifiers.
	MaxIdentifierBytes = 256
)

var (
	// ErrInvalidInput reports malformed or out-of-range metadata domain input.
	ErrInvalidInput = errors.New("invalid metadata input")
	// ErrRevisionConflict reports an optimistic concurrency mismatch on metadata edits.
	ErrRevisionConflict = errors.New("metadata revision conflict")
)

// ValidationError records per-field metadata validation failures.
type ValidationError struct {
	Fields map[string]string
}

func (err *ValidationError) Error() string {
	return "invalid metadata edit"
}

func (err *ValidationError) Unwrap() error {
	return ErrInvalidInput
}

// Person describes one normalized credit entry. SortOrder preserves explicit
// zero-based ordering.
type Person struct {
	Name, Role, Type string
	SortOrder        *int
}

// Values is the complete administrator-facing metadata value projection.
// Nullable scalars retain absence; collections always encode as arrays or maps.
type Values struct {
	Name                    string            `json:"Name"`
	SortName                string            `json:"SortName"`
	Overview                string            `json:"Overview"`
	OriginalTitle           string            `json:"OriginalTitle"`
	OfficialRating          string            `json:"OfficialRating"`
	ProductionYear          *int              `json:"ProductionYear"`
	PremiereDate            *time.Time        `json:"PremiereDate"`
	EndDate                 *time.Time        `json:"EndDate"`
	Status                  *string           `json:"Status"`
	CommunityRating         *float64          `json:"CommunityRating"`
	ProviderIDs             map[string]string `json:"ProviderIds"`
	Genres                  []string          `json:"Genres"`
	Tags                    []string          `json:"Tags"`
	Studios                 []string          `json:"Studios"`
	People                  []Person          `json:"People"`
	IndexNumber             *int              `json:"IndexNumber"`
	ParentIndexNumber       *int              `json:"ParentIndexNumber"`
	AirsBeforeSeasonNumber  *int              `json:"AirsBeforeSeasonNumber"`
	AirsAfterSeasonNumber   *int              `json:"AirsAfterSeasonNumber"`
	AirsBeforeEpisodeNumber *int              `json:"AirsBeforeEpisodeNumber"`
	Album                   string            `json:"Album"`
	Artists                 []string          `json:"Artists"`
	AlbumArtists            []string          `json:"AlbumArtists"`
}

// MarshalJSON ensures every collection field encodes as a JSON array or object
// rather than null.
func (values Values) MarshalJSON() ([]byte, error) {
	type wireValues Values
	return json.Marshal(wireValues(CompleteCollections(values)))
}

// Edit represents an administrator metadata patch with optimistic revision,
// sparse field overrides, and locked field names.
type Edit struct {
	Revision     string                     `json:"Revision"`
	Overrides    map[string]json.RawMessage `json:"Overrides"`
	LockedFields []string                   `json:"LockedFields"`
}

var valueFieldNames = []string{
	"Name", "SortName", "Overview", "OriginalTitle", "OfficialRating",
	"ProductionYear", "PremiereDate", "CommunityRating", "ProviderIds",
	"Genres", "Tags", "Studios", "People", "IndexNumber", "ParentIndexNumber",
	"Album", "Artists", "AlbumArtists",
	"Status", "EndDate", "AirsBeforeSeasonNumber", "AirsAfterSeasonNumber", "AirsBeforeEpisodeNumber",
}

// FieldNames returns a fresh slice of all canonical metadata value field names.
func FieldNames() []string {
	out := make([]string, len(valueFieldNames))
	copy(out, valueFieldNames)
	return out
}

// KnownField reports whether field is one of the canonical metadata value fields.
func KnownField(field string) bool {
	for _, known := range valueFieldNames {
		if field == known {
			return true
		}
	}
	return false
}

// InternalFieldName maps public wire field names to stored JSON object keys.
func InternalFieldName(field string) string {
	if field == "ProviderIds" {
		return "ProviderIDs"
	}
	return field
}

// ValidIdentifier reports whether value is a bounded, trimmed, NUL-free UTF-8
// catalog identifier.
func ValidIdentifier(value string) bool {
	return value != "" && strings.TrimSpace(value) == value && len(value) <= MaxIdentifierBytes &&
		utf8.ValidString(value) && !strings.ContainsRune(value, '\x00')
}

// NormalizeSeriesStatus canonicalizes the two supported series status values
// ("Continuing" and "Ended"). Absence is represented separately by a nil pointer.
func NormalizeSeriesStatus(value string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "continuing":
		return "Continuing", true
	case "ended":
		return "Ended", true
	default:
		return "", false
	}
}

// EditableFields returns the ordered list of metadata fields editable for
// itemType, or nil for non-editable item types.
func EditableFields(itemType string) []string {
	switch itemType {
	case "Movie", "Series", "Season", "Episode", "Audio", "Video", "MusicAlbum", "MusicArtist", "Folder":
	default:
		return nil
	}
	fields := make([]string, 0, len(valueFieldNames))
	for _, field := range valueFieldNames {
		if field == "Status" && itemType != "Series" ||
			(field == "AirsBeforeSeasonNumber" || field == "AirsAfterSeasonNumber" || field == "AirsBeforeEpisodeNumber") && itemType != "Episode" {
			continue
		}
		music := itemType == "Audio" || itemType == "MusicAlbum" || itemType == "MusicArtist"
		if (field == "Album" || field == "Artists" || field == "AlbumArtists") && !music {
			continue
		}
		// Structural season numbers are scanner facts. Editing an episode's
		// own number does not change its physical parent or season membership.
		if field == "ParentIndexNumber" && itemType != "Audio" ||
			field == "IndexNumber" && itemType != "Episode" && itemType != "Audio" {
			continue
		}
		fields = append(fields, field)
	}
	return fields
}

// ActiveControls filters controls down to fields editable for itemType.
func ActiveControls(itemType string, controls map[string]json.RawMessage) map[string]json.RawMessage {
	active := make(map[string]json.RawMessage, len(controls))
	for _, field := range EditableFields(itemType) {
		if value, exists := controls[field]; exists {
			active[field] = value
		}
	}
	return active
}

// InactiveFields returns canonical field names that have a saved override or
// lock but are inactive for the item's current type.
func InactiveFields(overrides, locked, activeOverrides, activeLocks map[string]json.RawMessage) []string {
	inactive := make([]string, 0)
	for _, field := range valueFieldNames {
		_, override := overrides[field]
		_, lock := locked[field]
		_, activeOverride := activeOverrides[field]
		_, activeLock := activeLocks[field]
		if (override || lock) && !activeOverride && !activeLock {
			inactive = append(inactive, field)
		}
	}
	return inactive
}

// SortedLockFields returns the sorted field names present in locked.
func SortedLockFields(locked map[string]json.RawMessage) []string {
	fields := make([]string, 0, len(locked))
	for field := range locked {
		fields = append(fields, field)
	}
	sort.Strings(fields)
	return fields
}

// NormalizeEdit validates and canonicalizes a metadata edit against the set of
// editable field names, cloning caller-owned buffers.
func NormalizeEdit(edit Edit, editable []string) (Edit, error) {
	fields := make(map[string]string)
	if revision, err := strconv.ParseInt(edit.Revision, 10, 64); err != nil || revision <= 0 || strconv.FormatInt(revision, 10) != edit.Revision {
		fields["Revision"] = "Must be a canonical positive integer revision."
	}
	if edit.Overrides == nil {
		fields["Overrides"] = "Must be an object, including when empty."
	}
	if edit.LockedFields == nil {
		fields["LockedFields"] = "Must be an array, including when empty."
	}
	if encoded, err := json.Marshal(edit); err != nil {
		fields["Overrides"] = "Contains invalid JSON values."
	} else if len(encoded) > EditMaxBytes {
		fields["Overrides"] = "The metadata edit must not exceed 1 MiB."
	}
	allowed := make(map[string]bool, len(editable))
	for _, field := range editable {
		if KnownField(field) {
			allowed[field] = true
		}
	}
	result := Edit{
		Revision:     edit.Revision,
		Overrides:    make(map[string]json.RawMessage, len(edit.Overrides)),
		LockedFields: make([]string, 0, len(edit.LockedFields)),
	}
	keys := make([]string, 0, len(edit.Overrides))
	for field := range edit.Overrides {
		keys = append(keys, field)
	}
	sort.Strings(keys)
	for _, field := range keys {
		if !KnownField(field) || !allowed[field] {
			fields[field] = "This metadata field is not editable."
			continue
		}
		value, err := NormalizeValue(field, edit.Overrides[field])
		if err != nil {
			fields[field] = err.Error()
			continue
		}
		result.Overrides[field] = value
	}
	seenLocks := make(map[string]bool, len(edit.LockedFields))
	for _, field := range edit.LockedFields {
		if !KnownField(field) || !allowed[field] {
			fields["LockedFields"] = "Contains an unknown or non-editable metadata field."
			continue
		}
		if seenLocks[field] {
			fields["LockedFields"] = "Must not contain duplicate fields."
			continue
		}
		seenLocks[field] = true
		result.LockedFields = append(result.LockedFields, field)
	}
	if len(fields) != 0 {
		return Edit{}, &ValidationError{Fields: fields}
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return Edit{}, fmt.Errorf("encode normalized metadata edit: %w", err)
	}
	if len(encoded) > EditMaxBytes {
		return Edit{}, &ValidationError{Fields: map[string]string{
			"Overrides": "The normalized metadata edit must not exceed 1 MiB.",
		}}
	}
	return result, nil
}

// NormalizeExistingEdit validates a metadata edit for an existing item whose
// type may have changed since earlier overrides/locks were saved. Inactive
// overrides may be kept unchanged or removed; new locks on inactive fields are
// rejected.
func NormalizeExistingEdit(edit Edit, itemType string, previousOverrides, previousLocks map[string]json.RawMessage) (Edit, error) {
	editable := EditableFields(itemType)
	active := make(map[string]bool, len(editable))
	allowed := append([]string(nil), editable...)
	for _, field := range editable {
		active[field] = true
	}
	for _, previous := range []map[string]json.RawMessage{previousOverrides, previousLocks} {
		for field := range previous {
			if !active[field] {
				allowed = append(allowed, field)
			}
		}
	}
	normalized, err := NormalizeEdit(edit, allowed)
	if err != nil {
		return Edit{}, err
	}
	fields := make(map[string]string)
	for field, value := range normalized.Overrides {
		if active[field] {
			continue
		}
		previous, exists := previousOverrides[field]
		canonical, err := NormalizeValue(field, previous)
		if !exists || err != nil || !bytes.Equal(value, canonical) {
			fields[field] = "This field is inactive for the current item type; keep its saved value or remove it."
		}
	}
	for _, field := range normalized.LockedFields {
		if _, exists := previousLocks[field]; !active[field] && !exists {
			fields["LockedFields"] = "Cannot add a lock for an inactive metadata field."
		}
	}
	if len(fields) != 0 {
		return Edit{}, &ValidationError{Fields: fields}
	}
	return normalized, nil
}

// DecodeValues decodes raw metadata JSON into a complete Values projection.
// Both the internal spelling ProviderIDs and public spelling ProviderIds are
// accepted; internal ProviderIDs wins when both are present.
func DecodeValues(raw []byte) (Values, error) {
	source, err := SourceObject(raw)
	if err != nil {
		return Values{}, err
	}
	public := make(map[string]json.RawMessage, len(valueFieldNames))
	for _, field := range valueFieldNames {
		value, exists := source[InternalFieldName(field)]
		if !exists {
			value, exists = source[field]
		}
		if exists {
			public[field] = value
		}
	}
	encoded, err := json.Marshal(public)
	if err != nil {
		return Values{}, fmt.Errorf("encode metadata values: %w", err)
	}
	var values Values
	if err := json.Unmarshal(encoded, &values); err != nil {
		return Values{}, fmt.Errorf("decode metadata values: %w", err)
	}
	values = CompleteCollections(values)
	for _, date := range []**time.Time{&values.PremiereDate, &values.EndDate} {
		if *date == nil {
			continue
		}
		utc := (*date).UTC()
		if utc.Year() < 1 || utc.Year() > 9999 {
			return Values{}, fmt.Errorf("metadata date is outside the UTC year range")
		}
		*date = &utc
	}
	if values.Status != nil {
		normalized, valid := NormalizeSeriesStatus(*values.Status)
		if !valid {
			return Values{}, fmt.Errorf("metadata series status is invalid")
		}
		values.Status = &normalized
	}
	for _, number := range []*int{values.AirsBeforeSeasonNumber, values.AirsAfterSeasonNumber, values.AirsBeforeEpisodeNumber} {
		if number != nil && (*number < 0 || *number > math.MaxInt32) {
			return Values{}, fmt.Errorf("metadata episode placement is outside the allowed range")
		}
	}
	return values, nil
}

// ComposeValues layers retained lock snapshots and manual overrides on top of
// automatic source JSON while preserving unknown source fields. Manual
// overrides take precedence over retained lock snapshots.
func ComposeValues(automatic []byte, overrides, locked map[string]json.RawMessage) (Values, []byte, error) {
	source, err := SourceObject(automatic)
	if err != nil {
		return Values{}, nil, err
	}
	for index, layer := range []map[string]json.RawMessage{locked, overrides} {
		for field, raw := range layer {
			if !KnownField(field) {
				return Values{}, nil, &ValidationError{Fields: map[string]string{
					field: "Unknown metadata field.",
				}}
			}
			normalize := NormalizeValue
			if index == 0 {
				normalize = NormalizeLockValue
			}
			value, err := normalize(field, raw)
			if err != nil {
				return Values{}, nil, &ValidationError{Fields: map[string]string{field: err.Error()}}
			}
			source[InternalFieldName(field)] = value
			if field == "ProviderIds" {
				delete(source, field)
			}
		}
	}
	encoded, err := json.Marshal(source)
	if err != nil {
		return Values{}, nil, fmt.Errorf("encode composed metadata source: %w", err)
	}
	values, err := DecodeValues(encoded)
	if err != nil {
		return Values{}, nil, err
	}
	complete, err := ValueObject(values)
	if err != nil {
		return Values{}, nil, err
	}
	for field, value := range complete {
		source[field] = value
	}
	delete(source, "ProviderIds")
	encoded, err = json.Marshal(source)
	if err != nil {
		return Values{}, nil, fmt.Errorf("encode effective metadata: %w", err)
	}
	return values, encoded, nil
}

// BuildProjection selectively replaces only fields controlled by an override or
// a lock in localSource, leaving optional source scalars, Kind, and unknown
// source fields intact.
func BuildProjection(localSource []byte, overrides, locked map[string]json.RawMessage, effective Values) ([]byte, error) {
	trimmed := bytes.TrimSpace(localSource)
	if (len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))) && len(overrides) == 0 && len(locked) == 0 {
		return nil, nil
	}
	source, err := SourceObject(localSource)
	if err != nil {
		return nil, err
	}
	values, err := ValueObject(effective)
	if err != nil {
		return nil, err
	}
	for _, controls := range []map[string]json.RawMessage{locked, overrides} {
		for field := range controls {
			if !KnownField(field) {
				return nil, &ValidationError{Fields: map[string]string{field: "Unknown metadata field."}}
			}
			internal := InternalFieldName(field)
			source[internal] = append(json.RawMessage(nil), values[internal]...)
			if field == "ProviderIds" {
				delete(source, field)
			}
		}
	}
	encoded, err := json.Marshal(source)
	if err != nil {
		return nil, fmt.Errorf("encode metadata item projection: %w", err)
	}
	return encoded, nil
}

// CompleteCollections replaces nil collection fields in values with empty
// non-nil slices and maps.
func CompleteCollections(values Values) Values {
	if values.ProviderIDs == nil {
		values.ProviderIDs = make(map[string]string)
	}
	if values.Genres == nil {
		values.Genres = []string{}
	}
	if values.Tags == nil {
		values.Tags = []string{}
	}
	if values.Studios == nil {
		values.Studios = []string{}
	}
	if values.People == nil {
		values.People = []Person{}
	}
	if values.Artists == nil {
		values.Artists = []string{}
	}
	if values.AlbumArtists == nil {
		values.AlbumArtists = []string{}
	}
	return values
}

// ValueObject encodes values into a map keyed by internal storage field names
// (using ProviderIDs instead of ProviderIds) with UTC timestamps.
func ValueObject(values Values) (map[string]json.RawMessage, error) {
	values = CompleteCollections(values)
	if values.PremiereDate != nil {
		utc := values.PremiereDate.UTC()
		values.PremiereDate = &utc
	}
	if values.EndDate != nil {
		utc := values.EndDate.UTC()
		values.EndDate = &utc
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return nil, fmt.Errorf("encode complete metadata values: %w", err)
	}
	object, err := ParseJSONObject(encoded)
	if err != nil {
		return nil, err
	}
	object["ProviderIDs"] = object["ProviderIds"]
	delete(object, "ProviderIds")
	return object, nil
}

// SourceObject decodes a raw metadata JSON object or returns an empty map when
// raw is empty, whitespace, or JSON null.
func SourceObject(raw []byte) (map[string]json.RawMessage, error) {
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

// ParseJSONObject parses a single UTF-8 JSON object into raw field values
// without converting unknown numbers through float64, rejecting duplicate keys
// and trailing tokens.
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

// NormalizeValue validates and canonicalizes a single manual override value
// for the named metadata field.
func NormalizeValue(field string, raw json.RawMessage) (json.RawMessage, error) {
	if !utf8.Valid(raw) || !json.Valid(raw) {
		return nil, fmt.Errorf("Must contain valid UTF-8 JSON.")
	}
	var value any
	switch field {
	case "Name", "SortName":
		text, err := StringValue(raw, true, ValueMaxName, true)
		if err != nil {
			return nil, err
		}
		value = text
	case "Overview", "OriginalTitle", "OfficialRating":
		text, err := StringValue(raw, false, ValueMaxBytes, false)
		if err != nil {
			return nil, err
		}
		value = text
	case "Album":
		text, err := StringValue(raw, false, ValueMaxName, true)
		if err != nil {
			return nil, err
		}
		value = text
	case "ProductionYear":
		number, err := IntegerValue(raw, 1, 9999)
		if err != nil {
			return nil, err
		}
		value = number
	case "IndexNumber":
		number, err := IntegerValue(raw, 0, math.MaxInt32)
		if err != nil || number == nil {
			return nil, fmt.Errorf("Must be an integer from 0 to 2147483647.")
		}
		value = number
	case "ParentIndexNumber", "AirsBeforeSeasonNumber", "AirsAfterSeasonNumber", "AirsBeforeEpisodeNumber":
		number, err := IntegerValue(raw, 0, math.MaxInt32)
		if err != nil {
			return nil, err
		}
		value = number
	case "PremiereDate", "EndDate":
		date, err := DateValue(raw)
		if err != nil {
			return nil, err
		}
		value = date
	case "Status":
		var status *string
		if err := json.Unmarshal(raw, &status); err != nil {
			return nil, fmt.Errorf("Must be Continuing, Ended, or null.")
		}
		if status != nil {
			normalized, valid := NormalizeSeriesStatus(*status)
			if !valid {
				return nil, fmt.Errorf("Must be Continuing, Ended, or null.")
			}
			status = &normalized
		}
		value = status
	case "CommunityRating":
		var rating *float64
		if err := json.Unmarshal(raw, &rating); err != nil || (rating != nil && (math.IsNaN(*rating) || math.IsInf(*rating, 0) || *rating < 0 || *rating > 10)) {
			return nil, fmt.Errorf("Must be a finite number from 0 to 10 or null.")
		}
		value = rating
	case "ProviderIds":
		providers, err := ProviderValues(raw)
		if err != nil {
			return nil, err
		}
		value = providers
	case "Artists", "AlbumArtists":
		names, err := NormalizeMusicCreditValues(raw)
		if err != nil {
			return nil, err
		}
		value = names
	case "Genres", "Tags", "Studios":
		names, err := StringValues(raw)
		if err != nil {
			return nil, err
		}
		value = names
	case "People":
		people, err := PeopleValues(raw)
		if err != nil {
			return nil, err
		}
		value = people
	default:
		return nil, fmt.Errorf("Unknown metadata field.")
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("Could not encode the metadata value.")
	}
	return encoded, nil
}

// NormalizeLockValue validates a retained lock snapshot value. Locks freeze
// accepted source values rather than new manual edits, preserving exact names,
// credits, and opaque provider IDs within type and size bounds.
func NormalizeLockValue(field string, raw json.RawMessage) (json.RawMessage, error) {
	if field == "ProviderIds" {
		object, err := ParseJSONObject(raw)
		if err != nil || len(object) > ValueMaxEntries {
			return nil, fmt.Errorf("Must be an object with at most %d provider IDs.", ValueMaxEntries)
		}
		for key, encoded := range object {
			var value string
			if err := json.Unmarshal(encoded, &value); err != nil {
				return nil, fmt.Errorf("Provider IDs must be strings.")
			}
			if err := ValidateLocalProviderID(key, value); err != nil {
				return nil, err
			}
		}
		return json.Marshal(object)
	}
	if field == "Artists" || field == "AlbumArtists" {
		values, err := AcceptedMusicStrings(raw)
		if err != nil {
			return nil, err
		}
		return json.Marshal(values)
	}
	if field != "Name" && field != "SortName" && field != "Album" {
		return NormalizeValue(field, raw)
	}
	if !utf8.Valid(raw) || !json.Valid(raw) {
		return nil, fmt.Errorf("Must contain valid UTF-8 JSON.")
	}
	text, err := StringValue(raw, false, ValueMaxName, false)
	if err != nil {
		return nil, err
	}
	return json.Marshal(text)
}

// StringValue decodes and validates a bounded UTF-8 JSON string without NUL bytes.
func StringValue(raw []byte, nonempty bool, maximum int, trim bool) (string, error) {
	var value *string
	if err := json.Unmarshal(raw, &value); err != nil || value == nil {
		return "", fmt.Errorf("Must be a string.")
	}
	text := *value
	if trim {
		text = strings.TrimSpace(text)
	}
	if !utf8.ValidString(text) || strings.ContainsRune(text, '\x00') || len(text) > maximum || (nonempty && strings.TrimSpace(text) == "") {
		if nonempty {
			return "", fmt.Errorf("Must be nonempty UTF-8 text without NUL, at most %d bytes.", maximum)
		}
		return "", fmt.Errorf("Must be UTF-8 text without NUL, at most %d bytes.", maximum)
	}
	return text, nil
}

// IntegerValue decodes and validates a nullable JSON integer within [minimum, maximum].
func IntegerValue(raw []byte, minimum, maximum int64) (*int, error) {
	var value *int64
	if err := json.Unmarshal(raw, &value); err != nil || (value != nil && (*value < minimum || *value > maximum)) {
		return nil, fmt.Errorf("Must be an integer from %d to %d or null.", minimum, maximum)
	}
	if value == nil {
		return nil, nil
	}
	number := int(*value)
	return &number, nil
}

// CanonicalProviderKey normalizes known ASCII provider keys to Goby's canonical
// casing while leaving unknown keys unchanged.
func CanonicalProviderKey(name string) string {
	switch strings.ToLower(name) {
	case "imdb":
		return "Imdb"
	case "tmdb":
		return "Tmdb"
	case "tvdb":
		return "Tvdb"
	case "musicbrainz":
		return "MusicBrainz"
	case "musicbrainzrecording":
		return "MusicBrainzRecording"
	case "musicbrainzrelease":
		return "MusicBrainzRelease"
	case "musicbrainzreleasegroup":
		return "MusicBrainzReleaseGroup"
	case "musicbrainzartist":
		return "MusicBrainzArtist"
	default:
		return name
	}
}

// ProviderKeyEqual matches a known ASCII provider name without allowing a
// Unicode lookalike from an imported identifier to select an adapter.
func ProviderKeyEqual(key, name string) bool {
	return strings.EqualFold(key, name) && !strings.ContainsFunc(key, func(ch rune) bool { return ch > unicode.MaxASCII })
}

// ValidateLocalProviderID bounds opaque provider metadata in imported or locked
// values without enforcing online adapter-specific identifier formats.
func ValidateLocalProviderID(key, value string) error {
	if !validProviderText(key, MaxProviderKeyBytes) {
		return fmt.Errorf("provider key must be bounded nonblank UTF-8 without control characters")
	}
	if !validProviderText(value, MaxProviderIDBytes) {
		return fmt.Errorf("provider ID must be bounded nonblank UTF-8 without control characters")
	}
	return nil
}

func validProviderText(value string, maximum int) bool {
	return len(value) <= maximum && utf8.ValidString(value) && strings.TrimSpace(value) != "" && !strings.ContainsFunc(value, unicode.IsControl)
}

// ProviderValues validates and canonicalizes a JSON object of provider IDs.
func ProviderValues(raw []byte) (map[string]string, error) {
	object, err := ParseJSONObject(raw)
	if err != nil || len(object) > ValueMaxEntries {
		return nil, fmt.Errorf("Must be an object with at most %d provider IDs.", ValueMaxEntries)
	}
	providers := make(map[string]string, len(object))
	for name, rawValue := range object {
		name = strings.TrimSpace(name)
		if name == "" || len(name) > MaxProviderKeyBytes || !IsASCII(name, "") {
			return nil, fmt.Errorf("Provider keys must be ASCII alphanumeric text from 1 to 64 bytes.")
		}
		value, err := StringValue(rawValue, true, MaxProviderIDBytes, true)
		if err != nil || !IsASCII(value, "._:-") {
			return nil, fmt.Errorf("Provider IDs must be bounded ASCII alphanumeric text with only ._:- separators.")
		}
		name = CanonicalProviderKey(name)
		if previous, exists := providers[name]; exists && previous != value {
			return nil, fmt.Errorf("Canonical provider keys must not have conflicting IDs.")
		}
		providers[name] = value
	}
	return providers, nil
}

// IsASCII reports whether every rune in value is ASCII alphanumeric or present
// in extra.
func IsASCII(value, extra string) bool {
	for _, character := range value {
		if character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' || character >= '0' && character <= '9' || strings.ContainsRune(extra, character) {
			continue
		}
		return false
	}
	return true
}

// StringValues validates and deduplicates a bounded JSON array of non-empty
// trimmed names (used for Genres, Tags, and Studios).
func StringValues(raw []byte) ([]string, error) {
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil || entries == nil || len(entries) > ValueMaxEntries {
		return nil, fmt.Errorf("Must be an array with at most %d names; use [] to clear it.", ValueMaxEntries)
	}
	names := make([]string, 0, len(entries))
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		name, err := StringValue(entry, true, ValueMaxBytes, true)
		if err != nil {
			return nil, err
		}
		if !seen[name] {
			names = append(names, name)
			seen[name] = true
		}
	}
	return names, nil
}

// NormalizeMusicCreditValues validates a JSON array of music artist or album
// artist credits, enforcing title-length bounds and rejecting control runes.
func NormalizeMusicCreditValues(raw json.RawMessage) ([]string, error) {
	values, err := StringValues(raw)
	if err != nil {
		return nil, err
	}
	for _, name := range values {
		if len(name) > ValueMaxName || strings.IndexFunc(name, unicode.IsControl) >= 0 {
			return nil, fmt.Errorf("Music credits must be bounded names without control characters.")
		}
	}
	return values, nil
}

// PeopleValues validates and normalizes a bounded JSON array of credit objects.
func PeopleValues(raw []byte) ([]Person, error) {
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil || entries == nil || len(entries) > ValueMaxEntries {
		return nil, fmt.Errorf("Must be an array with at most %d credits; use [] to clear it.", ValueMaxEntries)
	}
	people := make([]Person, 0, len(entries))
	for _, entry := range entries {
		fields, err := ParseJSONObject(entry)
		if err != nil {
			return nil, fmt.Errorf("Every credit must be an object.")
		}
		for field := range fields {
			if field != "Name" && field != "Role" && field != "Type" && field != "SortOrder" {
				return nil, fmt.Errorf("Credit objects may only contain Name, Role, Type, and SortOrder.")
			}
		}
		var person Person
		person.Name, err = StringValue(fields["Name"], true, ValueMaxBytes, true)
		if err != nil {
			return nil, fmt.Errorf("Every credit requires a bounded nonempty Name.")
		}
		person.Type, err = StringValue(fields["Type"], true, ValueMaxBytes, true)
		if err != nil {
			return nil, fmt.Errorf("Every credit requires a bounded nonempty Type.")
		}
		switch person.Type {
		case "Actor", "Director", "Writer", "Producer", "GuestStar", "Composer", "Conductor", "Lyricist":
		default:
			return nil, fmt.Errorf("Credit Type must be Actor, Director, Writer, Producer, GuestStar, Composer, Conductor, or Lyricist.")
		}
		if role, exists := fields["Role"]; exists {
			person.Role, err = StringValue(role, false, ValueMaxBytes, false)
			if err != nil {
				return nil, fmt.Errorf("Credit Role must be bounded UTF-8 text without NUL.")
			}
		}
		if order, exists := fields["SortOrder"]; exists {
			person.SortOrder, err = IntegerValue(order, 0, math.MaxInt32)
			if err != nil {
				return nil, fmt.Errorf("Credit SortOrder must be an integer from 0 to 2147483647 or null.")
			}
		}
		people = append(people, person)
	}
	return people, nil
}

// DateValue decodes and normalizes a nullable ISO date or strict RFC3339
// timestamp into UTC within years 1..9999.
func DateValue(raw []byte) (*time.Time, error) {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, nil
	}
	text, err := StringValue(raw, true, 64, false)
	if err != nil || !ValidDateSyntax(text) {
		return nil, fmt.Errorf("Must be an ISO date, strict RFC3339 timestamp, or null.")
	}
	value, err := time.Parse("2006-01-02", text)
	if err != nil {
		value, err = time.Parse(time.RFC3339Nano, text)
	}
	if err != nil || value.Year() < 1 || value.Year() > 9999 {
		return nil, fmt.Errorf("Must be a valid date in years 1 through 9999.")
	}
	value = value.UTC()
	if value.Year() < 1 || value.Year() > 9999 {
		return nil, fmt.Errorf("The UTC date must be in years 1 through 9999.")
	}
	return &value, nil
}

// ValidDateSyntax checks strict YYYY-MM-DD or RFC3339 timestamp syntax.
func ValidDateSyntax(text string) bool {
	if len(text) < 10 || text[4] != '-' || text[7] != '-' || !isDecimalDigits(text[:4]) || !isDecimalDigits(text[5:7]) || !isDecimalDigits(text[8:10]) {
		return false
	}
	if len(text) == 10 {
		return true
	}
	if len(text) < 20 || text[10] != 'T' || text[13] != ':' || text[16] != ':' || !isDecimalDigits(text[11:13]) || !isDecimalDigits(text[14:16]) || !isDecimalDigits(text[17:19]) {
		return false
	}
	zone := len(text) - 1
	if text[zone] != 'Z' {
		zone = len(text) - 6
		if zone < 19 || (text[zone] != '+' && text[zone] != '-') || text[zone+3] != ':' || !isDecimalDigits(text[zone+1:zone+3]) || !isDecimalDigits(text[zone+4:]) {
			return false
		}
		hour := (text[zone+1]-'0')*10 + text[zone+2] - '0'
		minute := (text[zone+4]-'0')*10 + text[zone+5] - '0'
		if hour > 23 || minute > 59 {
			return false
		}
	}
	return zone == 19 || (zone >= 21 && zone <= 29 && text[19] == '.' && isDecimalDigits(text[20:zone]))
}

func isDecimalDigits(text string) bool {
	if text == "" {
		return false
	}
	for _, character := range text {
		if character < '0' || character > '9' {
			return false
		}
	}
	return true
}

// AcceptedMusicStrings validates and deduplicates a bounded JSON array of
// verbatim music strings without control characters.
func AcceptedMusicStrings(raw []byte) ([]string, error) {
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil || entries == nil || len(entries) > MusicSourceMaxEntries {
		return nil, fmt.Errorf("must be an array with at most %d accepted names", MusicSourceMaxEntries)
	}
	names := make([]string, 0, len(entries))
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		name, err := AcceptedMusicText(entry)
		if err != nil {
			return nil, err
		}
		if !seen[name] {
			names = append(names, name)
			seen[name] = true
		}
	}
	return names, nil
}

// AcceptedMusicText validates a bounded UTF-8 music text string without NUL or
// control characters while preserving surrounding whitespace verbatim.
func AcceptedMusicText(raw []byte) (string, error) {
	text, err := StringValue(raw, false, ValueMaxName, false)
	if err != nil {
		return "", err
	}
	for _, character := range text {
		if unicode.IsControl(character) {
			return "", fmt.Errorf("accepted music text must not contain control characters")
		}
	}
	return text, nil
}
