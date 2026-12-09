package server

import (
	"encoding/json"
	"unicode/utf8"

	"github.com/moooyo/goby/internal/embydto"
	"github.com/moooyo/goby/internal/identity"
)

// embyUserConfiguration aliases embydto.UserConfiguration to preserve the
// fresh Emby 4.9.5.0 viewer wire contract while keeping DTO projection pure.
type embyUserConfiguration = embydto.UserConfiguration

func defaultUserConfiguration() embyUserConfiguration {
	return embydto.DefaultUserConfiguration()
}

func projectUserConfiguration(raw json.RawMessage) embyUserConfiguration {
	result := embydto.ProjectUserConfiguration(raw)
	if len(raw) == 0 || len(raw) > 1<<20 || !utf8.Valid(raw) || !embydto.ValidJSONUnicode(raw) {
		return result
	}
	preferences := identity.ProjectUserConfiguration(raw)
	result.AudioLanguagePreference = preferences.AudioLanguagePreference
	result.SubtitleLanguagePreference = preferences.SubtitleLanguagePreference
	return result
}
