package artwork

import (
	"runtime"
	"testing"
)

// DecodeSlotCapacityForTest exposes the runtime capacity of decodeSlots to
// external tests in package artwork_test.
func DecodeSlotCapacityForTest() int {
	return cap(decodeSlots)
}

func TestDecodeSlotLimitBounds(t *testing.T) {
	cases := []struct {
		procs int
		want  int
	}{
		{procs: -1, want: 2},
		{procs: 0, want: 2},
		{procs: 1, want: 2},
		{procs: 2, want: 2},
		{procs: 4, want: 2},
		{procs: 6, want: 3},
		{procs: 8, want: 4},
		{procs: 12, want: 6},
		{procs: 16, want: 8},
		{procs: 64, want: 8},
	}
	for _, tc := range cases {
		if got := decodeSlotLimit(tc.procs); got != tc.want {
			t.Errorf("decodeSlotLimit(%d) = %d, want %d", tc.procs, got, tc.want)
		}
	}
}

func TestDecodeSlotsCapacityMatchesGOMAXPROCS(t *testing.T) {
	want := decodeSlotLimit(runtime.GOMAXPROCS(0))
	if got := cap(decodeSlots); got != want {
		t.Fatalf("cap(decodeSlots) = %d, want %d (GOMAXPROCS=%d)", got, want, runtime.GOMAXPROCS(0))
	}
}
