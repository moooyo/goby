package media

import (
	"bytes"
	"strings"
	"testing"
)

func TestReadBoundedWorkerOutput(t *testing.T) {
	if maxRustBufferedOutputBytes != 64<<20 {
		t.Fatalf("maxRustBufferedOutputBytes = %d, want %d", maxRustBufferedOutputBytes, 64<<20)
	}

	var okBuf bytes.Buffer
	want := bytes.Repeat([]byte("A"), 1024)
	if err := readBoundedWorkerOutput(&okBuf, bytes.NewReader(want), 1024, "resize_image"); err != nil {
		t.Fatalf("exact-limit read failed: %v", err)
	}
	if !bytes.Equal(okBuf.Bytes(), want) {
		t.Fatal("exact-limit payload mismatch")
	}

	var overBuf bytes.Buffer
	oversized := bytes.Repeat([]byte("B"), 1025)
	err := readBoundedWorkerOutput(&overBuf, bytes.NewReader(oversized), 1024, "subset_font")
	if err == nil || !strings.Contains(err.Error(), "subset_font output exceeds 1024 bytes") {
		t.Fatalf("oversized read err = %v, want limit error", err)
	}
	if overBuf.Len() != 1025 {
		t.Fatalf("LimitReader read %d bytes, want bounded limit+1 (1025)", overBuf.Len())
	}
}
