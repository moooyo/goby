package library

import "fmt"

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
	return library.CollectionType == "movies" || library.CollectionType == "tvshows" || library.CollectionType == "mixed"
}

func scanIngestMusicOrMixedLibrary(library Library) bool {
	return library.CollectionType == "music" || library.CollectionType == "mixed"
}

func (state *scanState) scanProber(kind string, role scannedMediaRole) Prober {
	if role == scannedRoleOrdinary && !state.task.job.ForceProbe {
		if kind == "video" && scanIngestVideoLibrary(state.library) && state.store.basicVideoScanProbe != nil {
			return state.store.basicVideoScanProbe
		}
		if kind == "audio" && scanIngestMusicOrMixedLibrary(state.library) && state.store.basicAudioScanProbe != nil {
			return state.store.basicAudioScanProbe
		}
	}
	return state.store.prober
}
