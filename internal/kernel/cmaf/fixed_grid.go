package cmaf

import "math"

// minFixedGridTailMS folds short container tails into the final full segment.
// This avoids advertising a trailing video segment that may contain no frames.
const minFixedGridTailMS int64 = 250

// FixedGridSchedule is a window-relative segment timeline. It does not depend
// on source keyframes or materialize a segment list.
type FixedGridSchedule struct {
	durationMS int64
	gridMS     int64
	count      int64
}

// NewFixedGridSchedule builds a timeline for [0, durationMS). A non-positive
// duration represents an open-ended grid with no known final segment.
func NewFixedGridSchedule(durationMS, gridMS int64) FixedGridSchedule {
	if gridMS <= 0 {
		gridMS = DefaultSegmentDurationMS
	}
	schedule := FixedGridSchedule{durationMS: durationMS, gridMS: gridMS}
	if durationMS > 0 {
		full, tail := durationMS/gridMS, durationMS%gridMS
		if full == 0 || tail >= minFixedGridTailMS {
			full++
		}
		schedule.count = full
	}
	return schedule
}

// Count returns the number of segments, or zero when the duration is unknown.
func (s FixedGridSchedule) Count() int64 { return s.count }

// SegmentAt resolves a numbered segment in constant time. An open-ended grid
// permits numbered segments without a known EOF.
func (s FixedGridSchedule) SegmentAt(index int64) (SegmentSpec, bool) {
	if index < 0 {
		return SegmentSpec{}, false
	}
	if s.count > 0 {
		if index >= s.count {
			return SegmentSpec{}, false
		}
		start := index * s.gridMS
		if index == s.count-1 {
			return SegmentSpec{StartMS: start, EndMS: s.durationMS}, true
		}
		return SegmentSpec{StartMS: start, EndMS: start + s.gridMS}, true
	}
	if s.gridMS <= 0 || index > (math.MaxInt64-s.gridMS)/s.gridMS {
		return SegmentSpec{}, false
	}
	start := index * s.gridMS
	return SegmentSpec{StartMS: start, EndMS: start + s.gridMS}, true
}

// SeekIndex returns the segment containing the window-relative time, clamped
// to the first or last segment. Unknown-duration playback starts at index zero.
func (s FixedGridSchedule) SeekIndex(fromMS int64) int64 {
	if fromMS <= 0 || s.count == 0 {
		return 0
	}
	return min(fromMS/s.gridMS, s.count-1)
}
