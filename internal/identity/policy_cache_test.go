package identity

import (
	"encoding/json"
	"testing"
)

func TestParseRuntimePolicyCacheIsolationAndLockout(t *testing.T) {
	rating := 12
	p := DefaultManagedPolicy()
	p.EnabledFolders = []string{"lib-1", "lib-2"}
	p.MaxParentalRating = &rating
	p.AccessSchedules = []AccessSchedule{{DayOfWeek: "Weekday", StartHour: 8, EndHour: 22}}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}

	first, locked1, err := parseRuntimePolicyCached(raw)
	if err != nil || locked1 {
		t.Fatalf("first parse failed: locked=%v err=%v", locked1, err)
	}
	// Mutate every slice and pointer on the returned value; the cache must stay isolated.
	first.EnabledFolders[0] = "tampered"
	*first.MaxParentalRating = 99
	first.AccessSchedules[0].DayOfWeek = "Sunday"

	second, locked2, err := parseRuntimePolicyCached(raw)
	if err != nil || locked2 {
		t.Fatalf("second parse failed: locked=%v err=%v", locked2, err)
	}
	if second.EnabledFolders[0] != "lib-1" || *second.MaxParentalRating != 12 || second.AccessSchedules[0].DayOfWeek != "Weekday" {
		t.Fatalf("cache was mutated by caller: folders=%v rating=%d sched=%v", second.EnabledFolders, *second.MaxParentalRating, second.AccessSchedules)
	}

	// Changing LockedOutDate changes raw bytes and must immediately reflect lockedOut=true.
	lockedRaw := json.RawMessage(`{"EnableMediaPlayback":true,"LockedOutDate":1700000000}`)
	_, locked3, err := parseRuntimePolicyCached(lockedRaw)
	if err != nil || !locked3 {
		t.Fatalf("expected lockedOut=true for nonzero LockedOutDate, got locked=%v err=%v", locked3, err)
	}

	// Empty object fast path must return clean independent defaults.
	def1, locked4, err := parseRuntimePolicyCached(json.RawMessage(`{}`))
	if err != nil || locked4 || !def1.EnableMediaPlayback || !def1.EnableAllFolders {
		t.Fatalf("unexpected default fast path result: %+v locked=%v err=%v", def1, locked4, err)
	}
}
