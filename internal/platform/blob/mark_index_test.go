package blob

import (
	"encoding/binary"
	"fmt"
	"os"
	"testing"
)

func TestMarkIndexSkewAndShortRead(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "marks")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	m := &markIndex{file: f}
	const n = 4097
	for i := range n {
		var raw [markBytes]byte
		binary.BigEndian.PutUint64(raw[24:], uint64(2*i))
		if _, err := f.Write(raw[:]); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i < len(m.offsets); i++ {
		m.offsets[i] = n
	}
	for i := range n * 2 {
		v := (i * 997) % (n * 2)
		if ok, err := m.contains(fmt.Sprintf("%064x", v)); err != nil || ok != (v%2 == 0) {
			t.Fatalf("%d: %v %v", v, ok, err)
		}
	}
	if err := f.Truncate(1); err != nil {
		t.Fatal(err)
	}
	m.count = 0
	if _, err := m.contains(fmt.Sprintf("%064x", 0)); err == nil {
		t.Fatal("truncated index treated as absent key")
	}
}
