package subtitle

import (
	"encoding/json"
	"testing"
)

func TestPGSWindowManifestJSONAndLookup(t *testing.T) {
	orig := PGSWindowManifest{
		Version:    1,
		WindowMS:   DefaultPGSWindowMS,
		DurationMS: 240_000,
		TotalBytes: 4096,
		Windows: []PGSWindowEntry{
			{Index: 0, StartMS: 0, EndMS: 60_000, ByteOffset: 0, ByteLength: 1024, CueCount: 3},
			{Index: 1, StartMS: 60_000, EndMS: 120_000, ByteOffset: 800, ByteLength: 1400, CueCount: 2},
			{Index: 3, StartMS: 180_000, EndMS: 240_000, ByteOffset: 2200, ByteLength: 1896, CueCount: 1},
		},
	}

	raw, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var got PGSWindowManifest
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if got.Version != orig.Version || got.WindowMS != orig.WindowMS || got.DurationMS != orig.DurationMS || got.TotalBytes != orig.TotalBytes || len(got.Windows) != len(orig.Windows) {
		t.Fatalf("round-trip mismatch: got=%+v want=%+v", got, orig)
	}

	for _, want := range orig.Windows {
		entry, ok := got.FindPGSWindow(want.Index)
		if !ok || entry != want {
			t.Fatalf("FindPGSWindow(%d) = (%+v, %v), want (%+v, true)", want.Index, entry, ok, want)
		}
	}
	for _, missing := range []int{-1, 2, 4, 99} {
		if _, ok := got.FindPGSWindow(missing); ok {
			t.Fatalf("FindPGSWindow(%d) unexpectedly matched", missing)
		}
	}
	if _, ok := (PGSWindowManifest{}).FindPGSWindow(0); ok {
		t.Fatalf("empty manifest should not match window 0")
	}
}
