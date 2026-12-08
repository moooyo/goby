//go:build linux

package transcode

import "context"

// generatedAudioInputObserver follows generatedInputObserver's owned-reader
// contract. It is a leaf primitive; runner and manager admission are unchanged.
type generatedAudioInputObserver = GeneratedPipeObserver[RawGeneratedAudioInputEvidence]

// NewGeneratedAudioInputObserver creates a bounded pipe observer for per-rendition audio input stats.
func NewGeneratedAudioInputObserver(ctx context.Context, options []RawGeneratedAudioInputOptions, report func(RawGeneratedAudioInputEvidence), cancel func()) (*GeneratedPipeObserver[RawGeneratedAudioInputEvidence], error) {
	return newGeneratedAudioInputObserver(ctx, options, report, cancel)
}

// cancel, when present, must tolerate concurrent repeated calls, as a
// context.CancelFunc does. A failing reader closes the whole set independently
// of that callback; callback completion is not the reader-join authority.
func newGeneratedAudioInputObserver(ctx context.Context, options []RawGeneratedAudioInputOptions, report func(RawGeneratedAudioInputEvidence), cancel func()) (*generatedAudioInputObserver, error) {
	if ctx == nil || len(options) < 1 || len(options) > MaxHLSRenditions {
		return nil, ErrInvalidOptions
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var seen [MaxHLSRenditions]bool
	for _, option := range options {
		if err := validateRawGeneratedAudioInputOptions(option); err != nil {
			return nil, err
		}
		if seen[option.Rendition] {
			return nil, ErrInvalidOptions
		}
		seen[option.Rendition] = true
	}
	return newGeneratedPipeObserver(ctx, len(options), cancel, func(index int, onEvidence func(int, RawGeneratedAudioInputEvidence), onFail func(error)) (generatedPipeParser, error) {
		var parser *generatedAudioInputWriter
		var err error
		parser, err = newGeneratedAudioInputWriter(options[index], func(evidence RawGeneratedAudioInputEvidence) {
			onEvidence(evidence.Rendition, evidence)
			if report != nil {
				report(evidence)
			}
		}, func() { onFail(parser.err) })
		return parser, err
	})
}
