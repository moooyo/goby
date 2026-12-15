package search

import (
	"bytes"
	"testing"
)

func TestWireFrameRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	req := wireRequest{
		Op:     "upsert_batch",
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

	// Verify response frame decoder handles valid JSON payload.
	var respBuf bytes.Buffer
	rawResp := `{"seq":42,"ok":true,"item_ids":[1001,1002]}`
	respBuf.Write([]byte{0, 0, 0, byte(len(rawResp))})
	respBuf.WriteString(rawResp)

	got, err := readFrame(&respBuf)
	if err != nil {
		t.Fatalf("readFrame: %v", err)
	}
	if !got.OK || got.Seq != 42 || len(got.ItemIDs) != 2 || got.ItemIDs[0] != 1001 || got.ItemIDs[1] != 1002 {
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
