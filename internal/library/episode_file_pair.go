package library

import (
	"github.com/moooyo/goby/internal/library/ingestparse"
	"github.com/moooyo/goby/internal/metadata"
)

func episodeFilePair(path string) (metadata.EpisodePair, bool) {
	pair, ok := ingestparse.ParseEpisodeFilePair(path)
	if !ok {
		return metadata.EpisodePair{}, false
	}
	return metadata.EpisodePair{Season: pair.Season, First: pair.First, Last: pair.Last}, true
}

// EpisodeEndNumber projects a filename fact without opening media or creating
// another item. An effective numbering override can suppress but not shift it.
func (item Item) EpisodeEndNumber() (int, bool) {
	if item.Type != "Episode" || item.IsFolder || item.Path == "" {
		return 0, false
	}
	pair, ok := episodeFilePair(item.Path)
	if !ok || item.IndexNumber != pair.First || item.ParentIndexNumber != pair.Season {
		return 0, false
	}
	return pair.Last, true
}
