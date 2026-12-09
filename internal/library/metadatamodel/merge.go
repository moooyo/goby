package metadatamodel

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

const (
	// MusicSourceVersion is the persisted embedded music metadata schema version.
	// Existing version 1 sources remain valid across probe upgrades.
	MusicSourceVersion = 1
	// MusicSourceMaxBytes caps a serialized embedded music metadata document.
	MusicSourceMaxBytes = 1 << 20
	// MusicSourceMaxEntries caps per-field entries in an embedded music source.
	MusicSourceMaxEntries = 1024
)

// MusicSource records accepted embedded audio metadata separately from local
// NFO documents.
type MusicSource struct {
	Version           int               `json:"Version"`
	Name              string            `json:"Name,omitempty"`
	Album             string            `json:"Album,omitempty"`
	Artists           []string          `json:"Artists"`
	AlbumArtists      []string          `json:"AlbumArtists"`
	Composers         []string          `json:"Composers,omitempty"`
	Genres            []string          `json:"Genres,omitempty"`
	ProductionYear    *int              `json:"ProductionYear,omitempty"`
	PremiereDate      *time.Time        `json:"PremiereDate,omitempty"`
	IndexNumber       *int              `json:"IndexNumber,omitempty"`
	ParentIndexNumber *int              `json:"ParentIndexNumber,omitempty"`
	ProviderIDs       map[string]string `json:"ProviderIDs,omitempty"`
}

// ProbeMusicCredits chooses plural credits when present, otherwise falls back
// to a non-blank scalar credit.
func ProbeMusicCredits(plural []string, scalar string) []string {
	if len(plural) > 0 {
		return append([]string(nil), plural...)
	}
	if strings.TrimSpace(scalar) != "" {
		return []string{scalar}
	}
	return []string{}
}

// DecodeAcceptedMusicSource validates and decodes a versioned embedded music
// metadata JSON document. Empty, whitespace, null, or "{}" inputs return
// extracted=false with nil error.
func DecodeAcceptedMusicSource(raw []byte) (MusicSource, bool, error) {
	if len(raw) > MusicSourceMaxBytes {
		return MusicSource{}, false, fmt.Errorf("accepted music source exceeds the byte limit")
	}
	object, err := SourceObject(raw)
	if err != nil {
		return MusicSource{}, false, fmt.Errorf("decode accepted music source: %w", err)
	}
	if len(object) == 0 {
		return MusicSource{}, false, nil
	}
	for field := range object {
		switch field {
		case "Version", "Name", "Album", "Artists", "AlbumArtists", "Composers", "Genres",
			"ProductionYear", "PremiereDate", "IndexNumber", "ParentIndexNumber", "ProviderIDs":
		default:
			return MusicSource{}, false, fmt.Errorf("accepted music source contains an unknown field")
		}
	}
	music := MusicSource{Artists: []string{}, AlbumArtists: []string{}}
	if err := json.Unmarshal(object["Version"], &music.Version); err != nil || music.Version != MusicSourceVersion {
		return MusicSource{}, false, fmt.Errorf("accepted music source must have Version 1")
	}
	for _, field := range []struct {
		name  string
		value *string
	}{
		{name: "Name", value: &music.Name},
		{name: "Album", value: &music.Album},
	} {
		if value, exists := object[field.name]; exists {
			*field.value, err = AcceptedMusicText(value)
			if err != nil {
				return MusicSource{}, false, fmt.Errorf("read accepted music %s: %w", field.name, err)
			}
		}
	}
	for _, field := range []struct {
		name   string
		values *[]string
	}{
		{name: "Artists", values: &music.Artists},
		{name: "AlbumArtists", values: &music.AlbumArtists},
		{name: "Composers", values: &music.Composers},
		{name: "Genres", values: &music.Genres},
	} {
		if value, exists := object[field.name]; exists {
			*field.values, err = AcceptedMusicStrings(value)
			if err != nil {
				return MusicSource{}, false, fmt.Errorf("read accepted music %s: %w", field.name, err)
			}
		}
	}
	if err := DecodeExtendedMusicFields(object, &music); err != nil {
		return MusicSource{}, false, err
	}
	return music, true, nil
}

// DecodeExtendedMusicFields validates and decodes extended descriptive music
// fields (year, premiere date, track/disc numbers, provider IDs) into music.
func DecodeExtendedMusicFields(object map[string]json.RawMessage, music *MusicSource) error {
	for _, entry := range []struct {
		name   string
		target any
	}{
		{"ProductionYear", &music.ProductionYear},
		{"PremiereDate", &music.PremiereDate},
		{"IndexNumber", &music.IndexNumber},
		{"ParentIndexNumber", &music.ParentIndexNumber},
		{"ProviderIDs", &music.ProviderIDs},
	} {
		raw, exists := object[entry.name]
		if !exists {
			continue
		}
		field := entry.name
		if field == "ProviderIDs" {
			field = "ProviderIds"
		}
		canonical, err := NormalizeValue(field, raw)
		if err != nil || json.Unmarshal(canonical, entry.target) != nil {
			return fmt.Errorf("invalid accepted music %s", entry.name)
		}
	}
	for _, credits := range [][]string{music.Composers, music.Genres} {
		for _, name := range credits {
			if strings.TrimSpace(name) == "" {
				return fmt.Errorf("accepted music credit must be nonempty")
			}
		}
	}
	return nil
}

// MergeAcceptedMusicSource retains sparse local fields while accepted music
// facts own the music-specific values. Source versions never enter metadata.
func MergeAcceptedMusicSource(localSource, musicSource []byte) ([]byte, error) {
	music, extracted, err := DecodeAcceptedMusicSource(musicSource)
	if err != nil {
		return nil, err
	}
	return MergeAcceptedMusicMetadata(localSource, music, extracted)
}

// MergeAcceptedMusicMetadata merges decoded music facts into localSource bytes
// while preserving local titles and unknown JSON fields/numbers.
func MergeAcceptedMusicMetadata(localSource []byte, music MusicSource, extracted bool) ([]byte, error) {
	if !extracted {
		return bytes.Clone(localSource), nil
	}
	local, err := SourceObject(localSource)
	if err != nil {
		return nil, err
	}
	name, err := AcceptedMusicObjectName(local, music, "")
	if err != nil {
		return nil, err
	}
	if name != "" {
		local["Name"], err = json.Marshal(name)
		if err != nil {
			return nil, fmt.Errorf("encode accepted music name: %w", err)
		}
	}
	if music.Album == "" {
		delete(local, "Album")
	} else {
		local["Album"], err = json.Marshal(music.Album)
		if err != nil {
			return nil, fmt.Errorf("encode accepted music album: %w", err)
		}
	}
	local["Artists"], err = json.Marshal(music.Artists)
	if err != nil {
		return nil, fmt.Errorf("encode accepted music artists: %w", err)
	}
	local["AlbumArtists"], err = json.Marshal(music.AlbumArtists)
	if err != nil {
		return nil, fmt.Errorf("encode accepted album artists: %w", err)
	}
	if err := MergeExtendedMusicFields(local, music); err != nil {
		return nil, err
	}
	merged, err := json.Marshal(local)
	if err != nil {
		return nil, fmt.Errorf("encode accepted music metadata: %w", err)
	}
	return merged, nil
}

// MergeExtendedMusicFields fills absent local NFO descriptive fields with
// admitted embedded music fields and merges MusicBrainz provider IDs without
// clobbering existing local entries.
func MergeExtendedMusicFields(local map[string]json.RawMessage, source MusicSource) error {
	values := make(map[string]any)
	if len(source.Composers) > 0 {
		people := make([]Person, 0, len(source.Composers))
		for index, name := range source.Composers {
			order := index
			people = append(people, Person{Name: name, Type: "Composer", SortOrder: &order})
		}
		values["People"] = people
	}
	if len(source.Genres) > 0 {
		values["Genres"] = source.Genres
	}
	if source.ProductionYear != nil {
		values["ProductionYear"] = source.ProductionYear
	}
	if source.PremiereDate != nil {
		values["PremiereDate"] = source.PremiereDate
	}
	if source.IndexNumber != nil {
		values["IndexNumber"] = source.IndexNumber
	}
	if source.ParentIndexNumber != nil {
		values["ParentIndexNumber"] = source.ParentIndexNumber
	}
	for key, value := range values {
		if _, exists := local[key]; exists {
			continue
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return fmt.Errorf("encode accepted music field: %w", err)
		}
		local[key] = encoded
	}
	if len(source.ProviderIDs) > 0 {
		providers := make(map[string]string, len(source.ProviderIDs))
		for key, value := range source.ProviderIDs {
			providers[key] = value
		}
		if raw, exists := local["ProviderIDs"]; exists {
			var original map[string]string
			if json.Unmarshal(raw, &original) != nil {
				return fmt.Errorf("invalid local music provider IDs")
			}
			known := make(map[string]string)
			for key, value := range original {
				canonical := key
				switch {
				case ProviderKeyEqual(key, "musicbrainzrecording"):
					canonical = "MusicBrainzRecording"
				case ProviderKeyEqual(key, "musicbrainzrelease"):
					canonical = "MusicBrainzRelease"
				case ProviderKeyEqual(key, "musicbrainzreleasegroup"):
					canonical = "MusicBrainzReleaseGroup"
				case ProviderKeyEqual(key, "musicbrainzartist"):
					canonical = "MusicBrainzArtist"
				}
				if previous, exists := known[canonical]; exists && previous != value {
					return fmt.Errorf("conflicting local MusicBrainz provider IDs")
				}
				known[canonical], providers[canonical] = value, value
			}
		}
		encoded, err := json.Marshal(providers)
		if err != nil {
			return fmt.Errorf("encode accepted music provider IDs: %w", err)
		}
		local["ProviderIDs"] = encoded
	}
	return nil
}

// AcceptedMusicMetadataHash returns the lowercase hex SHA-256 of music when
// extracted is true, or empty string otherwise.
func AcceptedMusicMetadataHash(music MusicSource, extracted bool) (string, error) {
	if !extracted {
		return "", nil
	}
	encoded, err := json.Marshal(music)
	if err != nil {
		return "", fmt.Errorf("encode accepted music source: %w", err)
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

// AcceptedMusicMetadataName resolves the effective display name from local
// metadata JSON, falling back to embedded music Name and then fallback.
func AcceptedMusicMetadataName(localSource []byte, music MusicSource, fallback string) (string, error) {
	local, err := SourceObject(localSource)
	if err != nil {
		return "", err
	}
	return AcceptedMusicObjectName(local, music, fallback)
}

// AcceptedMusicObjectName resolves the effective display name from a parsed
// local metadata map, falling back to embedded music Name and then fallback.
func AcceptedMusicObjectName(local map[string]json.RawMessage, music MusicSource, fallback string) (string, error) {
	if raw, exists := local["Name"]; exists {
		name, err := StringValue(raw, false, ValueMaxName, false)
		if err != nil {
			return "", fmt.Errorf("read accepted local name: %w", err)
		}
		if name != "" {
			return name, nil
		}
	}
	if music.Name != "" {
		return music.Name, nil
	}
	return fallback, nil
}

// DecodeProviderIDMap decodes a JSON provider ID object, returning nil on empty
// or malformed input.
func DecodeProviderIDMap(raw json.RawMessage) map[string]string {
	if len(raw) == 0 {
		return nil
	}
	var ids map[string]string
	if err := json.Unmarshal(raw, &ids); err != nil {
		return nil
	}
	return ids
}

// MergeOnlineSource overlays online metadata fields onto base while merging
// ProviderIDs key-by-key so independent base provider IDs are preserved.
func MergeOnlineSource(base, online []byte) ([]byte, error) {
	values, err := SourceObject(base)
	if err != nil {
		return nil, err
	}
	source, err := SourceObject(online)
	if err != nil {
		return nil, err
	}
	for key, value := range source {
		if key == "ProviderIDs" {
			baseIDs := DecodeProviderIDMap(values["ProviderIDs"])
			onlineIDs := DecodeProviderIDMap(value)
			if len(baseIDs) > 0 || len(onlineIDs) > 0 {
				merged := make(map[string]string, len(baseIDs)+len(onlineIDs))
				for k, v := range baseIDs {
					merged[k] = v
				}
				for k, v := range onlineIDs {
					merged[k] = v
				}
				encoded, err := json.Marshal(merged)
				if err != nil {
					return nil, err
				}
				values[key] = encoded
			}
			continue
		}
		values[key] = value
	}
	return json.Marshal(values)
}

// PruneSupersededOnlineProviderIDs strips any ProviderIDs entry from online
// that conflicts with an explicit local NFO/source ProviderIDs change between
// previousBase and currentBase, so newly imported local IDs are not clobbered
// by stale online metadata while preserving manual Identify when local IDs did
// not change.
func PruneSupersededOnlineProviderIDs(currentBase, previousBase, online []byte) ([]byte, bool, error) {
	onlineValues, err := SourceObject(online)
	if err != nil {
		return nil, false, err
	}
	onlineIDs := DecodeProviderIDMap(onlineValues["ProviderIDs"])
	if len(onlineIDs) == 0 {
		return online, false, nil
	}
	currentValues, err := SourceObject(currentBase)
	if err != nil {
		return nil, false, err
	}
	currentIDs := DecodeProviderIDMap(currentValues["ProviderIDs"])
	if len(currentIDs) == 0 {
		return online, false, nil
	}
	prevValues, err := SourceObject(previousBase)
	if err != nil {
		return nil, false, err
	}
	prevIDs := DecodeProviderIDMap(prevValues["ProviderIDs"])
	pruned := false
	for k, localVal := range currentIDs {
		if localVal == "" || localVal == prevIDs[k] {
			continue
		}
		if onlineVal, exists := onlineIDs[k]; exists && onlineVal != localVal {
			delete(onlineIDs, k)
			pruned = true
		}
	}
	if !pruned {
		return online, false, nil
	}
	if len(onlineIDs) == 0 {
		delete(onlineValues, "ProviderIDs")
	} else {
		encoded, err := json.Marshal(onlineIDs)
		if err != nil {
			return nil, false, err
		}
		onlineValues["ProviderIDs"] = encoded
	}
	updated, err := json.Marshal(onlineValues)
	if err != nil {
		return nil, false, err
	}
	return updated, true, nil
}

// ComposeAcceptedMetadataSource layers accepted music and online sources onto
// localSource in canonical precedence order.
func ComposeAcceptedMetadataSource(localSource, musicSource, onlineSource []byte) ([]byte, error) {
	merged, err := MergeAcceptedMusicSource(localSource, musicSource)
	if err != nil {
		return nil, err
	}
	if string(onlineSource) != "{}" {
		merged, err = MergeOnlineSource(merged, onlineSource)
		if err != nil {
			return nil, err
		}
	}
	return merged, nil
}
