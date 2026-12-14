package bus

import (
	"encoding/json"
	"testing"
)

func TestSeekPreemptPayloadRoundTrip(t *testing.T) {
	cases := []struct {
		name    string
		payload SeekPreemptPayload
	}{
		{
			name: "explicit_seek_with_intent_revision",
			payload: SeekPreemptPayload{
				NodeID:         "node-a",
				SessionID:      42,
				IntentRevision: 7,
				Op:             SeekPreemptOpSeek,
				Lane:           "video",
				StreamKey:      "10:1:1080p:video:grid:4000:window_cmaf",
				TargetSegment:  50,
				Seq:            11,
			},
		},
		{
			name: "explicit_detach_lane_only",
			payload: SeekPreemptPayload{
				NodeID:         "node-b",
				SessionID:      42,
				IntentRevision: 8,
				Op:             SeekPreemptOpDetach,
				Lane:           "audio",
				Seq:            3,
			},
		},
		{
			name: "explicit_stop_all",
			payload: SeekPreemptPayload{
				NodeID:         "node-c",
				SessionID:      42,
				IntentRevision: 9,
				Op:             SeekPreemptOpStopAll,
				Seq:            4,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.payload)
			if err != nil {
				t.Fatalf("json.Marshal: %v", err)
			}
			if len(raw) >= maxPGPayload {
				t.Fatalf("encoded SeekPreemptPayload len=%d exceeds maxPGPayload=%d", len(raw), maxPGPayload)
			}
			var decoded SeekPreemptPayload
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("json.Unmarshal: %v", err)
			}
			if decoded != tc.payload {
				t.Fatalf("round-trip mismatch:\ngot:  %+v\nwant: %+v", decoded, tc.payload)
			}

		})
	}
}
