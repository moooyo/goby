package library

import "testing"

func TestPredictTimeUpdateFlushMatchesSQLRules(t *testing.T) {
	dur := int64(3_000_000_000) // 300s (2% = 6s, 90% = 270s)
	p := func(v int64) *int64 { return &v }

	// Within 15s and same resume bucket (bucket 1: 6s..270s) -> coalesced (false).
	if predictTimeUpdateFlush(100_000_000, dur, p(150_000_000)) {
		t.Fatal("expected 5s delta in same bucket to predict coalesced")
	}
	// Exactly 15s delta -> flush (true).
	if !predictTimeUpdateFlush(100_000_000, dur, p(250_000_000)) {
		t.Fatal("expected 15s delta to predict flush")
	}
	// Small 2s delta crossing 2% resume boundary (5s -> 7s) -> flush (true).
	if !predictTimeUpdateFlush(50_000_000, dur, p(70_000_000)) {
		t.Fatal("expected resume bucket 0->1 crossing to predict flush")
	}
	// Small 2s delta crossing 90% completed boundary (269s -> 271s) -> flush (true).
	if !predictTimeUpdateFlush(2_690_000_000, dur, p(2_710_000_000)) {
		t.Fatal("expected resume bucket 1->2 crossing to predict flush")
	}
	// Nil position -> conservatively predict flush (true).
	if !predictTimeUpdateFlush(100_000_000, dur, nil) {
		t.Fatal("expected nil position to predict flush")
	}
}
