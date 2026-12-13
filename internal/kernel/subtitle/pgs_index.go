package subtitle

import (
	"encoding/binary"
	"errors"
)

const (
	// DefaultPGSWindowMS is the default deterministic window duration (60s)
	// for chunked Blu-ray PGS (.sup) streaming.
	DefaultPGSWindowMS int64 = 60_000

	pgsMagic0 byte = 0x50 // 'P'
	pgsMagic1 byte = 0x47 // 'G'

	pgsSegTypePCS byte = 0x16 // Presentation Composition Segment
	pgsSegTypeEND byte = 0x80 // End of Display Set Segment

	pgsCompStateNormal           byte = 0x00
	pgsCompStateAcquisitionPoint byte = 0x40
	pgsCompStateEpochStart       byte = 0x80
)

// ErrInvalidPGS is returned when a buffer does not contain valid Blu-ray PGS
// (.sup) framing.
var ErrInvalidPGS = errors.New("subtitle: invalid PGS .sup stream")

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

type pgsDisplaySet struct {
	ptsMS     int64
	startByte int64
	endByte   int64
	isKey     bool // Epoch Start (0x80) or Acquisition Point (0x40)
	isClear   bool // composition_object_count == 0
}

// BuildPGSWindowManifest scans a raw Blu-ray PGS (.sup) stream and partitions
// it into deterministic time windows where every window's byte range begins at
// an Epoch Start or Acquisition Point display set so clients can seek and
// decode any window independently without downloading the entire .sup file.
func BuildPGSWindowManifest(sup []byte, windowMS int64) (PGSWindowManifest, error) {
	if windowMS <= 0 {
		windowMS = DefaultPGSWindowMS
	}
	manifest := PGSWindowManifest{
		Version:    1,
		WindowMS:   windowMS,
		TotalBytes: int64(len(sup)),
		Windows:    []PGSWindowEntry{},
	}
	if len(sup) == 0 {
		return manifest, nil
	}

	// Parse all display sets bounded by END (0x80) segments.
	var sets []pgsDisplaySet
	offset := 0
	dsStart := -1
	var dsPTS int64
	dsHasPCS := false
	dsIsKey := false
	dsIsClear := false
	validPackets := 0

	for offset+13 <= len(sup) {
		if sup[offset] != pgsMagic0 || sup[offset+1] != pgsMagic1 {
			if validPackets == 0 {
				return PGSWindowManifest{}, ErrInvalidPGS
			}
			// Stop cleanly on trailing garbage after valid PGS packets.
			break
		}
		pts90k := binary.BigEndian.Uint32(sup[offset+2 : offset+6])
		segType := sup[offset+10]
		segLen := int(binary.BigEndian.Uint16(sup[offset+11 : offset+13]))
		pktEnd := offset + 13 + segLen
		if pktEnd > len(sup) {
			if validPackets == 0 {
				return PGSWindowManifest{}, ErrInvalidPGS
			}
			break
		}
		validPackets++

		if dsStart < 0 {
			dsStart = offset
			dsPTS = int64(pts90k) / 90
			dsHasPCS = false
			dsIsKey = false
			dsIsClear = false
		}

		if segType == pgsSegTypePCS && segLen >= 11 {
			payload := sup[offset+13 : pktEnd]
			dsPTS = int64(pts90k) / 90
			dsHasPCS = true
			compState := payload[7]
			dsIsKey = compState == pgsCompStateEpochStart || compState == pgsCompStateAcquisitionPoint
			dsIsClear = payload[10] == 0
		}

		offset = pktEnd

		if segType == pgsSegTypeEND {
			if dsHasPCS || dsStart >= 0 {
				sets = append(sets, pgsDisplaySet{
					ptsMS:     dsPTS,
					startByte: int64(dsStart),
					endByte:   int64(offset),
					isKey:     dsIsKey,
					isClear:   dsIsClear,
				})
			}
			dsStart = -1
			dsHasPCS = false
		}
	}
	if validPackets == 0 {
		return PGSWindowManifest{}, ErrInvalidPGS
	}
	if dsStart >= 0 && dsHasPCS {
		sets = append(sets, pgsDisplaySet{
			ptsMS:     dsPTS,
			startByte: int64(dsStart),
			endByte:   int64(offset),
			isKey:     dsIsKey,
			isClear:   dsIsClear,
		})
	}
	if len(sets) == 0 {
		return manifest, nil
	}

	// Track the latest Epoch Start / Acquisition Point index at or before each display set.
	lastKeyIdx := make([]int, len(sets))
	curKey := 0
	for i, ds := range sets {
		if ds.isKey {
			curKey = i
		}
		lastKeyIdx[i] = curKey
	}

	var maxPTS int64
	for _, ds := range sets {
		if ds.ptsMS > maxPTS {
			maxPTS = ds.ptsMS
		}
	}
	manifest.DurationMS = maxPTS + windowMS
	numWindows := int(maxPTS/windowMS) + 1

	// Group display sets into time windows [w*windowMS, (w+1)*windowMS).
	// Also carry an active cue across a window boundary: if the last display set
	// strictly before window w was NOT a clear cue, rewind the window start to
	// that cue's epoch key so seeking straight into window w still renders the
	// subtitle already on screen at the window boundary.
	firstInWin := make([]int, numWindows)
	lastInWin := make([]int, numWindows)
	countInWin := make([]int, numWindows)
	for w := range numWindows {
		firstInWin[w] = -1
		lastInWin[w] = -1
	}

	for i, ds := range sets {
		w := int(ds.ptsMS / windowMS)
		if w < 0 {
			w = 0
		}
		if w >= numWindows {
			w = numWindows - 1
		}
		if firstInWin[w] < 0 {
			firstInWin[w] = i
		}
		lastInWin[w] = i
		countInWin[w]++
	}

	manifest.Windows = make([]PGSWindowEntry, 0, numWindows)
	prevSetIdx := -1
	for w := 0; w < numWindows; w++ {
		startSet := firstInWin[w]
		endSet := lastInWin[w]

		// Carry an active un-cleared cue across the boundary into window w.
		if prevSetIdx >= 0 && !sets[prevSetIdx].isClear {
			if startSet < 0 {
				startSet = prevSetIdx
				endSet = prevSetIdx
			} else {
				startSet = prevSetIdx
			}
		}

		if lastInWin[w] >= 0 {
			prevSetIdx = lastInWin[w]
		}
		if startSet < 0 || endSet < 0 {
			continue
		}

		// Rewind start byte to the controlling Epoch Start / Acquisition Point.
		keyIdx := lastKeyIdx[startSet]
		byteStart := sets[keyIdx].startByte
		byteEnd := sets[endSet].endByte
		if byteEnd <= byteStart {
			continue
		}

		manifest.Windows = append(manifest.Windows, PGSWindowEntry{
			Index:      w,
			StartMS:    int64(w) * windowMS,
			EndMS:      int64(w+1) * windowMS,
			ByteOffset: byteStart,
			ByteLength: byteEnd - byteStart,
			CueCount:   countInWin[w],
		})
	}

	return manifest, nil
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
