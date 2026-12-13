package mpegts

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
	"github.com/moooyo/goby/internal/kernel/cmaf/hls"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
)

func makeTestAVCC(nalLenSize int) []byte {
	sps := []byte{0x67, 0x64, 0x00, 0x28, 0xAC, 0xD9, 0x40, 0x50}
	pps := []byte{0x68, 0xEE, 0x3C, 0x80}
	out := []byte{
		0x01, 0x64, 0x00, 0x28,
		0xFC | byte((nalLenSize-1)&0x03),
		0xE1, // 1 SPS
		byte(len(sps) >> 8), byte(len(sps)),
	}
	out = append(out, sps...)
	out = append(out, 0x01, byte(len(pps)>>8), byte(len(pps)))
	out = append(out, pps...)
	return out
}

func makeTestHVCC() []byte {
	vps := []byte{0x40, 0x01, 0x0C, 0x01, 0xFF, 0xFF, 0x01, 0x60}
	sps := []byte{0x42, 0x01, 0x01, 0x01, 0x60, 0x00, 0x00, 0x03}
	pps := []byte{0x44, 0x01, 0xC1, 0x73, 0xD1, 0x89}

	out := make([]byte, 23)
	out[0] = 0x01  // configurationVersion
	out[21] = 0xFF // lengthSizeMinusOne = 3 -> 4-byte NAL length
	out[22] = 0x03 // 3 arrays (VPS, SPS, PPS)

	appendArray := func(nalType byte, nal []byte) {
		out = append(out, 0x80|nalType)
		out = binary.BigEndian.AppendUint16(out, 1)
		out = binary.BigEndian.AppendUint16(out, uint16(len(nal)))
		out = append(out, nal...)
	}
	appendArray(32, vps)
	appendArray(33, sps)
	appendArray(34, pps)
	return out
}

func makeLengthPrefixedNAL(nalLenSize int, nal []byte) []byte {
	out := make([]byte, nalLenSize+len(nal))
	switch nalLenSize {
	case 1:
		out[0] = byte(len(nal))
	case 2:
		binary.BigEndian.PutUint16(out[0:2], uint16(len(nal)))
	case 4:
		binary.BigEndian.PutUint32(out[0:4], uint32(len(nal)))
	}
	copy(out[nalLenSize:], nal)
	return out
}

func decodeTS33(b []byte) uint64 {
	return (uint64(b[0]&0x0E) << 29) |
		(uint64(b[1]) << 22) |
		(uint64(b[2]&0xFE) << 14) |
		(uint64(b[3]) << 7) |
		(uint64(b[4]&0xFE) >> 1)
}

func decodePCRBase(b []byte) uint64 {
	return (uint64(b[0]) << 25) |
		(uint64(b[1]) << 17) |
		(uint64(b[2]) << 9) |
		(uint64(b[3]) << 1) |
		(uint64(b[4]) >> 7)
}

func TestCodecSupport(t *testing.T) {
	if !SupportsVideoCodec(cmaf.CodecH264) || !SupportsVideoCodec(cmaf.CodecHEVC) {
		t.Fatal("expected H264 and HEVC to be supported")
	}
	if SupportsVideoCodec(cmaf.CodecAV1) {
		t.Fatal("AV1 must not be supported for zero-transcode MPEG-TS")
	}
	if !SupportsAudioCodec(cmaf.CodecAAC) || !SupportsAudioCodec(cmaf.CodecAC3) || !SupportsAudioCodec(cmaf.CodecEAC3) {
		t.Fatal("expected AAC, AC3, EAC3 to be supported")
	}
	if SupportsAudioCodec(cmaf.CodecOpus) || SupportsAudioCodec(cmaf.CodecFLAC) {
		t.Fatal("Opus and FLAC must not be supported for zero-transcode MPEG-TS")
	}
}

func TestMPEG2CRC32(t *testing.T) {
	// Standard ISO/IEC 13818-1 CRC-32/MPEG-2 check value for "123456789".
	const want uint32 = 0x0376E6E7
	if got := MPEG2CRC32([]byte("123456789")); got != want {
		t.Fatalf("MPEG2CRC32 = 0x%08X, want 0x%08X", got, want)
	}
}

func TestH264AVCCToAnnexBAndParamSetInjection(t *testing.T) {
	for _, nalLenSize := range []int{1, 2, 4} {
		avcC := makeTestAVCC(nalLenSize)
		params, err := ParseAVCC(avcC)
		if err != nil {
			t.Fatalf("ParseAVCC(%d): %v", nalLenSize, err)
		}
		if params.NALLengthSize != nalLenSize || len(params.SPS) != 1 || len(params.PPS) != 1 {
			t.Fatalf("unexpected params for lenSize=%d: %+v", nalLenSize, params)
		}

		idr := makeLengthPrefixedNAL(nalLenSize, []byte{0x65, 0x88, 0x84, 0x11, 0x22})
		annexB, err := H264ToAnnexB(idr, params, true)
		if err != nil {
			t.Fatalf("H264ToAnnexB sync(%d): %v", nalLenSize, err)
		}
		if !bytes.HasPrefix(annexB, h264DefaultAUD[:]) {
			t.Fatalf("expected H.264 AUD prefix, got %x", annexB[:min(12, len(annexB))])
		}
		nals := splitAnnexBNALs(annexB)
		if len(nals) != 4 {
			t.Fatalf("expected 4 NALs (AUD, SPS, PPS, IDR), got %d", len(nals))
		}
		if nals[0][0]&0x1F != 9 || nals[1][0]&0x1F != 7 || nals[2][0]&0x1F != 8 || nals[3][0]&0x1F != 5 {
			t.Fatalf("unexpected NAL types: %d, %d, %d, %d",
				nals[0][0]&0x1F, nals[1][0]&0x1F, nals[2][0]&0x1F, nals[3][0]&0x1F)
		}

		// Non-sync frame must prepend AUD only (no SPS/PPS).
		pFrame := makeLengthPrefixedNAL(nalLenSize, []byte{0x41, 0x9A, 0x22, 0x33})
		pOut, err := H264ToAnnexB(pFrame, params, false)
		if err != nil {
			t.Fatalf("H264ToAnnexB non-sync(%d): %v", nalLenSize, err)
		}
		pNals := splitAnnexBNALs(pOut)
		if len(pNals) != 2 || pNals[0][0]&0x1F != 9 || pNals[1][0]&0x1F != 1 {
			t.Fatalf("unexpected non-sync NALs: count=%d", len(pNals))
		}
	}

	// Already Annex-B input with AUD + SPS + PPS must not duplicate them.
	params, _ := ParseAVCC(makeTestAVCC(4))
	alreadyAnnexB := []byte{
		0x00, 0x00, 0x00, 0x01, 0x09, 0xF0,
		0x00, 0x00, 0x00, 0x01, 0x67, 0x64, 0x00, 0x28,
		0x00, 0x00, 0x00, 0x01, 0x68, 0xEE, 0x3C, 0x80,
		0x00, 0x00, 0x00, 0x01, 0x65, 0x88, 0x84,
	}
	out, err := H264ToAnnexB(alreadyAnnexB, params, true)
	if err != nil {
		t.Fatalf("H264ToAnnexB already-AnnexB: %v", err)
	}
	if nals := splitAnnexBNALs(out); len(nals) != 4 {
		t.Fatalf("expected 4 NALs without duplication, got %d", len(nals))
	}
}

func TestHEVCHVCCToAnnexBAndParamSetInjection(t *testing.T) {
	hvcC := makeTestHVCC()
	params, err := ParseHVCC(hvcC)
	if err != nil {
		t.Fatalf("ParseHVCC: %v", err)
	}
	if params.NALLengthSize != 4 || len(params.VPS) != 1 || len(params.SPS) != 1 || len(params.PPS) != 1 {
		t.Fatalf("unexpected HEVC params: %+v", params)
	}

	// IDR_W_RADL (NAL type 19 -> header byte (19<<1) = 0x26).
	idr := makeLengthPrefixedNAL(4, []byte{0x26, 0x01, 0xAF, 0x01, 0x02})
	out, err := HEVCToAnnexB(idr, params, true)
	if err != nil {
		t.Fatalf("HEVCToAnnexB sync: %v", err)
	}
	if !bytes.HasPrefix(out, hevcDefaultAUD[:]) {
		t.Fatalf("expected HEVC AUD prefix, got %x", out[:min(12, len(out))])
	}
	nals := splitAnnexBNALs(out)
	if len(nals) != 5 {
		t.Fatalf("expected 5 NALs (AUD, VPS, SPS, PPS, IDR), got %d", len(nals))
	}
	wantTypes := []byte{35, 32, 33, 34, 19}
	for i, want := range wantTypes {
		got := (nals[i][0] >> 1) & 0x3F
		if got != want {
			t.Fatalf("NAL[%d] type = %d, want %d", i, got, want)
		}
	}
}

func TestAACToADTS(t *testing.T) {
	// AAC-LC (aot=2), 48 kHz (sfIdx=3), stereo (ch=2) -> 0x11 0x90.
	asc := []byte{0x11, 0x90}
	esds := cmaf.BuildESDSPayload(asc, 128000, 128000)

	for name, cfgBytes := range map[string][]byte{
		"raw_asc": asc,
		"esds":    esds,
	} {
		cfg, err := ParseAACConfig(cfgBytes, 0, 0)
		if err != nil {
			t.Fatalf("ParseAACConfig(%s): %v", name, err)
		}
		if cfg.AudioObjectType != 2 || cfg.SampleRateIndex != 3 || cfg.ChannelConfig != 2 {
			t.Fatalf("%s: got %+v, want {2, 3, 2}", name, cfg)
		}

		rawFrame := []byte{0x21, 0x10, 0x04, 0x60, 0x8C, 0x1C, 0x55}
		adts, err := AACToADTS(rawFrame, cfg)
		if err != nil {
			t.Fatalf("AACToADTS(%s): %v", name, err)
		}
		if len(adts) != 7+len(rawFrame) {
			t.Fatalf("unexpected ADTS length %d", len(adts))
		}
		if adts[0] != 0xFF || adts[1] != 0xF1 {
			t.Fatalf("unexpected ADTS syncword: %02X %02X", adts[0], adts[1])
		}
		frameLen := int(adts[3]&0x03)<<11 | int(adts[4])<<3 | int(adts[5]>>5)
		if frameLen != len(adts) {
			t.Fatalf("ADTS frameLen=%d, want %d", frameLen, len(adts))
		}
		if !bytes.Equal(adts[7:], rawFrame) {
			t.Fatal("ADTS payload mismatch")
		}

		// Already-ADTS frame must be returned unchanged (no double header).
		adts2, err := AACToADTS(adts, cfg)
		if err != nil {
			t.Fatalf("AACToADTS(already ADTS): %v", err)
		}
		if !bytes.Equal(adts2, adts) {
			t.Fatal("expected already-ADTS frame to pass through unchanged")
		}
	}
}

func TestRescaleTo90kLongMovieAndNegativeBFrameCTS(t *testing.T) {
	// 3.5 hours (12,600s) at 1 GHz (nanosecond timescale): must have ZERO precision loss.
	const threeHalfHoursNS int64 = 12_600 * 1_000_000_000
	got := RescaleTo90k(threeHalfHoursNS, 1_000_000_000)
	want := int64(12_600) * ClockRate90k
	if got != want {
		t.Fatalf("RescaleTo90k(3.5h @ 1GHz) = %d, want %d", got, want)
	}

	// Verify 48 kHz exact conversion over 3 hours (10,800s = 518,400,000 samples).
	const threeHours48k int64 = 10_800 * 48_000
	if got48 := RescaleTo90k(threeHours48k, 48_000); got48 != 10_800*ClockRate90k {
		t.Fatalf("RescaleTo90k(3h @ 48kHz) = %d, want %d", got48, 10_800*ClockRate90k)
	}

	// Verify B-frame negative CTSOffset near t=0 never underflows DTS below 0 and preserves PTS==audio PTS.
	vCfg := &cmaf.TrackConfig{
		TrackID:       1,
		Codec:         cmaf.CodecH264,
		Timescale:     90000,
		CodecConfig:   makeTestAVCC(4),
		NALLengthSize: 4,
	}
	vTrack := &cmaf.SegmentTrack{
		TrackID:             1,
		Codec:               cmaf.CodecH264,
		BaseMediaDecodeTime: 0,
		Samples: []cmaf.Sample{
			{Data: makeLengthPrefixedNAL(4, []byte{0x65, 0x88, 0x01}), Duration: 3000, CTSOffset: 0, IsSync: true},
			{Data: makeLengthPrefixedNAL(4, []byte{0x41, 0x9A, 0x02}), Duration: 3000, CTSOffset: 6000, IsSync: false},
			{Data: makeLengthPrefixedNAL(4, []byte{0x01, 0x9E, 0x03}), Duration: 3000, CTSOffset: -3000, IsSync: false},
		},
	}
	aCfg := &cmaf.TrackConfig{
		TrackID:     1,
		Codec:       cmaf.CodecAAC,
		Timescale:   48000,
		SampleRate:  48000,
		Channels:    2,
		CodecConfig: []byte{0x11, 0x90},
	}
	aTrack := &cmaf.SegmentTrack{
		TrackID:             1,
		Codec:               cmaf.CodecAAC,
		BaseMediaDecodeTime: 0,
		Samples: []cmaf.Sample{
			{Data: []byte{0x21, 0x10, 0x04, 0x60}, Duration: 1024, IsSync: true},
		},
	}

	tsData, err := BuildSegment(vCfg, vTrack, aCfg, aTrack)
	if err != nil {
		t.Fatalf("BuildSegment: %v", err)
	}
	if len(tsData)%PacketSize != 0 {
		t.Fatalf("TS size %d is not a multiple of 188", len(tsData))
	}

	var videoPTSs, videoDTSs, audioPTSs []uint64
	for off := 0; off < len(tsData); off += PacketSize {
		pkt := tsData[off : off+PacketSize]
		if pkt[0] != SyncByte {
			t.Fatalf("packet %d missing sync byte 0x47", off/PacketSize)
		}
		pusi := (pkt[1] & 0x40) != 0
		pid := uint16(pkt[1]&0x1F)<<8 | uint16(pkt[2])
		if !pusi || (pid != PIDVideo && pid != PIDAudio) {
			continue
		}
		afc := (pkt[3] >> 4) & 0x03
		pos := 4
		if afc == 2 || afc == 3 {
			pos += 1 + int(pkt[4])
		}
		pes := pkt[pos:]
		flags := pes[7]
		pts := decodeTS33(pes[9:14])
		dts := pts
		if flags&0xC0 == 0xC0 {
			dts = decodeTS33(pes[14:19])
		}
		if dts > pts {
			t.Fatalf("PID 0x%04X has DTS %d > PTS %d", pid, dts, pts)
		}
		if pid == PIDVideo {
			videoPTSs = append(videoPTSs, pts)
			videoDTSs = append(videoDTSs, dts)
		} else {
			audioPTSs = append(audioPTSs, pts)
		}
	}

	if len(videoPTSs) != 3 || len(audioPTSs) != 1 {
		t.Fatalf("unexpected PES counts: video=%d audio=%d", len(videoPTSs), len(audioPTSs))
	}
	// Video frame 0 PTS and Audio frame 0 PTS must both equal PrerollTicks90k (126000).
	if videoPTSs[0] != uint64(PrerollTicks90k) || audioPTSs[0] != uint64(PrerollTicks90k) {
		t.Fatalf("expected aligned initial PTS=%d, got video=%d audio=%d", PrerollTicks90k, videoPTSs[0], audioPTSs[0])
	}
	// Video frame 0 DTS was shifted by minCTS=-3000 -> 123000 (positive, no underflow!).
	if videoDTSs[0] != uint64(PrerollTicks90k-3000) {
		t.Fatalf("video[0] DTS = %d, want %d", videoDTSs[0], PrerollTicks90k-3000)
	}
	// Monotonic video DTS.
	for i := 1; i < len(videoDTSs); i++ {
		if videoDTSs[i] <= videoDTSs[i-1] {
			t.Fatalf("video DTS not strictly increasing: %v", videoDTSs)
		}
	}
}

func TestMuxPATPMTContinuityPCRAndAudioCodecs(t *testing.T) {
	vCfg := &cmaf.TrackConfig{
		TrackID:       1,
		Codec:         cmaf.CodecHEVC,
		Timescale:     90000,
		CodecConfig:   makeTestHVCC(),
		NALLengthSize: 4,
	}
	// Create 3 video frames spaced 45ms apart (4050 ticks > 3600 PCR interval)
	// with a large frame spanning multiple TS packets to verify CC wraparound (>16 packets).
	bigNAL := append([]byte{0x26, 0x01}, bytes.Repeat([]byte{0xAB}, 3500)...)
	vTrack := &cmaf.SegmentTrack{
		TrackID:             1,
		Codec:               cmaf.CodecHEVC,
		BaseMediaDecodeTime: 0,
		Samples: []cmaf.Sample{
			{Data: makeLengthPrefixedNAL(4, bigNAL), Duration: 4050, IsSync: true},
			{Data: makeLengthPrefixedNAL(4, []byte{0x02, 0x01, 0xCC, 0xDD}), Duration: 4050, IsSync: false},
			{Data: makeLengthPrefixedNAL(4, []byte{0x02, 0x01, 0xEE, 0xFF}), Duration: 4050, IsSync: false},
		},
	}

	for _, tc := range []struct {
		codec      cmaf.Codec
		streamType byte
		regTag     string
		streamID   byte
	}{
		{cmaf.CodecAAC, StreamTypeAAC, "", StreamIDAudio},
		{cmaf.CodecAC3, StreamTypeAC3, "AC-3", StreamIDPrivate},
		{cmaf.CodecEAC3, StreamTypeEAC3, "EAC3", StreamIDPrivate},
	} {
		t.Run(string(tc.codec), func(t *testing.T) {
			aCfg := &cmaf.TrackConfig{
				TrackID:     1,
				Codec:       tc.codec,
				Timescale:   48000,
				SampleRate:  48000,
				Channels:    2,
				CodecConfig: []byte{0x11, 0x90},
			}
			aTrack := &cmaf.SegmentTrack{
				TrackID:             1,
				Codec:               tc.codec,
				BaseMediaDecodeTime: 0,
				Samples: []cmaf.Sample{
					{Data: []byte{0x0B, 0x77, 0x01, 0x02, 0x03, 0x04}, Duration: 1536, IsSync: true},
					{Data: []byte{0x0B, 0x77, 0x05, 0x06, 0x07, 0x08}, Duration: 1536, IsSync: true},
				},
			}

			tsData, err := BuildSegment(vCfg, vTrack, aCfg, aTrack)
			if err != nil {
				t.Fatalf("BuildSegment(%s): %v", tc.codec, err)
			}
			if len(tsData)%PacketSize != 0 || len(tsData) < 4*PacketSize {
				t.Fatalf("invalid TS length %d", len(tsData))
			}

			// Verify PAT (packet 0) CRC32 and PMT PID.
			pat := tsData[:PacketSize]
			patSecLen := int(pat[6]&0x0F)<<8 | int(pat[7])
			patSec := pat[5 : 5+3+patSecLen]
			if MPEG2CRC32(patSec) != 0 {
				t.Fatal("PAT MPEG-2 CRC32 verification failed")
			}

			// Verify PMT (packet 1) CRC32, HEVC stream type, and audio stream type + registration descriptor.
			pmt := tsData[PacketSize : 2*PacketSize]
			pmtSecLen := int(pmt[6]&0x0F)<<8 | int(pmt[7])
			pmtSec := pmt[5 : 5+3+pmtSecLen]
			if MPEG2CRC32(pmtSec) != 0 {
				t.Fatal("PMT MPEG-2 CRC32 verification failed")
			}
			if !bytes.Contains(pmtSec, []byte{StreamTypeHEVC, 0xE1, 0x00}) {
				t.Fatal("PMT missing HEVC video elementary stream entry")
			}
			if !bytes.Contains(pmtSec, []byte{tc.streamType, 0xE1, 0x01}) {
				t.Fatalf("PMT missing audio stream_type 0x%02X entry", tc.streamType)
			}
			if tc.regTag != "" && !bytes.Contains(pmtSec, append([]byte{0x05, 0x04}, []byte(tc.regTag)...)) {
				t.Fatalf("PMT missing registration descriptor %q", tc.regTag)
			}

			// Verify continuity counters, PCR count, RAI on first keyframe, and PES stream_id.
			ccExpected := make(map[uint16]byte)
			var pcrCount int
			var raiCount int
			var audioStreamIDSeen byte
			for off := 0; off < len(tsData); off += PacketSize {
				pkt := tsData[off : off+PacketSize]
				if pkt[0] != SyncByte {
					t.Fatalf("missing sync byte at packet %d", off/PacketSize)
				}
				pid := uint16(pkt[1]&0x1F)<<8 | uint16(pkt[2])
				cc := pkt[3] & 0x0F
				if wantCC, ok := ccExpected[pid]; ok && cc != wantCC {
					t.Fatalf("PID 0x%04X CC mismatch at packet %d: got %d, want %d", pid, off/PacketSize, cc, wantCC)
				}
				ccExpected[pid] = (cc + 1) & 0x0F

				afc := (pkt[3] >> 4) & 0x03
				pos := 4
				if afc == 3 {
					afLen := int(pkt[4])
					if afLen > 0 {
						flags := pkt[5]
						if flags&0x40 != 0 {
							raiCount++
						}
						if flags&0x10 != 0 {
							pcrCount++
							pcrBase := decodePCRBase(pkt[6:12])
							if pcrBase < uint64(PrerollTicks90k) {
								t.Fatalf("unexpected PCR base %d < preroll", pcrBase)
							}
						}
					}
					pos += 1 + afLen
				}
				if (pkt[1]&0x40) != 0 && pid == PIDAudio {
					audioStreamIDSeen = pkt[pos+3]
				}
			}
			if pcrCount != 3 {
				t.Fatalf("expected 3 PCR packets (at 0ms, 45ms, 90ms), got %d", pcrCount)
			}
			if raiCount != 1 {
				t.Fatalf("expected 1 random_access_indicator (sync keyframe), got %d", raiCount)
			}
			if audioStreamIDSeen != tc.streamID {
				t.Fatalf("audio PES stream_id = 0x%02X, want 0x%02X", audioStreamIDSeen, tc.streamID)
			}
		})
	}
}

func TestBuildSegmentVideoOnlyAndAudioOnly(t *testing.T) {
	vCfg := &cmaf.TrackConfig{
		TrackID:       1,
		Codec:         cmaf.CodecH264,
		Timescale:     90000,
		CodecConfig:   makeTestAVCC(4),
		NALLengthSize: 4,
	}
	vTrack := &cmaf.SegmentTrack{
		TrackID: 1,
		Codec:   cmaf.CodecH264,
		Samples: []cmaf.Sample{{Data: makeLengthPrefixedNAL(4, []byte{0x65, 0x88, 0x01}), Duration: 3000, IsSync: true}},
	}
	vTS, err := BuildSegment(vCfg, vTrack, nil, nil)
	if err != nil || len(vTS) == 0 || len(vTS)%PacketSize != 0 {
		t.Fatalf("video-only BuildSegment failed: len=%d err=%v", len(vTS), err)
	}
	// PMT PCR_PID must be PIDVideo (0x0100).
	pmtV := vTS[PacketSize : 2*PacketSize]
	pcrPIDV := uint16(pmtV[13]&0x1F)<<8 | uint16(pmtV[14])
	if pcrPIDV != PIDVideo {
		t.Fatalf("video-only PCR_PID = 0x%04X, want 0x%04X", pcrPIDV, PIDVideo)
	}

	aCfg := &cmaf.TrackConfig{
		TrackID:     1,
		Codec:       cmaf.CodecAAC,
		Timescale:   48000,
		SampleRate:  48000,
		Channels:    2,
		CodecConfig: []byte{0x11, 0x90},
	}
	aTrack := &cmaf.SegmentTrack{
		TrackID: 1,
		Codec:   cmaf.CodecAAC,
		Samples: []cmaf.Sample{{Data: []byte{0x21, 0x10, 0x04, 0x60}, Duration: 1024, IsSync: true}},
	}
	aTS, err := BuildSegment(nil, nil, aCfg, aTrack)
	if err != nil || len(aTS) == 0 || len(aTS)%PacketSize != 0 {
		t.Fatalf("audio-only BuildSegment failed: len=%d err=%v", len(aTS), err)
	}
	// PMT PCR_PID must be PIDAudio (0x0101).
	pmtA := aTS[PacketSize : 2*PacketSize]
	pcrPIDA := uint16(pmtA[13]&0x1F)<<8 | uint16(pmtA[14])
	if pcrPIDA != PIDAudio {
		t.Fatalf("audio-only PCR_PID = 0x%04X, want 0x%04X", pcrPIDA, PIDAudio)
	}
}

func TestHLSv3ManifestGeneration(t *testing.T) {
	master, err := BuildTSMasterPlaylist(hls.MasterPlaylistSpec{
		Video: hls.VideoRendition{
			BandwidthBPS: 4_500_000,
			Width:        1920,
			Height:       1080,
			Codec:        "avc1.640028,mp4a.40.2",
			URI:          "audio-1/main.m3u8",
		},
		Query: "ticket=abc123",
	})
	if err != nil {
		t.Fatalf("BuildTSMasterPlaylist: %v", err)
	}
	mStr := string(master)
	if !strings.Contains(mStr, "#EXTM3U\n#EXT-X-VERSION:3\n") {
		t.Fatalf("missing HLS v3 header:\n%s", mStr)
	}
	if !strings.Contains(mStr, `#EXT-X-STREAM-INF:BANDWIDTH=4500000,RESOLUTION=1920x1080,CODECS="avc1.640028,mp4a.40.2"`) {
		t.Fatalf("unexpected STREAM-INF:\n%s", mStr)
	}
	if !strings.Contains(mStr, "audio-1/main.m3u8?ticket=abc123\n") {
		t.Fatalf("missing variant URI:\n%s", mStr)
	}

	segs := []cmaf.SegmentSpec{
		{StartMS: 0, EndMS: 4000},
		{StartMS: 4000, EndMS: 8500},
	}
	media, err := BuildTSMediaPlaylist(segs, func(i int) string {
		return fmt.Sprintf("seg/%d.ts?ticket=abc123", i)
	})
	if err != nil {
		t.Fatalf("BuildTSMediaPlaylist: %v", err)
	}
	pStr := string(media)
	for _, want := range []string{
		"#EXTM3U\n",
		"#EXT-X-VERSION:3\n",
		"#EXT-X-TARGETDURATION:5\n",
		"#EXT-X-PLAYLIST-TYPE:VOD\n",
		"#EXTINF:4.000,\nseg/0.ts?ticket=abc123\n",
		"#EXTINF:4.500,\nseg/1.ts?ticket=abc123\n",
		"#EXT-X-ENDLIST\n",
	} {
		if !strings.Contains(pStr, want) {
			t.Fatalf("media playlist missing %q:\n%s", want, pStr)
		}
	}
	if strings.Contains(pStr, "#EXT-X-MAP") {
		t.Fatalf("HLS v3 TS playlist must NOT include EXT-X-MAP:\n%s", pStr)
	}
}

func TestDTSInterleavingAnd33BitWraparound(t *testing.T) {
	vCfg := &cmaf.TrackConfig{
		TrackID:       1,
		Codec:         cmaf.CodecH264,
		Timescale:     90000,
		CodecConfig:   makeTestAVCC(4),
		NALLengthSize: 4,
	}
	// Video at 0ms, 40ms, 80ms; audio at 0ms, 21.3ms, 42.6ms, 64ms, 85.3ms -> must interleave in monotonic DTS order.
	vTrack := &cmaf.SegmentTrack{
		TrackID:             1,
		Codec:               cmaf.CodecH264,
		BaseMediaDecodeTime: 0,
		Samples: []cmaf.Sample{
			{Data: makeLengthPrefixedNAL(4, []byte{0x65, 0x88, 0x01}), Duration: 3600, IsSync: true},
			{Data: makeLengthPrefixedNAL(4, []byte{0x41, 0x9A, 0x02}), Duration: 3600, IsSync: false},
			{Data: makeLengthPrefixedNAL(4, []byte{0x41, 0x9A, 0x03}), Duration: 3600, IsSync: false},
		},
	}
	aCfg := &cmaf.TrackConfig{
		TrackID:     1,
		Codec:       cmaf.CodecAAC,
		Timescale:   48000,
		SampleRate:  48000,
		Channels:    2,
		CodecConfig: []byte{0x11, 0x90},
	}
	aTrack := &cmaf.SegmentTrack{
		TrackID:             1,
		Codec:               cmaf.CodecAAC,
		BaseMediaDecodeTime: 0,
		Samples: []cmaf.Sample{
			{Data: []byte{0x21, 0x10, 0x04, 0x60}, Duration: 1024, IsSync: true},
			{Data: []byte{0x21, 0x10, 0x04, 0x61}, Duration: 1024, IsSync: true},
			{Data: []byte{0x21, 0x10, 0x04, 0x62}, Duration: 1024, IsSync: true},
			{Data: []byte{0x21, 0x10, 0x04, 0x63}, Duration: 1024, IsSync: true},
			{Data: []byte{0x21, 0x10, 0x04, 0x64}, Duration: 1024, IsSync: true},
		},
	}

	tsData, err := BuildSegment(vCfg, vTrack, aCfg, aTrack)
	if err != nil {
		t.Fatalf("BuildSegment interleave: %v", err)
	}
	var lastDTS uint64
	var sawOrder []uint16
	for off := 0; off < len(tsData); off += PacketSize {
		pkt := tsData[off : off+PacketSize]
		if (pkt[1] & 0x40) == 0 {
			continue
		}
		pid := uint16(pkt[1]&0x1F)<<8 | uint16(pkt[2])
		if pid != PIDVideo && pid != PIDAudio {
			continue
		}
		pos := 4
		if (pkt[3]>>4)&0x03 == 3 {
			pos += 1 + int(pkt[4])
		}
		pes := pkt[pos:]
		dts := decodeTS33(pes[9:14])
		if pes[7]&0xC0 == 0xC0 {
			dts = decodeTS33(pes[14:19])
		}
		if dts < lastDTS {
			t.Fatalf("interleaved DTS went backwards: %d < %d", dts, lastDTS)
		}
		lastDTS = dts
		sawOrder = append(sawOrder, pid)
	}
	wantOrder := []uint16{PIDVideo, PIDAudio, PIDAudio, PIDVideo, PIDAudio, PIDAudio, PIDVideo, PIDAudio}
	if len(sawOrder) != len(wantOrder) {
		t.Fatalf("interleaved PID count = %d, want %d (%v)", len(sawOrder), len(wantOrder), sawOrder)
	}
	for i := range wantOrder {
		if sawOrder[i] != wantOrder[i] {
			t.Fatalf("interleaved order = %v, want %v", sawOrder, wantOrder)
		}
	}

	// Verify 33-bit PTS/DTS wraparound across (1 << 33).
	nearWrap := (uint64(1) << 33) - uint64(PrerollTicks90k) - 1000
	wrapTrack := &cmaf.SegmentTrack{
		TrackID:             1,
		Codec:               cmaf.CodecH264,
		BaseMediaDecodeTime: nearWrap,
		Samples: []cmaf.Sample{
			{Data: makeLengthPrefixedNAL(4, []byte{0x65, 0x88, 0x01}), Duration: 3000, IsSync: true},
			{Data: makeLengthPrefixedNAL(4, []byte{0x41, 0x9A, 0x02}), Duration: 3000, IsSync: false},
		},
	}
	wrapTS, err := BuildSegment(vCfg, wrapTrack, nil, nil)
	if err != nil {
		t.Fatalf("BuildSegment wraparound: %v", err)
	}
	var ptsVals []uint64
	for off := 0; off < len(wrapTS); off += PacketSize {
		pkt := wrapTS[off : off+PacketSize]
		if (pkt[1] & 0x40) == 0 {
			continue
		}
		pid := uint16(pkt[1]&0x1F)<<8 | uint16(pkt[2])
		if pid != PIDVideo {
			continue
		}
		pos := 4
		if (pkt[3]>>4)&0x03 == 3 {
			pos += 1 + int(pkt[4])
		}
		ptsVals = append(ptsVals, decodeTS33(pkt[pos+9:pos+14]))
	}
	if len(ptsVals) != 2 || ptsVals[0] != (1<<33)-1000 || ptsVals[1] != 2000 {
		t.Fatalf("33-bit wraparound PTS = %v, want [%d 2000]", ptsVals, (1<<33)-1000)
	}
}

func resolveTestCPUHelperBin() string {
	if p := strings.TrimSpace(os.Getenv("GOBY_CPU_HELPER_BIN")); p != "" {
		return p
	}
	if primary := strings.TrimSpace(os.Getenv("GOBY_HELPER_BIN")); primary != "" {
		sibling := filepath.Join(filepath.Dir(primary), "goby-cpu-helper")
		if info, err := os.Stat(sibling); err == nil && !info.IsDir() {
			return sibling
		}
		return primary
	}
	if p, err := exec.LookPath("goby-cpu-helper"); err == nil {
		return p
	}
	return ""
}

func indexMP4ViaRustHelper(t *testing.T, pool *gpupool.Pool, f *os.File, size, mtimeNS int64, videoIdx int, audioIdxs []int) *cmaf.MultiAudioIndex {
	t.Helper()
	spec := struct {
		JobID             string `json:"job_id"`
		SourceMtimeNS     int64  `json:"source_mtime_ns"`
		VideoTrackIdx     int    `json:"video_track_idx"`
		AudioTrackIdxs    []int  `json:"audio_track_idxs,omitempty"`
		FallbackAutoAudio bool   `json:"fallback_auto_audio,omitempty"`
	}{
		JobID:             "mpegts-test-idx",
		SourceMtimeNS:     mtimeNS,
		VideoTrackIdx:     videoIdx,
		AudioTrackIdxs:    audioIdxs,
		FallbackAutoAudio: len(audioIdxs) > 0,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var blob []byte
	if _, err := pool.RunJobWithFDs(
		ctx,
		helperwire.JobKindBuildIndex,
		spec,
		f,
		nil,
		true,
		func(r io.Reader) (bool, error) {
			data, rerr := io.ReadAll(io.LimitReader(r, cmaf.MaxIndexMemoryBytes+1))
			if rerr != nil {
				return false, rerr
			}
			blob = data
			return false, nil
		},
	); err != nil {
		t.Fatalf("Rust build_index: %v", err)
	}
	idx, _, err := cmaf.UnmarshalMultiAudioIndex(blob, size)
	if err != nil {
		t.Fatalf("UnmarshalMultiAudioIndex: %v", err)
	}
	return idx
}

func TestBuildSegmentFromSyntheticCMAFIndex(t *testing.T) {
	vSamples := [][]byte{
		append(binary.BigEndian.AppendUint32(nil, 4), 0x65, 0x01, 0x02, 0x03),
		append(binary.BigEndian.AppendUint32(nil, 4), 0x41, 0x04, 0x05, 0x06),
		append(binary.BigEndian.AppendUint32(nil, 4), 0x65, 0x07, 0x08, 0x09),
		append(binary.BigEndian.AppendUint32(nil, 4), 0x41, 0x0A, 0x0B, 0x0C),
	}
	aSamples := [][]byte{
		{0x21, 0x10, 0x01, 0xAA},
		{0x21, 0x10, 0x02, 0xBB},
		{0x21, 0x10, 0x03, 0xCC},
		{0x21, 0x10, 0x04, 0xDD},
	}
	mp4Bytes, built := cmaftest.BuildSyntheticMP4Fixture(cmaftest.SyntheticMP4Spec{
		MovieTimescale: 1000,
		MovieDuration:  4000,
		Video: &cmaftest.SyntheticMP4TrackSpec{
			ContainerTrackIndex: 0,
			Config: cmaf.TrackConfig{
				TrackID:       1,
				Codec:         cmaf.CodecH264,
				Timescale:     90000,
				Width:         1280,
				Height:        720,
				CodecConfig:   makeTestAVCC(4),
				NALLengthSize: 4,
			},
			Samples: vSamples,
			STTS:    []cmaftest.MP4STTSEntry{{Count: 4, Delta: 90000}},
			STSS:    []uint32{1, 3},
		},
		Audios: []cmaftest.SyntheticMP4TrackSpec{
			{
				ContainerTrackIndex: 1,
				Config: cmaf.TrackConfig{
					TrackID:     2,
					Codec:       cmaf.CodecAAC,
					Timescale:   48000,
					SampleRate:  48000,
					Channels:    2,
					SampleSize:  16,
					CodecConfig: []byte{0x11, 0x90},
				},
				Samples: aSamples,
				STTS:    []cmaftest.MP4STTSEntry{{Count: 4, Delta: 48000}},
			},
		},
	})
	idx, err := cmaftest.UnmarshalBuiltIndex(built)
	if err != nil {
		t.Fatalf("UnmarshalBuiltIndex: %v", err)
	}
	r := bytes.NewReader(mp4Bytes)
	segs := idx.Segments(2000)
	if len(segs) != 2 {
		t.Fatalf("expected 2 segments, got %d", len(segs))
	}
	for i, seg := range segs {
		vTrack, err := idx.ReadVideoSegment(r, seg)
		if err != nil {
			t.Fatalf("ReadVideoSegment(%d): %v", i, err)
		}
		aTrack, err := idx.ReadAudioSegment(r, 0, seg)
		if err != nil {
			t.Fatalf("ReadAudioSegment(%d): %v", i, err)
		}
		tsBytes, err := BuildSegment(idx.VideoTrack, &vTrack, &idx.AudioTracks[0].Config, &aTrack)
		if err != nil {
			t.Fatalf("BuildSegment(%d): %v", i, err)
		}
		if len(tsBytes) == 0 || len(tsBytes)%PacketSize != 0 {
			t.Fatalf("seg %d invalid TS length: %d", i, len(tsBytes))
		}
	}
}

// TestFFmpegFFprobeValidation synthesizes real H.264+AAC (with B-frames) and
// HEVC+AC-3 MP4 fixtures via ffmpeg, indexes them with the real Rust
// goby-cpu-helper (build_index), muxes initial and middle seek segments with
// BuildSegment, and validates every segment with ffprobe (stream detection,
// timestamps, A/V sync < 25ms) and ffmpeg full decode (zero errors/warnings).
func TestFFmpegFFprobeValidation(t *testing.T) {
	helperBin := resolveTestCPUHelperBin()
	if helperBin == "" {
		t.Skip("goby-cpu-helper not found (set GOBY_CPU_HELPER_BIN/GOBY_HELPER_BIN or put on PATH); skipping real bitstream validation")
	}
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found in PATH; skipping real bitstream validation")
	}
	ffprobePath, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not found in PATH; skipping real bitstream validation")
	}

	pool := gpupool.New(gpupool.Config{
		HelperBin:      helperBin,
		Lane:           helperwire.LaneBackground,
		PoolSize:       1,
		StartupTimeout: 10 * time.Second,
		CancelTimeout:  3 * time.Second,
		CacheDir:       t.TempDir(),
	})
	startCtx, startCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer startCancel()
	if err := pool.Start(startCtx); err != nil {
		t.Fatalf("pool.Start(%s): %v", helperBin, err)
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		_ = pool.Close(closeCtx)
	})

	tmpDir := t.TempDir()

	encListOut, _ := exec.Command(ffmpegPath, "-hide_banner", "-encoders").CombinedOutput()
	hasEncoder := func(name string) bool {
		return strings.Contains(string(encListOut), " "+name+" ")
	}

	cases := []struct {
		name        string
		reqEncoders []string
		vcodecArgs  []string
		acodecArgs  []string
		wantVCodec  string
		wantACodec  string
	}{
		{
			name:        "h264_bframes_aac",
			reqEncoders: []string{"libx264", "aac"},
			vcodecArgs:  []string{"-c:v", "libx264", "-profile:v", "high", "-bf", "2", "-g", "30", "-keyint_min", "30", "-sc_threshold", "0", "-pix_fmt", "yuv420p"},
			acodecArgs:  []string{"-c:a", "aac", "-ar", "48000", "-ac", "2", "-b:a", "128k"},
			wantVCodec:  "h264",
			wantACodec:  "aac",
		},
		{
			name:        "hevc_ac3",
			reqEncoders: []string{"libx265", "ac3"},
			vcodecArgs:  []string{"-c:v", "libx265", "-x265-params", "keyint=30:min-keyint=30:scenecut=0", "-pix_fmt", "yuv420p"},
			acodecArgs:  []string{"-c:a", "ac3", "-ar", "48000", "-ac", "2", "-b:a", "192k"},
			wantVCodec:  "hevc",
			wantACodec:  "ac3",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, enc := range tc.reqEncoders {
				if !hasEncoder(enc) {
					t.Skipf("ffmpeg missing encoder %q for %s", enc, tc.name)
				}
			}
			mp4Path := filepath.Join(tmpDir, tc.name+".mp4")
			args := []string{
				"-hide_banner", "-loglevel", "error", "-y",
				"-f", "lavfi", "-i", "testsrc=duration=6:size=320x240:rate=30",
				"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=6",
			}
			args = append(args, tc.vcodecArgs...)
			args = append(args, tc.acodecArgs...)
			args = append(args, "-movflags", "+faststart", mp4Path)

			if out, err := exec.Command(ffmpegPath, args...).CombinedOutput(); err != nil {
				if strings.Contains(string(out), "Unknown encoder") || strings.Contains(string(out), "Encoder") {
					t.Skipf("ffmpeg missing encoder for %s: %s", tc.name, string(out))
				}
				t.Fatalf("ffmpeg generate %s: %v\n%s", tc.name, err, string(out))
			}

			f, err := os.Open(mp4Path)
			if err != nil {
				t.Fatalf("open mp4: %v", err)
			}
			defer func() { _ = f.Close() }()
			st, err := f.Stat()
			if err != nil {
				t.Fatalf("stat mp4: %v", err)
			}

			idx := indexMP4ViaRustHelper(t, pool, f, st.Size(), st.ModTime().UnixNano(), 0, []int{1})
			segs := idx.Segments(2000)
			if len(segs) < 2 {
				t.Fatalf("expected at least 2 segments, got %d", len(segs))
			}

			// Validate segment 0 and a middle seek segment.
			for _, segIdx := range []int{0, len(segs) / 2} {
				vTrack, err := idx.ReadVideoSegment(f, segs[segIdx])
				if err != nil {
					t.Fatalf("ReadVideoSegment(%d): %v", segIdx, err)
				}
				aTrack, err := idx.ReadAudioSegment(f, 0, segs[segIdx])
				if err != nil {
					t.Fatalf("ReadAudioSegment(%d): %v", segIdx, err)
				}
				tsBytes, err := BuildSegment(idx.VideoTrack, &vTrack, &idx.AudioTracks[0].Config, &aTrack)
				if err != nil {
					t.Fatalf("BuildSegment(%d): %v", segIdx, err)
				}

				tsPath := filepath.Join(tmpDir, fmt.Sprintf("%s_seg%d.ts", tc.name, segIdx))
				if err := os.WriteFile(tsPath, tsBytes, 0o600); err != nil {
					t.Fatalf("write ts: %v", err)
				}

				// 1. Validate streams and A/V sync via ffprobe.
				probeOut, err := exec.Command(ffprobePath,
					"-v", "error",
					"-print_format", "json",
					"-show_streams",
					tsPath,
				).CombinedOutput()
				if err != nil {
					t.Fatalf("ffprobe seg %d: %v\n%s", segIdx, err, string(probeOut))
				}
				var probed struct {
					Streams []struct {
						CodecType string `json:"codec_type"`
						CodecName string `json:"codec_name"`
						StartTime string `json:"start_time"`
					} `json:"streams"`
				}
				if err := json.Unmarshal(probeOut, &probed); err != nil {
					t.Fatalf("unmarshal ffprobe: %v\n%s", err, string(probeOut))
				}

				var vStart, aStart float64
				var sawV, sawA bool
				for _, s := range probed.Streams {
					startSec, parseErr := strconv.ParseFloat(s.StartTime, 64)
					if parseErr != nil {
						t.Fatalf("seg %d invalid start_time %q for %s", segIdx, s.StartTime, s.CodecType)
					}
					switch s.CodecType {
					case "video":
						if s.CodecName != tc.wantVCodec {
							t.Fatalf("seg %d video codec = %q, want %q", segIdx, s.CodecName, tc.wantVCodec)
						}
						vStart = startSec
						sawV = true
					case "audio":
						if s.CodecName != tc.wantACodec {
							t.Fatalf("seg %d audio codec = %q, want %q", segIdx, s.CodecName, tc.wantACodec)
						}
						aStart = startSec
						sawA = true
					}
				}
				if !sawV || !sawA {
					t.Fatalf("seg %d missing stream(s): sawV=%v sawA=%v", segIdx, sawV, sawA)
				}
				maxSyncMS := 25.0
				if tc.wantACodec == "ac3" || tc.wantACodec == "eac3" {
					// AC-3/E-AC-3 frame duration is 32ms (1536 samples @ 48kHz), well within ITU-R BT.1359 +-45ms.
					maxSyncMS = 35.0
				}
				if diffMS := math.Abs(vStart-aStart) * 1000.0; diffMS >= maxSyncMS {
					t.Fatalf("seg %d A/V sync offset %.2fms >= %.0fms (vStart=%.4fs aStart=%.4fs)", segIdx, diffMS, maxSyncMS, vStart, aStart)
				}

				// 2. Full decode check with ffmpeg: assert ZERO errors or warnings.
				decOut, err := exec.Command(ffmpegPath,
					"-v", "error",
					"-f", "mpegts",
					"-i", tsPath,
					"-f", "null", "-",
				).CombinedOutput()
				if err != nil || len(bytes.TrimSpace(decOut)) > 0 {
					t.Fatalf("ffmpeg decode seg %d failed/warned: err=%v output=%q", segIdx, err, string(decOut))
				}
			}
		})
	}
}

func TestExtractVideoNALsAVCCLength256To511NotMisreadAsAnnexB(t *testing.T) {
	// A 4-byte AVCC NAL length of 300 bytes encodes as 00 00 01 2C, whose first
	// 3 bytes match a 3-byte Annex-B start code (00 00 01). Ensure strict AVCC
	// length parsing takes precedence over 3-byte Annex-B heuristics.
	nal := make([]byte, 300)
	nal[0] = 0x41 // non-IDR H.264 slice header
	for i := 1; i < len(nal); i++ {
		nal[i] = byte(i)
	}
	sample := make([]byte, 4+len(nal))
	binary.BigEndian.PutUint32(sample[0:4], uint32(len(nal)))
	copy(sample[4:], nal)

	nals, err := extractVideoNALs(sample, 4)
	if err != nil {
		t.Fatalf("extractVideoNALs: %v", err)
	}
	if len(nals) != 1 || len(nals[0]) != len(nal) || nals[0][0] != 0x41 {
		t.Fatalf("got %d NALs (len0=%d hdr0=0x%02x), want 1 NAL (len=300 hdr=0x41)",
			len(nals), len(nals[0]), nals[0][0])
	}
}
