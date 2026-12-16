package cmaf_test

import (
	"bytes"
	"testing"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
)

func TestUnmarshalRawAudioSegmentRoundTripAndValidation(t *testing.T) {
	want := cmaf.RawAudioSegment{
		Version:        cmaf.RawAudioFormatVersion,
		CodecID:        cmaf.RawAudioCodecTrueHD,
		Channels:       8,
		SampleRate:     48000,
		Timescale:      48000,
		BaseDecodeTime: 192000,
		CodecConfig:    []byte{0x01, 0x02, 0x03},
		Packets: []cmaf.RawAudioPacket{
			{Duration: 40, Data: []byte{0xF8, 0x72, 0x6F, 0xBA}},
			{Duration: 40, Data: []byte{0xF8, 0x72, 0x6F, 0xBB, 0x01}},
		},
	}

	raw := cmaftest.MarshalRawAudioSegment(want)
	got, err := cmaf.UnmarshalRawAudioSegment(raw)
	if err != nil {
		t.Fatalf("UnmarshalRawAudioSegment: %v", err)
	}
	if got.Version != want.Version || got.CodecID != want.CodecID || got.Channels != want.Channels ||
		got.SampleRate != want.SampleRate || got.Timescale != want.Timescale || got.BaseDecodeTime != want.BaseDecodeTime {
		t.Fatalf("header mismatch: got %+v want %+v", got, want)
	}
	if !bytes.Equal(got.CodecConfig, want.CodecConfig) {
		t.Fatalf("codec config mismatch: got %x want %x", got.CodecConfig, want.CodecConfig)
	}
	if len(got.Packets) != len(want.Packets) || !bytes.Equal(got.Packets[0].Data, want.Packets[0].Data) || !bytes.Equal(got.Packets[1].Data, want.Packets[1].Data) {
		t.Fatalf("packets mismatch: got %+v", got.Packets)
	}

	// Verify invalid magic and truncation rejection.
	bad := append([]byte(nil), raw...)
	bad[0] = 'X'
	if _, err := cmaf.UnmarshalRawAudioSegment(bad); err == nil {
		t.Fatal("expected error for invalid GBRA magic")
	}
	if _, err := cmaf.UnmarshalRawAudioSegment(raw[:len(raw)-2]); err == nil {
		t.Fatal("expected error for truncated GBRA payload")
	}
}
