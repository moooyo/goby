package library

import (
	"errors"
	"fmt"
	"io/fs"

	"github.com/moooyo/goby/internal/library/ingestparse"
)

type themePathKind = ingestparse.ThemePathKind

const (
	themePathKindNone  = ingestparse.ThemePathKindNone
	themePathKindSong  = ingestparse.ThemePathKindSong
	themePathKindVideo = ingestparse.ThemePathKindVideo
)

type themePathLayout = ingestparse.ThemePathLayout

const (
	themePathLayoutNone      = ingestparse.ThemePathLayoutNone
	themePathLayoutFile      = ingestparse.ThemePathLayoutFile
	themePathLayoutMusic     = ingestparse.ThemePathLayoutMusic
	themePathLayoutBackdrops = ingestparse.ThemePathLayoutBackdrops
)

type themePathClassification = ingestparse.ThemePathClassification

func classifyThemePath(relative string, mode fs.FileMode) (themePathClassification, error) {
	result, err := ingestparse.ClassifyThemePath(relative, mode)
	if err != nil {
		if errors.Is(err, ingestparse.ErrInvalidInput) {
			return result, fmt.Errorf("%w: %s", ErrInvalidInput, err.Error())
		}
		return result, err
	}
	return result, nil
}

func themePathDirectoryLayout(name string) themePathLayout {
	return ingestparse.ThemePathDirectoryLayout(name)
}

func themePathNameEqual(name, expected string) bool {
	return ingestparse.ThemePathNameEqual(name, expected)
}
