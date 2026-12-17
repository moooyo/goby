package cmaf

import (
	"math"
	"testing"
)

func TestFixedGridSchedule(t *testing.T) {
	for _, tc := range []struct {
		name       string
		durationMS int64
		gridMS     int64
		ends       []int64
	}{
		{"single short segment", 249, 4_000, []int64{249}},
		{"exact grid", 8_000, 4_000, []int64{4_000, 8_000}},
		{"249ms tail folds", 8_249, 0, []int64{4_000, 8_249}},
		{"250ms tail stays", 8_250, 4_000, []int64{4_000, 8_000, 8_250}},
		{"custom grid", 3_260, 1_500, []int64{1_500, 3_000, 3_260}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			schedule := NewFixedGridSchedule(tc.durationMS, tc.gridMS)
			if got := schedule.Count(); got != int64(len(tc.ends)) {
				t.Fatalf("Count() = %d, want %d", got, len(tc.ends))
			}
			for _, i := range []int64{-1, schedule.Count(), math.MaxInt64} {
				if _, ok := schedule.SegmentAt(i); ok {
					t.Fatalf("SegmentAt(%d) unexpectedly succeeded", i)
				}
			}
			var start int64
			for i, end := range tc.ends {
				got, ok := schedule.SegmentAt(int64(i))
				if !ok || got.StartMS != start || got.EndMS != end {
					t.Fatalf("SegmentAt(%d) = %+v, %t; want [%d, %d)", i, got, ok, start, end)
				}
				for _, ms := range []int64{start, end - 1} {
					if idx := schedule.SeekIndex(ms); idx != int64(i) {
						t.Errorf("SeekIndex(%d) = %d, want %d", ms, idx, i)
					}
				}
				start = end
			}
			if got := schedule.SeekIndex(-1); got != 0 {
				t.Errorf("SeekIndex(-1) = %d, want first segment", got)
			}
			if got := schedule.SeekIndex(math.MaxInt64); got != schedule.Count()-1 {
				t.Errorf("SeekIndex(MaxInt64) = %d, want last segment", got)
			}
		})
	}
}

func TestFixedGridScheduleOpenEnded(t *testing.T) {
	schedule := NewFixedGridSchedule(0, 0)
	if schedule.Count() != 0 || schedule.SeekIndex(60_000) != 0 {
		t.Fatal("an unknown duration must not invent a known count or seek position")
	}
	got, ok := schedule.SegmentAt(99)
	if !ok || got.StartMS != 396_000 || got.EndMS != 400_000 {
		t.Fatalf("SegmentAt(99) = %+v, %t; want [396000, 400000)", got, ok)
	}
	if _, ok := schedule.SegmentAt(math.MaxInt64); ok {
		t.Fatal("open-ended segment offset overflowed")
	}
}
