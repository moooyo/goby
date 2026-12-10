package catalog

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
)

func TestInt64Int32MapOracleAndBackwardShiftDelete(t *testing.T) {
	rng := rand.New(rand.NewPCG(42, 99))
	m := newInt64Int32Map(0)
	oracle := make(map[int64]int32)

	// Zero key must be ignored safely.
	m.Set(0, 123)
	if _, ok := m.Get(0); ok || m.Len() != 0 {
		t.Fatalf("zero key must not be stored")
	}

	// Randomized insert, overwrite, and delete stress test.
	const ops = 20000
	for i := 0; i < ops; i++ {
		k := int64(rng.IntN(2500) + 1)
		switch rng.IntN(3) {
		case 0, 1:
			v := int32(rng.IntN(1_000_000))
			m.Set(k, v)
			oracle[k] = v
		case 2:
			gotDel := m.Delete(k)
			_, existed := oracle[k]
			delete(oracle, k)
			if gotDel != existed {
				t.Fatalf("op %d Delete(%d): got %v want %v", i, k, gotDel, existed)
			}
		}
		if i%500 == 0 {
			if m.Len() != len(oracle) {
				t.Fatalf("op %d Len mismatch: got %d want %d", i, m.Len(), len(oracle))
			}
			for okKey, wantVal := range oracle {
				gotVal, ok := m.Get(okKey)
				if !ok || gotVal != wantVal {
					t.Fatalf("op %d Get(%d): got (%d,%v) want (%d,true)", i, okKey, gotVal, ok, wantVal)
				}
			}
		}
	}

	if m.Len() != len(oracle) {
		t.Fatalf("final Len mismatch: got %d want %d", m.Len(), len(oracle))
	}
	if len(m.keys) > 0 && m.Len()*100 > len(m.keys)*65 {
		t.Fatalf("load factor exceeded 0.65: len=%d cap=%d", m.Len(), len(m.keys))
	}
	if m.MemoryBytes() != int64(len(m.keys))*12 {
		t.Fatalf("MemoryBytes mismatch: got %d want %d", m.MemoryBytes(), int64(len(m.keys))*12)
	}

	// Verify CloneWithExtra independence.
	cloned := m.CloneWithExtra(100)
	cloned.Set(999999, 77)
	if _, ok := m.Get(999999); ok {
		t.Fatalf("mutating clone affected original map")
	}
	if v, ok := cloned.Get(999999); !ok || v != 77 {
		t.Fatalf("cloned map missing inserted key")
	}
	for k, want := range oracle {
		if got, ok := cloned.Get(k); !ok || got != want {
			t.Fatalf("cloned Get(%d): got (%d,%v) want (%d,true)", k, got, ok, want)
		}
	}
}

func TestInt64EulerMap(t *testing.T) {
	m := newInt64EulerMap(4)
	const n = 500
	for i := 1; i <= n; i++ {
		m.Set(int64(i*7), eulerInterval{tin: int32(i * 10), tout: int32(i*10 + 5)})
	}
	// Overwrite existing key.
	m.Set(7, eulerInterval{tin: 1, tout: 99})
	if m.Len() != n {
		t.Fatalf("expected Len=%d, got %d", n, m.Len())
	}
	if iv, ok := m.Get(7); !ok || iv.tin != 1 || iv.tout != 99 {
		t.Fatalf("overwritten key 7 mismatch: %+v ok=%v", iv, ok)
	}
	for i := 2; i <= n; i++ {
		iv, ok := m.Get(int64(i * 7))
		if !ok || iv.tin != int32(i*10) || iv.tout != int32(i*10+5) {
			t.Fatalf("key %d mismatch: %+v ok=%v", i*7, iv, ok)
		}
	}
	if _, ok := m.Get(9999999); ok {
		t.Fatalf("unexpected hit for absent key")
	}
	if m.MemoryBytes() != int64(len(m.keys))*16 {
		t.Fatalf("unexpected MemoryBytes=%d", m.MemoryBytes())
	}
}

func TestCSRInt32Index(t *testing.T) {
	empty := buildCSRInt32Index(nil)
	if empty.Len() != 0 || empty.Get(1) != nil || empty.MemoryBytes() != 0 {
		t.Fatalf("empty CSR should have zero footprint")
	}

	groups := map[int64][]int32{
		300: {10, 11, 12},
		100: {1},
		200: {4, 5},
		400: nil, // empty groups are omitted
	}
	csr := buildCSRInt32Index(groups)
	if csr.Len() != 3 {
		t.Fatalf("expected 3 non-empty groups, got %d", csr.Len())
	}
	if !slices.Equal(csr.Get(100), []int32{1}) ||
		!slices.Equal(csr.Get(200), []int32{4, 5}) ||
		!slices.Equal(csr.Get(300), []int32{10, 11, 12}) ||
		csr.Get(400) != nil || csr.Get(999) != nil {
		t.Fatalf("CSR lookup mismatch: 100=%v 200=%v 300=%v", csr.Get(100), csr.Get(200), csr.Get(300))
	}

	// Verify 3-index sub-slice cap isolation prevents clobbering next group on append.
	g100 := csr.Get(100)
	_ = append(g100, 999)
	if !slices.Equal(csr.Get(200), []int32{4, 5}) {
		t.Fatalf("append on group 100 clobbered group 200: %v", csr.Get(200))
	}
	if csr.MemoryBytes() <= 0 {
		t.Fatalf("expected positive CSR MemoryBytes")
	}
}

func TestStringArenaAndAppender(t *testing.T) {
	ab := newStringArenaBuilder(64, true)
	spEmpty := ab.Add("")
	spDate1 := ab.Add("2024-05-01")
	spDate2 := ab.Add("2024-05-01")
	spLong1 := ab.Add("this-is-a-unique-64-byte-poster-blob-key-exceeding-dedup-threshold")
	spLong2 := ab.Add("this-is-a-unique-64-byte-poster-blob-key-exceeding-dedup-threshold")

	if spEmpty.len != 0 {
		t.Fatalf("empty string must produce zero span")
	}
	if spDate1 != spDate2 {
		t.Fatalf("expected short string deduplication: %+v vs %+v", spDate1, spDate2)
	}
	if spLong1 == spLong2 {
		t.Fatalf("expected long string > %d bytes not deduplicated", arenaMaxDedupLen)
	}

	arena := ab.Build()
	if arena.Get(spEmpty) != "" || arena.Get(spDate1) != "2024-05-01" || arena.Get(spLong1) != "this-is-a-unique-64-byte-poster-blob-key-exceeding-dedup-threshold" {
		t.Fatalf("arena Get mismatch")
	}
	baseBytes := arena.MemoryBytes()

	// CoW appender shares base and appends only delta.
	app := newStringArenaAppender(arena, 32)
	spNew := app.Add("星际穿越")
	arena2 := app.Build()
	if arena2.Get(spDate1) != "2024-05-01" || arena2.Get(spNew) != "星际穿越" {
		t.Fatalf("appended arena Get mismatch")
	}
	if arena2.MemoryBytes() != baseBytes+int64(len("星际穿越")) {
		t.Fatalf("appended MemoryBytes mismatch: got %d want %d", arena2.MemoryBytes(), baseBytes+int64(len("星际穿越")))
	}
}

func TestNgramCSRAndSearchDeltaOverlay(t *testing.T) {
	gramMap := map[string][]int32{
		"in":  {0, 2, 5},
		"inc": {0, 5},
		"cep": {0, 5},
		"千寻":  {1, 3},
		"千与":  {1},
		"巨人":  {4},
		"20":  {2, 4},
	}
	csr := buildNgramCSR(gramMap)
	if csr.MemoryBytes() <= 0 {
		t.Fatalf("expected positive ngramCSR MemoryBytes")
	}

	for g, want := range gramMap {
		got := csr.Lookup(g)
		if !slices.Equal(got, want) {
			t.Fatalf("Lookup(%q): got %v want %v", g, got, want)
		}
	}
	for _, absent := range []string{"", "a", "zz", "不存在", "in0"} {
		if got := csr.Lookup(absent); len(got) != 0 {
			t.Fatalf("expected nil for absent gram %q, got %v", absent, got)
		}
	}

	// Verify Lookup is zero-allocation.
	if allocs := testing.AllocsPerRun(100, func() {
		_ = csr.Lookup("千寻")
		_ = csr.Lookup("cep")
		_ = csr.Lookup("missing")
	}); allocs != 0 {
		t.Fatalf("expected 0 allocs for ngramCSR.Lookup, got %.1f", allocs)
	}

	// Apply delta 1: remove pos 0 from "inc", add pos 6 to "inc" and new gram "neo".
	ov1 := (*searchDeltaOverlay)(nil).Apply(
		csr,
		map[string][]int32{"inc": {0}},
		map[string][]int32{"inc": {6}, "neo": {6}},
		1,
	)
	if !slices.Equal(ov1.LookupMerged(csr, "inc"), []int32{5, 6}) {
		t.Fatalf("ov1 inc mismatch: %v", ov1.LookupMerged(csr, "inc"))
	}
	if !slices.Equal(ov1.LookupMerged(csr, "neo"), []int32{6}) {
		t.Fatalf("ov1 neo mismatch: %v", ov1.LookupMerged(csr, "neo"))
	}
	// Untouched gram fast path must still be zero-allocation.
	if allocs := testing.AllocsPerRun(100, func() {
		_ = ov1.LookupMerged(csr, "千寻")
	}); allocs != 0 {
		t.Fatalf("expected 0 allocs on untouched gram via LookupMerged, got %.1f", allocs)
	}

	// Apply delta 2: swap-with-last simulation where pos 0 is simultaneously removed and re-added
	// (e.g., removed item had "in", relocated tail item moved into pos 0 also has "in"),
	// plus removing previously-added pos 6 from "neo" and re-adding pos 0 to "inc".
	ov2 := ov1.Apply(
		csr,
		map[string][]int32{"in": {0}, "neo": {6}},
		map[string][]int32{"in": {0}, "inc": {0}},
		2,
	)
	if !slices.Equal(ov2.LookupMerged(csr, "in"), []int32{0, 2, 5}) {
		t.Fatalf("ov2 in mismatch: %v", ov2.LookupMerged(csr, "in"))
	}
	if !slices.Equal(ov2.LookupMerged(csr, "inc"), []int32{0, 5, 6}) {
		t.Fatalf("ov2 inc mismatch: %v", ov2.LookupMerged(csr, "inc"))
	}
	if got := ov2.LookupMerged(csr, "neo"); len(got) != 0 {
		t.Fatalf("ov2 neo should be empty, got %v", got)
	}
	// Original ov1 must remain untouched (CoW immutability).
	if !slices.Equal(ov1.LookupMerged(csr, "neo"), []int32{6}) {
		t.Fatalf("ov1 was mutated by ov2.Apply!")
	}
	if ov2.OpsCount() != 3 {
		t.Fatalf("expected OpsCount=3, got %d", ov2.OpsCount())
	}

	// Stress first-byte buckets across many keys.
	bigMap := make(map[string][]int32, 2000)
	for i := 0; i < 2000; i++ {
		bigMap[fmt.Sprintf("k%04d", i)] = []int32{int32(i)}
	}
	bigCSR := buildNgramCSR(bigMap)
	for i := 0; i < 2000; i++ {
		got := bigCSR.Lookup(fmt.Sprintf("k%04d", i))
		if len(got) != 1 || got[0] != int32(i) {
			t.Fatalf("bigCSR lookup k%04d failed: %v", i, got)
		}
	}
}
