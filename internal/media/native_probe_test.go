package media

import "testing"

func TestNativeProbeCodecEdgeGuards(t *testing.T) {
	t.Run("vpcc_sdr_and_hdr_rejection", func(t *testing.T) {
		// Version 1, Profile 0, level 31, 8-bit 4:2:0 TV range, BT.709.
		sdr := []byte{1, 0, 0, 0, 0, 31, (8 << 4) | (0 << 1) | 0, 1, 1, 1, 0, 0}
		cfg, ok := parseVPCC(sdr)
		if !ok {
			t.Fatal("expected SDR Profile 0 vpcC to succeed")
		}
		if cfg.profile != "Profile 0" || cfg.pixelFormat != "yuv420p" || cfg.colorPrimaries != "bt709" {
			t.Fatalf("unexpected vpcC config: %+v", cfg)
		}
		// 10-bit VP9 Profile 2 -> must reject for ffprobe fallback.
		hdr10 := []byte{1, 0, 0, 0, 2, 41, (10 << 4) | (0 << 1) | 0, 9, 16, 9, 0, 0}
		if _, ok := parseVPCC(hdr10); ok {
			t.Fatal("expected 10-bit PQ vpcC to fall back to ffprobe")
		}
	})

	t.Run("eac3_dec3_atmos_and_dependent_substream_rejection", func(t *testing.T) {
		// Single independent 5.1 substream, 448 kbps, 48 kHz, 0 dependent substreams (5 bytes).
		// data_rate=448 (0x1C0 -> 13 bits), num_ind_sub=0 (3 bits) => 0x0E00
		// fscod=0 (2b), bsid=16 (5b), res=0 (1b), asvc=0 (1b), bsmod=0 (3b), acmod=7 (3b), lfeon=1 (1b)
		// res=0 (3b), num_dep_sub=0 (4b), res=0 (1b)
		clean := []byte{0x0e, 0x00, 0x20, 0x0f, 0x00}
		sr, ch, lay, br, ok := parseEAC3DEC3(clean)
		if !ok || sr != 48000 || ch != 6 || lay != "5.1(side)" || br != 448000 {
			t.Fatalf("unexpected clean dec3 parse: ok=%v sr=%d ch=%d lay=%q br=%d", ok, sr, ch, lay, br)
		}
		// Trailing JOC / Atmos extension byte -> must fall back.
		atmos := append(append([]byte(nil), clean...), 0x01)
		if _, _, _, _, ok := parseEAC3DEC3(atmos); ok {
			t.Fatal("expected Atmos JOC dec3 to fall back to ffprobe")
		}
		// Dependent substream (num_dep_sub=1) -> must fall back.
		dep := []byte{0x0e, 0x00, 0x20, 0x0f, 0x02}
		if _, _, _, _, ok := parseEAC3DEC3(dep); ok {
			t.Fatal("expected dependent-substream dec3 to fall back to ffprobe")
		}
	})

	t.Run("dts_exss_rejection", func(t *testing.T) {
		// Minimal core header (fsize=15 -> coreSize=16) followed by EXSS sync 0x64582025.
		frame := make([]byte, 24)
		frame[0], frame[1], frame[2], frame[3] = 0x7f, 0xfe, 0x80, 0x01
		// Set FSIZE=15, AMODE=9, SFREQ=13 (48kHz), RATE=15 (768k), LFF=1
		// Bits after sync (32b): FTYPE(1)=1, SHORT(5)=31, CPF(1)=0, NBLKS(7)=15, FSIZE(14)=15
		// Bytes 4..7: 1_11111_0_0001111_00000000001111...
		frame[4] = 0xfc
		frame[5] = 0x3c
		frame[6] = 0x00
		frame[7] = 0xf0 | (9 >> 2)
		frame[8] = ((9 & 3) << 6) | (13 << 2) | (15 >> 3)
		frame[9] = ((15 & 7) << 5)
		frame[10] = 0x00
		frame[11] = 0x20 // LFF=1
		// Append EXSS syncword at offset 16.
		frame[16], frame[17], frame[18], frame[19] = 0x64, 0x58, 0x20, 0x25
		if _, _, _, _, _, ok := parseDTSFrameHeader(frame); ok {
			t.Fatal("expected DTS with EXSS extension to fall back to ffprobe")
		}
	})

	t.Run("mp3_vbr_xing_rejection", func(t *testing.T) {
		// Valid MPEG-1 Layer III 192 kbps 44.1 kHz stereo frame with Xing VBR header.
		frame := make([]byte, 64)
		frame[0], frame[1], frame[2], frame[3] = 0xff, 0xfb, 0xb0, 0x00
		if sr, ch, lay, br, ok := parseMP3FrameHeader(frame); !ok || sr != 44100 || ch != 2 || lay != "stereo" || br != 192000 {
			t.Fatalf("unexpected CBR MP3 parse: ok=%v sr=%d ch=%d lay=%q br=%d", ok, sr, ch, lay, br)
		}
		copy(frame[36:], "Xing")
		if _, _, _, _, ok := parseMP3FrameHeader(frame); ok {
			t.Fatal("expected VBR Xing MP3 to fall back to ffprobe")
		}
	})
}
