package compute

import (
	"testing"
	"time"
)

func TestColdJumpSpeculationWindow(t *testing.T) {
	var state laneIntentState
	start := time.Unix(200, 0)
	for _, step := range []struct {
		at    time.Duration
		index int
		limit bool
	}{
		{0, 20, false},
		{time.Second, 20, false}, // retry
		{2 * time.Second, 4, true},
		{3 * time.Second, 0, true},
		{7 * time.Second, 24, false}, // isolated jump after normal viewing
	} {
		if got := state.noteJump(start.Add(step.at), step.index); got != step.limit {
			t.Fatalf("at %v segment %d: limit=%t, want %t", step.at, step.index, got, step.limit)
		}
	}
}
