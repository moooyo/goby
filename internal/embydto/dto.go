package embydto

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// TicksPerSecond is the number of 100-nanosecond Emby / .NET ticks per second.
const TicksPerSecond int64 = 10_000_000

// ErrInvalidDate indicates a timestamp string failed bounded ISO-8601 parsing.
var ErrInvalidDate = errors.New("invalid ISO-8601 timestamp")

// DurationToTicks converts a Go duration into 100-nanosecond Emby ticks.
func DurationToTicks(d time.Duration) int64 {
	return int64(d / (100 * time.Nanosecond))
}

// TicksToDuration converts 100-nanosecond Emby ticks into a Go duration.
func TicksToDuration(ticks int64) time.Duration {
	return time.Duration(ticks) * (100 * time.Nanosecond)
}

// FormatTicksSeconds formats non-negative Emby ticks as a fixed-point decimal
// seconds string (e.g. 15_000_000 -> "1.5000000" or whole seconds trimmed when
// exact).
func FormatTicksSeconds(ticks int64) string {
	neg := ticks < 0
	if neg {
		ticks = -ticks
	}
	secs := ticks / TicksPerSecond
	frac := ticks % TicksPerSecond
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	b.WriteString(strconv.FormatInt(secs, 10))
	if frac > 0 {
		b.WriteByte('.')
		// Write 7-digit zero-padded fractional ticks, trimming trailing zeros.
		var digits [7]byte
		v := frac
		for i := 6; i >= 0; i-- {
			digits[i] = byte('0' + v%10)
			v /= 10
		}
		end := 7
		for end > 0 && digits[end-1] == '0' {
			end--
		}
		b.Write(digits[:end])
	}
	return b.String()
}

// FormatISO8601UTC formats t in canonical RFC3339Nano UTC form matching Emby
// JSON timestamp serialization.
func FormatISO8601UTC(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

// ParseISO8601Date parses an RFC3339 / RFC3339Nano timestamp bounded to years
// 1..9999.
func ParseISO8601Date(raw string) (time.Time, error) {
	value, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil || value.Year() < 1 || value.Year() > 9999 {
		return time.Time{}, ErrInvalidDate
	}
	return value, nil
}

// UserData is the pure wire input for constructing an Emby UserItemDataDto map.
type UserData struct {
	ItemID                string
	PlaybackPositionTicks int64
	PlayCount             int
	IsFavorite            bool
	Played                bool
	LastPlayedDate        *time.Time
	UnplayedItemCount     *int
	Rating                *float64
	Likes                 *bool
	HideFromResume        bool
}

// BuildUserDataDTO formats UserData into the Emby UserItemDataDto JSON map.
func BuildUserDataDTO(data UserData, includeItemID bool) map[string]any {
	result := map[string]any{
		"PlaybackPositionTicks": data.PlaybackPositionTicks,
		"PlayCount":             data.PlayCount,
		"IsFavorite":            data.IsFavorite,
		"Played":                data.Played,
	}
	if includeItemID {
		result["ItemId"] = data.ItemID
	}
	if data.LastPlayedDate != nil {
		result["LastPlayedDate"] = data.LastPlayedDate.UTC()
	}
	if data.UnplayedItemCount != nil {
		result["UnplayedItemCount"] = *data.UnplayedItemCount
	}
	if data.Rating != nil {
		result["Rating"] = *data.Rating
	}
	if data.Likes != nil {
		result["Likes"] = *data.Likes
	}
	if data.HideFromResume {
		result["HideFromResume"] = true
	}
	return result
}

// ImageInfo describes a single indexed artwork entry for Emby ImageTags and
// BackdropImageTags projection.
type ImageInfo struct {
	ImageType string
	Tag       string
	Width     int
	Height    int
}

// ImageTagBuilder accumulates Emby ImageTags, BackdropImageTags, and optional
// PrimaryImageAspectRatio from a stream of images without requiring callers to
// allocate an intermediate slice.
type ImageTagBuilder struct {
	limit            int
	unlimited        bool
	enabledTypes     map[string]bool
	tags             map[string]string
	backdrops        []string
	primaryAspect    float64
	hasPrimaryAspect bool
}

// NewImageTagBuilder creates a builder enforcing limit (when >= 0; pass -1 for
// unlimited) and optional lowercase enabledTypes allowlist.
func NewImageTagBuilder(limit int, enabledTypes map[string]bool) ImageTagBuilder {
	return ImageTagBuilder{
		limit:        limit,
		unlimited:    limit < 0,
		enabledTypes: enabledTypes,
		tags:         make(map[string]string),
		backdrops:    make([]string, 0),
	}
}

// Add incorporates a single artwork record into the accumulated tags.
func (b *ImageTagBuilder) Add(imageType, tag string, width, height int) {
	if (!b.unlimited && b.limit == 0) || (len(b.enabledTypes) > 0 && !b.enabledTypes[strings.ToLower(imageType)]) {
		return
	}
	if imageType == "Backdrop" {
		if b.unlimited || len(b.backdrops) < b.limit {
			b.backdrops = append(b.backdrops, tag)
		}
		return
	}
	if _, found := b.tags[imageType]; !found {
		b.tags[imageType] = tag
		if imageType == "Primary" && height > 0 {
			b.primaryAspect = float64(width) / float64(height)
			b.hasPrimaryAspect = true
		}
	}
}

// Apply writes ImageTags, BackdropImageTags, and (when requested and available)
// PrimaryImageAspectRatio onto item.
func (b *ImageTagBuilder) Apply(item map[string]any, includeAspectRatio bool) {
	item["ImageTags"] = b.tags
	item["BackdropImageTags"] = b.backdrops
	if b.hasPrimaryAspect && includeAspectRatio {
		item["PrimaryImageAspectRatio"] = b.primaryAspect
	}
}

// BuildImageTags builds Emby ImageTags, BackdropImageTags, and an optional
// PrimaryImageAspectRatio from a slice of ImageInfo records.
func BuildImageTags(images []ImageInfo, limit int, enabledTypes map[string]bool) (tags map[string]string, backdrops []string, primaryAspectRatio *float64) {
	b := NewImageTagBuilder(limit, enabledTypes)
	for _, img := range images {
		b.Add(img.ImageType, img.Tag, img.Width, img.Height)
	}
	if b.hasPrimaryAspect {
		ratio := b.primaryAspect
		return b.tags, b.backdrops, &ratio
	}
	return b.tags, b.backdrops, nil
}

// UserConfiguration models the Emby UserConfiguration wire DTO projected from
// persisted client preferences.
type UserConfiguration struct {
	AudioLanguagePreference    string `json:",omitempty"`
	SubtitleLanguagePreference string `json:",omitempty"`
	DisplayMissingEpisodes     bool
	EnableLocalPassword        bool
	EnableNextEpisodeAutoPlay  bool
	HidePlayedInLatest         bool
	HidePlayedInMoreLikeThis   bool
	HidePlayedInSuggestions    bool
	IntroSkipMode              string
	LatestItemsExcludes        []string
	MyMediaExcludes            []string
	OrderedViews               []string
	PlayDefaultAudioTrack      bool
	RememberAudioSelections    bool
	RememberSubtitleSelections bool
	ResumeRewindSeconds        int32
	SubtitleMode               string
}

// DefaultUserConfiguration returns the baseline Emby 4.9.5.0 viewer defaults
// with opt-in intro skipping disabled.
func DefaultUserConfiguration() UserConfiguration {
	return UserConfiguration{
		EnableNextEpisodeAutoPlay:  true,
		HidePlayedInLatest:         true,
		IntroSkipMode:              "None",
		LatestItemsExcludes:        []string{},
		MyMediaExcludes:            []string{},
		OrderedViews:               []string{},
		PlayDefaultAudioTrack:      true,
		RememberAudioSelections:    true,
		RememberSubtitleSelections: true,
		SubtitleMode:               "Smart",
	}
}

// ProjectUserConfiguration projects persisted JSON preference bytes into a
// validated Emby UserConfiguration DTO, falling back to safe defaults for
// missing, malformed, or out-of-range fields.
func ProjectUserConfiguration(raw json.RawMessage) UserConfiguration {
	result := DefaultUserConfiguration()
	if len(raw) == 0 || len(raw) > 1<<20 || !utf8.Valid(raw) || !ValidJSONUnicode(raw) {
		return result
	}
	var values map[string]json.RawMessage
	if json.Unmarshal(raw, &values) != nil || values == nil {
		return result
	}
	for _, field := range []struct {
		name   string
		target *bool
	}{
		{"DisplayMissingEpisodes", &result.DisplayMissingEpisodes},
		{"EnableLocalPassword", &result.EnableLocalPassword},
		{"EnableNextEpisodeAutoPlay", &result.EnableNextEpisodeAutoPlay},
		{"HidePlayedInLatest", &result.HidePlayedInLatest},
		{"HidePlayedInMoreLikeThis", &result.HidePlayedInMoreLikeThis},
		{"HidePlayedInSuggestions", &result.HidePlayedInSuggestions},
		{"PlayDefaultAudioTrack", &result.PlayDefaultAudioTrack},
		{"RememberAudioSelections", &result.RememberAudioSelections},
		{"RememberSubtitleSelections", &result.RememberSubtitleSelections},
	} {
		var value *bool
		if json.Unmarshal(values[field.name], &value) == nil && value != nil {
			*field.target = *value
		}
	}
	for _, field := range []struct {
		name   string
		target *[]string
	}{
		{"OrderedViews", &result.OrderedViews},
		{"LatestItemsExcludes", &result.LatestItemsExcludes},
		{"MyMediaExcludes", &result.MyMediaExcludes},
	} {
		var value []string
		if json.Unmarshal(values[field.name], &value) != nil || value == nil || len(value) > 1024 {
			continue
		}
		valid := true
		for _, id := range value {
			if id == "" || len(id) > 256 || !utf8.ValidString(id) || strings.TrimSpace(id) != id || strings.IndexFunc(id, unicode.IsControl) >= 0 {
				valid = false
				break
			}
		}
		if valid {
			*field.target = append([]string{}, value...)
		}
	}
	for _, field := range []struct {
		name    string
		target  *string
		allowed []string
	}{
		{"SubtitleMode", &result.SubtitleMode, []string{"Default", "Always", "OnlyForced", "None", "Smart", "HearingImpaired"}},
		{"IntroSkipMode", &result.IntroSkipMode, []string{"ShowButton", "AutoSkip", "None"}},
	} {
		var value string
		if json.Unmarshal(values[field.name], &value) != nil {
			continue
		}
		for _, allowed := range field.allowed {
			if value == allowed {
				*field.target = value
				break
			}
		}
	}
	var rewind *int32
	if json.Unmarshal(values["ResumeRewindSeconds"], &rewind) == nil && rewind != nil && *rewind >= 0 {
		result.ResumeRewindSeconds = *rewind
	}
	return result
}

// ValidJSONUnicode rejects unpaired UTF-16 surrogate escape sequences in JSON
// strings while retaining valid surrogate pairs and literal U+FFFD text.
func ValidJSONUnicode(data []byte) bool {
	hexUnit := func(value []byte) (uint16, bool) {
		if len(value) != 4 {
			return 0, false
		}
		var result uint16
		for _, digit := range value {
			result <<= 4
			switch {
			case digit >= '0' && digit <= '9':
				result += uint16(digit - '0')
			case digit >= 'a' && digit <= 'f':
				result += uint16(digit-'a') + 10
			case digit >= 'A' && digit <= 'F':
				result += uint16(digit-'A') + 10
			default:
				return 0, false
			}
		}
		return result, true
	}
	for index := 0; index < len(data); index++ {
		if data[index] != '"' {
			continue
		}
		for index++; index < len(data) && data[index] != '"'; index++ {
			if data[index] != '\\' {
				continue
			}
			index++
			if index >= len(data) {
				return false
			}
			if data[index] != 'u' {
				continue
			}
			if index+4 >= len(data) {
				return false
			}
			unit, ok := hexUnit(data[index+1 : index+5])
			if !ok {
				return false
			}
			index += 4
			if unit >= 0xdc00 && unit <= 0xdfff {
				return false
			}
			if unit < 0xd800 || unit > 0xdbff {
				continue
			}
			if index+6 >= len(data) || data[index+1] != '\\' || data[index+2] != 'u' {
				return false
			}
			low, ok := hexUnit(data[index+3 : index+7])
			if !ok || low < 0xdc00 || low > 0xdfff {
				return false
			}
			index += 6
		}
	}
	return true
}
