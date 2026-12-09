package library

import (
	"encoding/json"
	"time"

	"github.com/moooyo/goby/internal/library/metadatamodel"
	"github.com/moooyo/goby/internal/media"
)

func normalizeMusicCreditValues(raw json.RawMessage) ([]string, error) {
	return metadatamodel.NormalizeMusicCreditValues(raw)
}

func probeMusicCredits(plural []string, scalar string) []string {
	return metadatamodel.ProbeMusicCredits(plural, scalar)
}

func extendedMusicSource(facts media.MusicMetadata, source *musicMetadataSource) {
	source.Composers = append([]string(nil), facts.Composers...)
	source.Genres = append([]string(nil), facts.Genres...)
	if facts.TrackNumber > 0 {
		value := facts.TrackNumber
		source.IndexNumber = &value
	}
	if facts.DiscNumber > 0 {
		value := facts.DiscNumber
		source.ParentIndexNumber = &value
	}
	if facts.Year > 0 {
		value := facts.Year
		source.ProductionYear = &value
	}
	if len(facts.Date) == len("2006-01-02") {
		value, err := time.Parse("2006-01-02", facts.Date)
		if err == nil {
			source.PremiereDate = &value
		}
	}
	if len(facts.ProviderIDs) > 0 {
		source.ProviderIDs = make(map[string]string, len(facts.ProviderIDs))
		for key, value := range facts.ProviderIDs {
			source.ProviderIDs[key] = value
		}
	}
}

func decodeExtendedMusicFields(object map[string]json.RawMessage, music *musicMetadataSource) error {
	return metadatamodel.DecodeExtendedMusicFields(object, music)
}

func mergeExtendedMusicFields(local map[string]json.RawMessage, source musicMetadataSource) error {
	return metadatamodel.MergeExtendedMusicFields(local, source)
}

type albumMusicMetadata struct {
	seen                      bool
	year                      int
	date                      string
	providers                 map[string]string
	genres, composers         []string
	genreNames, composerNames map[string]bool
}

func (album *albumMusicMetadata) add(facts media.MusicMetadata) bool {
	if !album.seen {
		album.seen, album.year, album.date = true, facts.Year, facts.Date
		album.providers = make(map[string]string)
		for _, key := range []string{"MusicBrainzRelease", "MusicBrainzReleaseGroup"} {
			if id := facts.ProviderIDs[key]; id != "" {
				album.providers[key] = id
			}
		}
		album.genreNames, album.composerNames = make(map[string]bool), make(map[string]bool)
	} else {
		if album.year != facts.Year {
			album.year = 0
		}
		if album.date != facts.Date {
			album.date = ""
		}
		for key, value := range album.providers {
			if facts.ProviderIDs[key] != value {
				delete(album.providers, key)
			}
		}
	}
	for _, entry := range []struct {
		values []string
		target *[]string
		seen   map[string]bool
	}{
		{facts.Genres, &album.genres, album.genreNames}, {facts.Composers, &album.composers, album.composerNames},
	} {
		for _, name := range entry.values {
			if entry.seen[name] {
				continue
			}
			if len(*entry.target) >= musicSourceMaxEntries {
				return false
			}
			*entry.target = append(*entry.target, name)
			entry.seen[name] = true
		}
	}
	return true
}

func (album *albumMusicMetadata) apply(source *musicMetadataSource) {
	source.Genres, source.Composers, source.ProviderIDs = album.genres, album.composers, album.providers
	if album.year > 0 {
		year := album.year
		source.ProductionYear = &year
	}
	if len(album.date) == len("2006-01-02") {
		value, err := time.Parse("2006-01-02", album.date)
		if err == nil {
			source.PremiereDate = &value
		}
	}
}
