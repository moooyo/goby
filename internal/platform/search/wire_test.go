package search

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestWireFrameRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	req := wireRequest{
		Op:     opUpsertBatch,
		Seq:    42,
		Commit: true,
		Docs: []Document{
			{
				ItemID:         1001,
				LibraryID:      1,
				Kind:           "movie",
				Title:          "进击的巨人",
				OriginalTitle:  "進撃の巨人",
				ParentalRating: 16,
				Genres:         []string{"action", "drama"},
				Tags:           []string{"anime"},
				EntityNames:    []string{"Hajime Isayama"},
			},
		},
	}
	if err := writeFrame(&buf, req); err != nil {
		t.Fatalf("writeFrame: %v", err)
	}
	raw := buf.Bytes()
	if len(raw) < 14 {
		t.Fatalf("frame too short: %d", len(raw))
	}
	frameLen := binary.BigEndian.Uint32(raw[:4])
	if int(frameLen) != len(raw)-4 {
		t.Fatalf("frameLen=%d != bodyLen=%d", frameLen, len(raw)-4)
	}
	if raw[4] != opUpsertBatch || binary.LittleEndian.Uint64(raw[5:13]) != 42 {
		t.Fatalf("unexpected header: op=%d seq=%d", raw[4], binary.LittleEndian.Uint64(raw[5:13]))
	}

	// Verify opInsertBatch and opSetWatermark encoding headers.
	var insertBuf bytes.Buffer
	insertReq := req
	insertReq.Op = opInsertBatch
	if err := writeFrame(&insertBuf, insertReq); err != nil {
		t.Fatalf("writeFrame(insert_batch): %v", err)
	}
	if insertBuf.Bytes()[4] != opInsertBatch {
		t.Fatalf("insert op=%d, want %d", insertBuf.Bytes()[4], opInsertBatch)
	}

	var wmBuf bytes.Buffer
	if err := writeFrame(&wmBuf, wireRequest{
		Op:              opSetWatermark,
		Seq:             43,
		LastIndexedAtMS: 1700000000123,
		Ready:           true,
		Commit:          true,
	}); err != nil {
		t.Fatalf("writeFrame(set_watermark): %v", err)
	}
	wmRaw := wmBuf.Bytes()
	if len(wmRaw) != 4+1+8+8+1+1 {
		t.Fatalf("set_watermark frame len=%d, want %d", len(wmRaw), 4+1+8+8+1+1)
	}
	if wmRaw[4] != opSetWatermark ||
		int64(binary.LittleEndian.Uint64(wmRaw[13:21])) != 1700000000123 ||
		wmRaw[21] != 1 || wmRaw[22] != 1 {
		t.Fatalf("unexpected set_watermark payload: %x", wmRaw)
	}

	// Verify binary response frame round-trip including stats + watermark + item_ids.
	wantResp := wireResponse{
		Seq:             42,
		OK:              true,
		SchemaVersion:   SchemaVersion,
		DocCount:        99,
		SegmentCount:    3,
		LastIndexedAtMS: 1700000000555,
		Ready:           true,
		ItemIDs:         []int64{1001, 1002},
	}
	framedResp, err := encodeResponse(wantResp)
	if err != nil {
		t.Fatalf("encodeResponse: %v", err)
	}
	got, err := readFrame(bytes.NewReader(framedResp))
	if err != nil {
		t.Fatalf("readFrame: %v", err)
	}
	if !got.OK || got.Seq != 42 || got.SchemaVersion != SchemaVersion ||
		got.DocCount != 99 || got.SegmentCount != 3 ||
		got.LastIndexedAtMS != 1700000000555 || !got.Ready ||
		len(got.ItemIDs) != 2 || got.ItemIDs[0] != 1001 || got.ItemIDs[1] != 1002 {
		t.Fatalf("unexpected decoded response: %+v", got)
	}
}

func TestWireReadFrameRejectsOversizedLength(t *testing.T) {
	var buf bytes.Buffer
	buf.Write([]byte{0x7f, 0xff, 0xff, 0xff})
	if _, err := readFrame(&buf); err == nil {
		t.Fatal("expected oversized frame length error")
	}
}
