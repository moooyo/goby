package testutil_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/moooyo/goby/internal/testutil"
)

const (
	pgsMagic0 byte = 0x50
	pgsMagic1 byte = 0x47

	pgsSegTypePCS byte = 0x16
	pgsSegTypeEND byte = 0x80

	pgsCompStateNormal           byte = 0x00
	pgsCompStateAcquisitionPoint byte = 0x40
	pgsCompStateEpochStart       byte = 0x80
)

func buildTestPGSSegment(ptsMS int64, segType byte, payload []byte) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{pgsMagic0, pgsMagic1})
	_ = binary.Write(&buf, binary.BigEndian, uint32(ptsMS*90))
	_ = binary.Write(&buf, binary.BigEndian, uint32(0))
	buf.WriteByte(segType)
	_ = binary.Write(&buf, binary.BigEndian, uint16(len(payload)))
	buf.Write(payload)
	return buf.Bytes()
}

func buildTestPGSDisplaySet(ptsMS int64, compState byte, objCount byte) []byte {
	var pcs bytes.Buffer
	_ = binary.Write(&pcs, binary.BigEndian, uint16(1920))
	_ = binary.Write(&pcs, binary.BigEndian, uint16(1080))
	pcs.WriteByte(0x10) // frame rate
	_ = binary.Write(&pcs, binary.BigEndian, uint16(1))
	pcs.WriteByte(compState)
	pcs.WriteByte(0) // palette update flag
	pcs.WriteByte(0) // palette id
	pcs.WriteByte(objCount)

	var out bytes.Buffer
	out.Write(buildTestPGSSegment(ptsMS, pgsSegTypePCS, pcs.Bytes()))
	out.Write(buildTestPGSSegment(ptsMS, pgsSegTypeEND, nil))
	return out.Bytes()
}

func TestBuildPGSWindowManifestEpochRewindAndBoundaryCarry(t *testing.T) {
	var sup bytes.Buffer
	// Window 0 (0..60s):
	//   DS0 at 5s: Epoch Start (key), 1 object
	off0 := int64(sup.Len())
	sup.Write(buildTestPGSDisplaySet(5_000, pgsCompStateEpochStart, 1))
	//   DS1 at 10s: Normal Case clear (0 objects)
	sup.Write(buildTestPGSDisplaySet(10_000, pgsCompStateNormal, 0))
	//   DS2 at 55s: Epoch Start (key), 1 object (stays active across 60s boundary!)
	off2 := int64(sup.Len())
	sup.Write(buildTestPGSDisplaySet(55_000, pgsCompStateEpochStart, 1))
	// Window 1 (60..120s):
	//   DS3 at 65s: Normal Case incremental update (depends on DS2 Epoch Start!)
	sup.Write(buildTestPGSDisplaySet(65_000, pgsCompStateNormal, 1))
	//   DS4 at 70s: Normal Case clear
	sup.Write(buildTestPGSDisplaySet(70_000, pgsCompStateNormal, 0))
	endWin1 := int64(sup.Len())

	// Window 2 (120..180s): completely empty (no cues active or starting)

	// Window 3 (180..240s):
	//   DS5 at 185s: Acquisition Point (key), 1 object
	off5 := int64(sup.Len())
	sup.Write(buildTestPGSDisplaySet(185_000, pgsCompStateAcquisitionPoint, 1))
	endWin3 := int64(sup.Len())

	m, err := testutil.BuildPGSWindowManifest(sup.Bytes(), 60_000)
	if err != nil {
		t.Fatalf("BuildPGSWindowManifest: %v", err)
	}
	if len(m.Windows) != 3 {
		t.Fatalf("len(Windows) = %d, want 3 (windows 0, 1, 3; skipping empty window 2): %+v", len(m.Windows), m.Windows)
	}

	w0, ok := m.FindPGSWindow(0)
	if !ok || w0.ByteOffset != off0 {
		t.Fatalf("window 0 = (%+v, %v), want ByteOffset=%d", w0, ok, off0)
	}

	// Window 1 MUST rewind to off2 (DS2 Epoch Start at 55s) so DS3 Normal Case decodes cleanly!
	w1, ok := m.FindPGSWindow(1)
	if !ok || w1.ByteOffset != off2 || w1.ByteOffset+w1.ByteLength != endWin1 {
		t.Fatalf("window 1 = (%+v, %v), want range [%d, %d)", w1, ok, off2, endWin1)
	}

	// Empty Window 2 must not appear.
	if _, ok := m.FindPGSWindow(2); ok {
		t.Fatalf("expected empty window 2 to be omitted")
	}

	// Window 3 starts at DS5 Acquisition Point.
	w3, ok := m.FindPGSWindow(3)
	if !ok || w3.ByteOffset != off5 || w3.ByteOffset+w3.ByteLength != endWin3 {
		t.Fatalf("window 3 = (%+v, %v), want range [%d, %d)", w3, ok, off5, endWin3)
	}
}

func TestBuildPGSWindowManifestRejectsInvalidInput(t *testing.T) {
	if _, err := testutil.BuildPGSWindowManifest([]byte("not-a-pgs-file-at-all"), 60_000); !errors.Is(err, testutil.ErrInvalidPGS) {
		t.Fatalf("expected ErrInvalidPGS on invalid PGS bytes, got %v", err)
	}
	empty, err := testutil.BuildPGSWindowManifest(nil, 60_000)
	if err != nil || len(empty.Windows) != 0 {
		t.Fatalf("empty PGS = (%+v, %v), want empty manifest", empty, err)
	}
}
