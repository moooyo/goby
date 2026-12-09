package library

import (
	"fmt"

	"github.com/moooyo/goby/internal/library/ingestparse"
)

// WithBasicVideoScanProbe uses a probe without optional seek analysis for
// ordinary video imports. The prober supplied to New still handles explicit
// media refreshes, audio, auxiliary resources, and other source operations.
func WithBasicVideoScanProbe(prober Prober) Option {
	return func(settings *storeOptions) error {
		if prober == nil || settings.basicVideoScanProbe != nil {
			return fmt.Errorf("%w: a single basic video scan prober is required", ErrInvalidInput)
		}
		settings.basicVideoScanProbe = prober
		return nil
	}
}

// WithBasicAudioScanProbe uses a probe without exhaustive packet/frame audio
// timing scans for ordinary audio imports in music and mixed libraries.
func WithBasicAudioScanProbe(prober Prober) Option {
	return func(settings *storeOptions) error {
		if prober == nil || settings.basicAudioScanProbe != nil {
			return fmt.Errorf("%w: a single basic audio scan prober is required", ErrInvalidInput)
		}
		settings.basicAudioScanProbe = prober
		return nil
	}
}

func scanIngestVideoLibrary(library Library) bool {
	return ingestparse.IsVideoIngestCollection(library.CollectionType)
}

func scanIngestMusicOrMixedLibrary(library Library) bool {
	return ingestparse.IsMusicOrMixedCollection(library.CollectionType)
}

func (state *scanState) scanProber(kind string, role scannedMediaRole) Prober {
	switch ingestparse.SelectScanProbeTier(
		state.library.CollectionType,
		kind,
		role == scannedRoleOrdinary,
		state.task.job.ForceProbe,
		state.store.basicVideoScanProbe != nil,
		state.store.basicAudioScanProbe != nil,
	) {
	case ingestparse.ProbeTierBasicVideo:
		return state.store.basicVideoScanProbe
	case ingestparse.ProbeTierBasicAudio:
		return state.store.basicAudioScanProbe
	default:
		return state.store.prober
	}
}
