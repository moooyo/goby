package stream

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"

	"github.com/moooyo/goby/internal/kernel/cmaf"
)

func buildSyntheticAACAudioStream(
	t *testing.T,
	baseStartUnits uint64,
	chunks int,
	framesPerChunk int,
	frameDuration uint32,
	useTFHDDefaultDur bool,
) (initSeg []byte, streamBytes []byte, allPayloads []byte) {
	t.Helper()

	initSeg, err := cmaf.BuildInitSegment([]cmaf.TrackConfig{
		{
			TrackID:     1,
			Codec:       cmaf.CodecAAC,
			Timescale:   48000,
			SampleRate:  48000,
			Channels:    2,
			CodecConfig: sampleAACASC(2, 3, 2),
		},
	})
	if err != nil {
		t.Fatalf("BuildInitSegment: %v", err)
	}

	var stream bytes.Buffer
	stream.Write(initSeg)

	curDTS := baseStartUnits
	frameIndex := 0
	for c := 0; c < chunks; c++ {
		samples := make([]cmaf.Sample, framesPerChunk)
		for i := 0; i < framesPerChunk; i++ {
			// Variable frame sizes (12..19 bytes) with unique deterministic pattern
			// per frame so any dropped, reordered, or duplicated sample is caught.
			sz := 12 + (frameIndex % 8)
			payload := make([]byte, sz)
			binary.BigEndian.PutUint32(payload[0:4], uint32(frameIndex))
			for j := 4; j < sz; j++ {
				payload[j] = byte((frameIndex*31 + j*17) & 0xFF)
			}
			samples[i] = cmaf.Sample{
				Data:     payload,
				Duration: frameDuration,
				IsSync:   true,
			}
			allPayloads = append(allPayloads, payload...)
			frameIndex++
		}

		var seg []byte
		if useTFHDDefaultDur {
			// Mimic FFmpeg's typical audio fMP4 output: default_sample_duration in tfhd,
			// only data_offset + sample_size in trun.
			w := newBoxWriter(512 + framesPerChunk*24)
			moofStart := w.beginBox("moof")
			mfhd := w.beginFullBox("mfhd", 0, 0)
			w.u32(uint32(c + 1))
			w.endBox(mfhd)

			traf := w.beginBox("traf")
			tfhd := w.beginFullBox("tfhd", 0, tfhdFlagDefaultBaseIsMoof|tfhdFlagDefaultSampleDurationPresent|tfhdFlagDefaultSampleFlagsPresent)
			w.u32(1)
			w.u32(frameDuration)
			w.u32(sampleFlagSync)
			w.endBox(tfhd)

			tfdt := w.beginFullBox("tfdt", 1, 0)
			w.u64(curDTS)
			w.endBox(tfdt)

			trun := w.beginFullBox("trun", 0, trunFlagDataOffsetPresent|trunFlagSampleSizePresent)
			w.u32(uint32(len(samples)))
			dataOffPos := w.len()
			w.i32(0)
			for _, s := range samples {
				w.u32(uint32(len(s.Data)))
			}
			w.endBox(trun)
			w.endBox(traf)
			w.endBox(moofStart)

			mdat := w.beginBox("mdat")
			w.patchI32(dataOffPos, int32(w.len()-moofStart))
			for _, s := range samples {
				w.raw(s.Data)
			}
			w.endBox(mdat)
			seg = w.bytes()
		} else {
			seg, err = cmaf.BuildMediaSegment(uint32(c+1), []cmaf.SegmentTrack{
				{
					TrackID:             1,
					Codec:               cmaf.CodecAAC,
					BaseMediaDecodeTime: curDTS,
					Samples:             samples,
				},
			})
			if err != nil {
				t.Fatalf("cmaf.BuildMediaSegment(%d): %v", c+1, err)
			}
		}

		stream.Write(seg)
		curDTS += uint64(framesPerChunk) * uint64(frameDuration)
	}

	return initSeg, stream.Bytes(), allPayloads
}

func TestAudioScheduleAlignerNaturalGOPConservationAndContinuity(t *testing.T) {
	// 48kHz AAC-like stream: 1024 samples/frame (21.333ms), 188 frames/chunk = 4010.67ms per FFmpeg chunk.
	// 3 chunks = 564 frames = 12032ms total.
	initSeg, streamBytes, origPayloads := buildSyntheticAACAudioStream(t, 0, 3, 188, 1024, false)

	schedule := []cmaf.SegmentSpec{
		{StartMS: 0, EndMS: 3840},
		{StartMS: 3840, EndMS: 8120},
		{StartMS: 8120, EndMS: 11960},
	}

	aligner := NewAudioScheduleAligner(bytes.NewReader(streamBytes), schedule, 1)
	gotInit, err := aligner.ReadInit()
	if err != nil {
		t.Fatalf("ReadInit: %v", err)
	}
	if !bytes.Equal(gotInit, initSeg) {
		t.Fatalf("ReadInit mutated init segment: got %d bytes, want %d", len(gotInit), len(initSeg))
	}

	var emitted []StreamFragment
	for {
		frag, err := aligner.NextAlignedFragment()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("NextAlignedFragment[%d]: %v", len(emitted), err)
		}
		emitted = append(emitted, frag)
	}

	if len(emitted) != 3 {
		t.Fatalf("emitted fragment count = %d, want 3", len(emitted))
	}

	var reassembledPayloads []byte
	var reconStream bytes.Buffer
	reconStream.Write(gotInit)

	for i, frag := range emitted {
		if frag.Sequence != uint32(i+1) {
			t.Errorf("frag[%d].Sequence = %d, want %d", i, frag.Sequence, i+1)
		}
		if frag.TrackID != 1 || frag.Timescale != 48000 || !frag.Keyframe {
			t.Errorf("frag[%d] unexpected metadata: track=%d ts=%d keyframe=%v", i, frag.TrackID, frag.Timescale, frag.Keyframe)
		}

		// Inspect raw boxes: styp + moof + mdat and exact trun.data_offset.
		info := inspectFragment(t, frag.Bytes)
		if len(info.topTypes) != 3 || info.topTypes[0] != "styp" || info.topTypes[1] != "moof" || info.topTypes[2] != "mdat" {
			t.Fatalf("frag[%d] top-level boxes = %v, want [styp moof mdat]", i, info.topTypes)
		}
		if info.seq != uint32(i+1) {
			t.Errorf("frag[%d] mfhd seq = %d, want %d", i, info.seq, i+1)
		}
		if len(info.trafs) != 1 || info.trafs[0].tfdtVersion != 1 {
			t.Fatalf("frag[%d] expected 1 traf with tfdt v1, got %+v", i, info.trafs)
		}
		if info.trafs[0].baseDTS != frag.BaseDecodeTime {
			t.Errorf("frag[%d] tfdt = %d, want %d", i, info.trafs[0].baseDTS, frag.BaseDecodeTime)
		}
		if len(info.trafs[0].dataOffsets) != 1 {
			t.Fatalf("frag[%d] expected 1 trun data_offset, got %v", i, info.trafs[0].dataOffsets)
		}
		gotPayloadStart := info.moofStart + int(info.trafs[0].dataOffsets[0])
		wantPayloadStart := info.mdatStart + 8
		if gotPayloadStart != wantPayloadStart {
			t.Errorf("frag[%d] trun.data_offset points to %d, want mdat payload start %d", i, gotPayloadStart, wantPayloadStart)
		}

		reassembledPayloads = append(reassembledPayloads, info.mdatData...)
		reconStream.Write(frag.Bytes)

		// Verify exact monotonic tfdt continuity across boundaries.
		if i > 0 {
			prev := emitted[i-1]
			wantBDT := prev.BaseDecodeTime + prev.DurationUnits
			if frag.BaseDecodeTime != wantBDT {
				t.Errorf("frag[%d].BaseDecodeTime = %d, want prev end %d (gap=%d)",
					i, frag.BaseDecodeTime, wantBDT, int64(frag.BaseDecodeTime)-int64(wantBDT))
			}
		}
	}

	// Verify durations match natural-GOP boundaries within 1 AAC frame (22ms) for slots 0 & 1.
	if emitted[0].DurationUnits != 180*1024 || emitted[0].DurationMS != 3840 {
		t.Errorf("frag[0] duration = %d units (%dms), want 184320 (3840ms)", emitted[0].DurationUnits, emitted[0].DurationMS)
	}
	if emitted[1].DurationUnits != 201*1024 || emitted[1].DurationMS != 4288 {
		t.Errorf("frag[1] duration = %d units (%dms), want 205824 (4288ms)", emitted[1].DurationUnits, emitted[1].DurationMS)
	}
	if emitted[2].DurationUnits != 183*1024 {
		t.Errorf("frag[2] duration = %d units, want 187392 (remaining 183 frames)", emitted[2].DurationUnits)
	}

	// Verify exact byte-for-byte sample conservation across all 3 aligned fragments.
	if !bytes.Equal(reassembledPayloads, origPayloads) {
		t.Fatalf("sample conservation mismatch: got %d payload bytes, want %d", len(reassembledPayloads), len(origPayloads))
	}

	// Verify every emitted fragment re-parses cleanly through StreamSplitter.
	verifySplitter := NewStreamSplitter(&reconStream)
	if _, err := verifySplitter.ReadInit(); err != nil {
		t.Fatalf("StreamSplitter.ReadInit on aligned output: %v", err)
	}
	for i := range emitted {
		parsed, err := verifySplitter.NextFragment()
		if err != nil {
			t.Fatalf("StreamSplitter.NextFragment[%d] on aligned output: %v", i, err)
		}
		if parsed.Sequence != emitted[i].Sequence ||
			parsed.BaseDecodeTime != emitted[i].BaseDecodeTime ||
			parsed.DurationUnits != emitted[i].DurationUnits ||
			!parsed.Keyframe {
			t.Fatalf("StreamSplitter reparsed frag[%d] mismatch: got %+v, want seq=%d bdt=%d dur=%d",
				i, parsed, emitted[i].Sequence, emitted[i].BaseDecodeTime, emitted[i].DurationUnits)
		}
	}
	if _, err := verifySplitter.NextFragment(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF after 3 aligned fragments, got %v", err)
	}
}

func TestAudioScheduleAlignerSeekedStartAndIdempotentAnchor(t *testing.T) {
	// Seeked schedule starting at segment index 2 (startMS = 8120ms, startSequence = 3).
	schedule := []cmaf.SegmentSpec{
		{StartMS: 8120, EndMS: 11960},
		{StartMS: 11960, EndMS: 16200},
	}

	t.Run("anchors_when_ffmpeg_started_at_zero_with_tfhd_default_duration", func(t *testing.T) {
		// FFmpeg ignored -output_ts_offset and emitted tfdt starting at 0, using tfhd default_sample_duration.
		_, streamBytes, origPayloads := buildSyntheticAACAudioStream(t, 0, 2, 188, 1024, true)

		aligner := NewAudioScheduleAligner(bytes.NewReader(streamBytes), schedule, 3)
		if _, err := aligner.ReadInit(); err != nil {
			t.Fatalf("ReadInit: %v", err)
		}

		f1, err := aligner.NextAlignedFragment()
		if err != nil {
			t.Fatalf("NextAlignedFragment[0]: %v", err)
		}
		f2, err := aligner.NextAlignedFragment()
		if err != nil {
			t.Fatalf("NextAlignedFragment[1]: %v", err)
		}
		if _, err := aligner.NextAlignedFragment(); !errors.Is(err, io.EOF) {
			t.Fatalf("expected EOF after 2 seeked fragments, got %v", err)
		}

		wantStartUnits := uint64(cmaf.RescaleInt64(8120, 48000, 1000)) // 389760
		if f1.Sequence != 3 || f1.BaseDecodeTime != wantStartUnits {
			t.Fatalf("frag[0] got seq=%d bdt=%d, want seq=3 bdt=%d", f1.Sequence, f1.BaseDecodeTime, wantStartUnits)
		}
		if f2.Sequence != 4 || f2.BaseDecodeTime != f1.BaseDecodeTime+f1.DurationUnits {
			t.Fatalf("frag[1] got seq=%d bdt=%d, want seq=4 bdt=%d", f2.Sequence, f2.BaseDecodeTime, f1.BaseDecodeTime+f1.DurationUnits)
		}

		// Verify byte-for-byte sample conservation.
		gotPayloads := append(inspectFragment(t, f1.Bytes).mdatData, inspectFragment(t, f2.Bytes).mdatData...)
		if !bytes.Equal(gotPayloads, origPayloads) {
			t.Fatalf("seeked sample conservation mismatch: got %d bytes, want %d", len(gotPayloads), len(origPayloads))
		}
	})

	t.Run("preserves_exact_alignment_when_ffmpeg_honored_output_ts_offset", func(t *testing.T) {
		// FFmpeg already honored -output_ts_offset (~8128ms = 390144 ticks, within 20ms of 8120ms).
		const ffmpegStartUnits uint64 = 390144
		_, streamBytes, origPayloads := buildSyntheticAACAudioStream(t, ffmpegStartUnits, 2, 188, 1024, true)

		aligner := NewAudioScheduleAligner(bytes.NewReader(streamBytes), schedule, 3)
		f1, err := aligner.NextAlignedFragment() // lazy ReadInit
		if err != nil {
			t.Fatalf("NextAlignedFragment[0]: %v", err)
		}
		f2, err := aligner.NextAlignedFragment()
		if err != nil {
			t.Fatalf("NextAlignedFragment[1]: %v", err)
		}

		if f1.Sequence != 3 || f1.BaseDecodeTime != ffmpegStartUnits {
			t.Fatalf("idempotent anchor failed: got seq=%d bdt=%d, want seq=3 bdt=%d", f1.Sequence, f1.BaseDecodeTime, ffmpegStartUnits)
		}
		if f2.Sequence != 4 || f2.BaseDecodeTime != f1.BaseDecodeTime+f1.DurationUnits {
			t.Fatalf("frag[1] continuity failed: got seq=%d bdt=%d, want seq=4 bdt=%d", f2.Sequence, f2.BaseDecodeTime, f1.BaseDecodeTime+f1.DurationUnits)
		}
		gotPayloads := append(inspectFragment(t, f1.Bytes).mdatData, inspectFragment(t, f2.Bytes).mdatData...)
		if !bytes.Equal(gotPayloads, origPayloads) {
			t.Fatalf("idempotent sample conservation mismatch: got %d bytes, want %d", len(gotPayloads), len(origPayloads))
		}
	})

	t.Run("rebases_60ms_drift_to_schedule_anchor", func(t *testing.T) {
		wantStartUnits := uint64(cmaf.RescaleInt64(8120, 48000, 1000)) // 389760
		for _, tc := range []struct {
			name       string
			startUnits uint64
		}{
			// +60ms drift (8180ms = 392640 ticks)
			{"positive_60ms_drift", uint64(cmaf.RescaleInt64(8180, 48000, 1000))},
			// -60ms drift (8060ms = 386880 ticks)
			{"negative_60ms_drift", uint64(cmaf.RescaleInt64(8060, 48000, 1000))},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, streamBytes, origPayloads := buildSyntheticAACAudioStream(t, tc.startUnits, 2, 188, 1024, true)
				aligner := NewAudioScheduleAligner(bytes.NewReader(streamBytes), schedule, 3)

				f1, err := aligner.NextAlignedFragment()
				if err != nil {
					t.Fatalf("NextAlignedFragment[0]: %v", err)
				}
				f2, err := aligner.NextAlignedFragment()
				if err != nil {
					t.Fatalf("NextAlignedFragment[1]: %v", err)
				}
				if f1.Sequence != 3 || f1.BaseDecodeTime != wantStartUnits {
					t.Fatalf("frag[0] got seq=%d bdt=%d, want seq=3 bdt=%d", f1.Sequence, f1.BaseDecodeTime, wantStartUnits)
				}
				if f2.Sequence != 4 || f2.BaseDecodeTime != f1.BaseDecodeTime+f1.DurationUnits {
					t.Fatalf("frag[1] continuity failed: got seq=%d bdt=%d, want %d", f2.Sequence, f2.BaseDecodeTime, f1.BaseDecodeTime+f1.DurationUnits)
				}
				gotPayloads := append(inspectFragment(t, f1.Bytes).mdatData, inspectFragment(t, f2.Bytes).mdatData...)
				if !bytes.Equal(gotPayloads, origPayloads) {
					t.Fatalf("sample conservation mismatch: got %d bytes, want %d", len(gotPayloads), len(origPayloads))
				}
			})
		}
	})
}

func TestAudioScheduleAlignerEmptySchedulePassthroughAndEarlyEOF(t *testing.T) {
	t.Run("empty_schedule_passes_through_unchanged", func(t *testing.T) {
		_, streamBytes, _ := buildSyntheticAACAudioStream(t, 0, 2, 188, 1024, false)
		aligner := NewAudioScheduleAligner(bytes.NewReader(streamBytes), nil, 5)
		f1, err := aligner.NextAlignedFragment()
		if err != nil {
			t.Fatalf("NextAlignedFragment[0]: %v", err)
		}
		f2, err := aligner.NextAlignedFragment()
		if err != nil {
			t.Fatalf("NextAlignedFragment[1]: %v", err)
		}
		if _, err := aligner.NextAlignedFragment(); !errors.Is(err, io.EOF) {
			t.Fatalf("expected EOF, got %v", err)
		}
		if f1.Sequence != 5 || f1.DurationUnits != 188*1024 {
			t.Fatalf("passthrough f1 unexpected: seq=%d dur=%d", f1.Sequence, f1.DurationUnits)
		}
		if f2.Sequence != 6 || f2.DurationUnits != 188*1024 {
			t.Fatalf("passthrough f2 unexpected: seq=%d dur=%d", f2.Sequence, f2.DurationUnits)
		}
	})

	t.Run("early_eof_never_emits_empty_fragment", func(t *testing.T) {
		// Only 1 chunk (~4010ms) for a 3-slot schedule ending at 12000ms.
		_, streamBytes, origPayloads := buildSyntheticAACAudioStream(t, 0, 1, 188, 1024, false)
		schedule := []cmaf.SegmentSpec{
			{StartMS: 0, EndMS: 3840},
			{StartMS: 3840, EndMS: 8120},
			{StartMS: 8120, EndMS: 12000},
		}
		aligner := NewAudioScheduleAligner(bytes.NewReader(streamBytes), schedule, 1)
		var frags []StreamFragment
		var payloads []byte
		for {
			f, err := aligner.NextAlignedFragment()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("NextAlignedFragment: %v", err)
			}
			frags = append(frags, f)
			payloads = append(payloads, inspectFragment(t, f.Bytes).mdatData...)
		}
		// Slot 0 gets 180 frames, slot 1 gets remaining 8 frames and hits EOF, slot 2 returns EOF cleanly.
		if len(frags) != 2 {
			t.Fatalf("expected 2 non-empty fragments on early EOF, got %d", len(frags))
		}
		if !bytes.Equal(payloads, origPayloads) {
			t.Fatalf("early EOF sample conservation mismatch")
		}
	})
}

func TestAudioScheduleAlignerResyncsRealGapsAndAbsorbsSmallJitter(t *testing.T) {
	initSeg, err := cmaf.BuildInitSegment([]cmaf.TrackConfig{{
		TrackID:     1,
		Codec:       cmaf.CodecAAC,
		Timescale:   48000,
		SampleRate:  48000,
		Channels:    2,
		CodecConfig: sampleAACASC(2, 3, 2),
	}})
	if err != nil {
		t.Fatalf("BuildInitSegment: %v", err)
	}

	makeFrag := func(seq uint32, baseDTS uint64, frames int) []byte {
		samples := make([]cmaf.Sample, frames)
		for i := 0; i < frames; i++ {
			samples[i] = cmaf.Sample{Data: []byte{0x21, byte(seq), byte(i)}, Duration: 1024, IsSync: true}
		}
		seg, err := cmaf.BuildMediaSegment(seq, []cmaf.SegmentTrack{{
			TrackID:             1,
			Codec:               cmaf.CodecAAC,
			BaseMediaDecodeTime: baseDTS,
			Samples:             samples,
		}})
		if err != nil {
			t.Fatalf("cmaf.BuildMediaSegment(%d): %v", seq, err)
		}
		return seg
	}

	// 1. Real source audio gap (>20ms): chunk 0 covers [0, 3989.33ms) (187*1024 = 191488 ticks),
	//    then a 500ms gap jumps chunk 1 to 4500ms (216000 ticks), and chunk 2 continues from 8020ms.
	t.Run("resync_on_real_gap_over_20ms", func(t *testing.T) {
		var stream bytes.Buffer
		stream.Write(initSeg)
		stream.Write(makeFrag(1, 0, 187))      // ends at 191488 (3989.33ms)
		stream.Write(makeFrag(2, 216000, 165)) // 4500ms -> ends at 384960 (8020ms)
		stream.Write(makeFrag(3, 384960, 188)) // 8020ms -> ends at 577472 (12030ms)

		schedule := []cmaf.SegmentSpec{
			{StartMS: 0, EndMS: 4000},
			{StartMS: 4000, EndMS: 8000},
			{StartMS: 8000, EndMS: 12000},
		}
		aligner := NewAudioScheduleAligner(bytes.NewReader(stream.Bytes()), schedule, 1)

		f0, err := aligner.NextAlignedFragment()
		if err != nil {
			t.Fatalf("frag 0: %v", err)
		}
		f1, err := aligner.NextAlignedFragment()
		if err != nil {
			t.Fatalf("frag 1: %v", err)
		}
		f2, err := aligner.NextAlignedFragment()
		if err != nil {
			t.Fatalf("frag 2: %v", err)
		}

		if f0.BaseDecodeTime != 0 {
			t.Fatalf("f0 BaseDecodeTime = %d, want 0", f0.BaseDecodeTime)
		}
		// f1 MUST resync to 216000 (4500ms) instead of drifting permanently at 191488 (3989ms).
		if f1.BaseDecodeTime != 216000 {
			t.Fatalf("f1 BaseDecodeTime = %d (%.2fms), want 216000 (4500ms) after 500ms source gap",
				f1.BaseDecodeTime, float64(f1.BaseDecodeTime)*1000/48000)
		}
		if f2.BaseDecodeTime != 384960 {
			t.Fatalf("f2 BaseDecodeTime = %d, want 384960", f2.BaseDecodeTime)
		}
	})

	// 2. Small rounding jitter (<=20ms, e.g. +10ms = +480 ticks) is absorbed smoothly without jumping tfdt.
	t.Run("absorb_jitter_under_20ms", func(t *testing.T) {
		var stream bytes.Buffer
		stream.Write(initSeg)
		stream.Write(makeFrag(1, 0, 188))          // ends at 192512 (4010.67ms)
		stream.Write(makeFrag(2, 192512+480, 188)) // +10ms jitter (<20ms deadband)

		schedule := []cmaf.SegmentSpec{
			{StartMS: 0, EndMS: 4000},
			{StartMS: 4000, EndMS: 8000},
		}
		aligner := NewAudioScheduleAligner(bytes.NewReader(stream.Bytes()), schedule, 1)

		f0, err := aligner.NextAlignedFragment()
		if err != nil {
			t.Fatalf("frag 0: %v", err)
		}
		f1, err := aligner.NextAlignedFragment()
		if err != nil {
			t.Fatalf("frag 1: %v", err)
		}
		if f1.BaseDecodeTime != f0.BaseDecodeTime+f0.DurationUnits {
			t.Fatalf("expected smooth jitter absorption: f1.BaseDecodeTime=%d != f0 end %d",
				f1.BaseDecodeTime, f0.BaseDecodeTime+f0.DurationUnits)
		}
	})
}
