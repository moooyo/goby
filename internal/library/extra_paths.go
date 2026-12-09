package library

import (
	"errors"
	"fmt"
	"io/fs"

	"github.com/moooyo/goby/internal/library/ingestparse"
)

type extraPathClassification = ingestparse.ExtraPathClassification

func classifyExtraPath(relative string, mode fs.FileMode) (extraPathClassification, error) {
	result, err := ingestparse.ClassifyExtraPath(relative, mode)
	if err != nil {
		if errors.Is(err, ingestparse.ErrInvalidInput) {
			return result, fmt.Errorf("%w: %s", ErrInvalidInput, err.Error())
		}
		return result, err
	}
	return result, nil
}

func extraDirectoryKind(name string) string {
	return ingestparse.ExtraDirectoryKind(name)
}

// classifyScannedThemePath adds the Movie-only outer extra boundary without
// changing the historical theme classifier used by other collection types.
func (state *scanState) classifyScannedThemePath(relative string, mode fs.FileMode) (themePathClassification, error) {
	result, err := ingestparse.ClassifyScannedThemePath(state.library.CollectionType, relative, mode)
	if err != nil {
		if errors.Is(err, ingestparse.ErrInvalidInput) {
			return result, fmt.Errorf("%w: %s", ErrInvalidInput, err.Error())
		}
		return result, err
	}
	return result, nil
}
