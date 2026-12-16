package subtitle

const (
	// DefaultPGSWindowMS is the default deterministic window duration (60s)
	// for chunked Blu-ray PGS (.sup) streaming.
	DefaultPGSWindowMS int64 = 60_000
)

// PGSWindowEntry describes one self-contained byte slice inside a .sup blob
// covering display sets within [StartMS, EndMS). ByteOffset is automatically
// rewound to the most recent Epoch Start or Acquisition Point display set so
// every window decodes independently after arbitrary seeks.
type PGSWindowEntry struct {
	Index      int   `json:"index"`
	StartMS    int64 `json:"start_ms"`
	EndMS      int64 `json:"end_ms"`
	ByteOffset int64 `json:"byte_offset"`
	ByteLength int64 `json:"byte_length"`
	CueCount   int   `json:"cue_count"`
}

// PGSWindowManifest describes the complete chunked streaming index for a PGS
// subtitle track.
type PGSWindowManifest struct {
	Version    int              `json:"version"`
	WindowMS   int64            `json:"window_ms"`
	DurationMS int64            `json:"duration_ms"`
	TotalBytes int64            `json:"total_bytes"`
	Windows    []PGSWindowEntry `json:"windows"`
}

// FindPGSWindow looks up a window entry by its deterministic window index.
func (m PGSWindowManifest) FindPGSWindow(windowIndex int) (PGSWindowEntry, bool) {
	// Binary search since manifest.Windows is sorted by ascending Index.
	lo, hi := 0, len(m.Windows)-1
	for lo <= hi {
		mid := lo + (hi-lo)/2
		idx := m.Windows[mid].Index
		if idx == windowIndex {
			return m.Windows[mid], true
		}
		if idx < windowIndex {
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return PGSWindowEntry{}, false
}
