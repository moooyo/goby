package media

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/platform/segcache"
)

func TestRustRemuxEngine_DisabledPoolErrors(t *testing.T) {
	eng := NewRustRemuxEngine(nil)
	if eng.Enabled() {
		t.Fatal("expected nil pool engine to be disabled")
	}
	ctx := context.Background()
	if _, err := eng.BuildIndex(ctx, RustRemuxInput{}, 4000, -1, nil); !errors.Is(err, gpupool.ErrHelperUnavailable) {
		t.Fatalf("BuildIndex err = %v, want ErrHelperUnavailable", err)
	}
	if _, err := eng.BuildInit(ctx, RustRemuxInput{}, 0); !errors.Is(err, gpupool.ErrHelperUnavailable) {
		t.Fatalf("BuildInit err = %v, want ErrHelperUnavailable", err)
	}
	if _, _, err := eng.RemuxSegment(ctx, RustRemuxInput{}, RemuxSegmentRequest{}); !errors.Is(err, gpupool.ErrHelperUnavailable) {
		t.Fatalf("RemuxSegment err = %v, want ErrHelperUnavailable", err)
	}
	if _, _, err := eng.RemuxRawAudio(ctx, RustRemuxInput{}, RemuxRawAudioRequest{}); !errors.Is(err, gpupool.ErrHelperUnavailable) {
		t.Fatalf("RemuxRawAudio err = %v, want ErrHelperUnavailable", err)
	}
	if _, err := eng.ExtractTextSubtitles(ctx, RustRemuxInput{}, 0, "vtt", 0, 0); !errors.Is(err, gpupool.ErrHelperUnavailable) {
		t.Fatalf("ExtractTextSubtitles err = %v, want ErrHelperUnavailable", err)
	}
	if _, err := eng.ExtractPGSWindow(ctx, RustRemuxInput{}, 0, 0, 0); !errors.Is(err, gpupool.ErrHelperUnavailable) {
		t.Fatalf("ExtractPGSWindow err = %v, want ErrHelperUnavailable", err)
	}
}

func TestRemuxIndex_JSONDecodeAndCMAFConversion(t *testing.T) {
	raw := `{
		"container": "mkv",
		"duration_ms": 12000,
		"origin_ms": 0,
		"grid_ms": 4000,
		"video_stream_index": 0,
		"video_track": {
			"stream_index": 0,
			"codec": "hevc",
			"cmaf_muxable": true,
			"timescale": 90000,
			"duration_ticks": 1080000,
			"width": 3840,
			"height": 2160,
			"bit_depth": 10,
			"language": "eng",
			"pixel_aspect": [1, 1],
			"color_info": {
				"colour_primaries": 9,
				"transfer_characteristics": 16,
				"matrix_coefficients": 9,
				"full_range": false
			},
			"sample_entry_type": "dvh1",
			"dv_profile": 8,
			"dv_bl_compat_id": 1,
			"dv_config_box_type": "dvvC",
			"dv_config_b64": "AQAgNRAAAAAAAAAAAAAAAAAAAAAAAAAA",
			"codec_config_b64": "EZA=",
			"default_sample_duration": 3750
		},
		"audio_tracks": [
			{
				"stream_index": 1,
				"codec": "ac3",
				"codec_id": "ac3",
				"cmaf_muxable": true,
				"raw_audio_codec_id": 1,
				"timescale": 48000,
				"sample_rate": 48000,
				"channels": 6,
				"sample_size": 16,
				"language": "eng",
				"is_default": true
			}
		],
		"subtitle_tracks": [
			{
				"stream_index": 2,
				"codec": "subrip",
				"is_text": true,
				"language": "eng"
			}
		],
		"segments": [
			{"index": 0, "start_ms": 0, "end_ms": 4000, "keyframe_time_ms": 0, "start_sample": 0, "end_sample": 96},
			{"index": 1, "start_ms": 4000, "end_ms": 8000, "keyframe_time_ms": 4000, "start_sample": 96, "end_sample": 192}
		]
	}`

	var idx RemuxIndex
	if err := json.Unmarshal([]byte(raw), &idx); err != nil {
		t.Fatalf("unmarshal RemuxIndex: %v", err)
	}
	vcfg := idx.VideoTrackConfig()
	if vcfg == nil || vcfg.Codec != cmaf.CodecHEVC || vcfg.SampleEntryType != "dvh1" || len(vcfg.DVConfig) != 24 {
		t.Fatalf("unexpected VideoTrackConfig: %+v", vcfg)
	}
	if vcfg.ColorInfo == nil || vcfg.ColorInfo.TransferCharacteristics != 16 {
		t.Fatalf("unexpected ColorInfo: %+v", vcfg.ColorInfo)
	}
	audios := idx.AudioTrackMetas()
	if len(audios) != 1 || audios[0].Config.Codec != cmaf.CodecAC3 || !audios[0].CMAFMuxable {
		t.Fatalf("unexpected AudioTrackMetas: %+v", audios)
	}
	segs := idx.SegmentSpecs()
	if len(segs) != 2 || segs[1].StartMS != 4000 || segs[1].EndMS != 8000 {
		t.Fatalf("unexpected SegmentSpecs: %+v", segs)
	}
}

// TestRustRemuxEngine_LiveCPUWorker exercises the real compiled goby-cpu-worker
// binary end-to-end when GOBY_TEST_CPU_WORKER_BIN is set, covering both local
// POSIX FD inputs and loopback HTTP Range proxy (InputModeRangeURL) inputs,
// validating ISO-BMFF ftyp/moov/styp/moof/mdat, GBRA v1 binary parity via
// cmaf.UnmarshalRawAudioSegment, text subtitle extraction, and zero-copy
// memfd ArenaFile segment writes.
func TestRustRemuxEngine_LiveCPUWorker(t *testing.T) {
	workerBin := strings.TrimSpace(os.Getenv("GOBY_TEST_CPU_WORKER_BIN"))
	if workerBin == "" {
		t.Skip("GOBY_TEST_CPU_WORKER_BIN not set")
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available to synthesize test media fixtures")
	}

	tmpDir := t.TempDir()
	srtPath := filepath.Join(tmpDir, "sub.srt")
	if err := os.WriteFile(srtPath, []byte("1\n00:00:00,500 --> 00:00:02,500\nHello Live Worker\n\n2\n00:00:04,000 --> 00:00:05,500\nSecond Line\n"), 0o600); err != nil {
		t.Fatalf("write srt: %v", err)
	}
	mkvPath := filepath.Join(tmpDir, "fixture.mkv")
	mp4Path := filepath.Join(tmpDir, "fixture.mp4")

	// Synthesize 6-second MKV (H.264 24fps 2s GOP + AAC + AC-3 + SRT) and MP4 (H.264 + AAC).
	cmdMKV := exec.Command("ffmpeg",
		"-y",
		"-f", "lavfi", "-i", "testsrc=duration=6:size=320x240:rate=24",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=6:sample_rate=48000",
		"-f", "lavfi", "-i", "sine=frequency=880:duration=6:sample_rate=48000",
		"-i", srtPath,
		"-map", "0:v:0", "-map", "1:a:0", "-map", "2:a:0", "-map", "3:s:0",
		"-c:v", "libx264", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0", "-pix_fmt", "yuv420p",
		"-c:a:0", "aac", "-b:a:0", "128k",
		"-c:a:1", "ac3", "-b:a:1", "192k",
		"-c:s", "srt",
		mkvPath,
	)
	if out, err := cmdMKV.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg mkv failed: %v\n%s", err, string(out))
	}

	cmdMP4 := exec.Command("ffmpeg",
		"-y",
		"-f", "lavfi", "-i", "testsrc=duration=6:size=320x240:rate=24",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=6:sample_rate=48000",
		"-map", "0:v:0", "-map", "1:a:0",
		"-c:v", "libx264", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-b:a", "128k",
		"-movflags", "+faststart",
		mp4Path,
	)
	if out, err := cmdMP4.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg mp4 failed: %v\n%s", err, string(out))
	}

	pool := gpupool.New(gpupool.Config{
		HelperBin:                  workerBin,
		PoolSize:                   1,
		MaxConcurrentJobsPerHelper: 4,
		BackgroundMaxConcurrent:    2,
		EnableSlabIPC:              true,
		StartupTimeout:             10 * time.Second,
		CancelTimeout:              5 * time.Second,
	})
	if err := pool.Start(context.Background()); err != nil {
		t.Fatalf("pool.Start: %v", err)
	}
	defer func() { _ = pool.Close(context.Background()) }()

	eng := NewRustRemuxEngine(pool)
	ctx := context.Background()

	// Serve mp4Path over an HTTP Range server to exercise InputModeRangeURL end-to-end.
	mp4Bytes, err := os.ReadFile(mp4Path)
	if err != nil {
		t.Fatalf("read mp4: %v", err)
	}
	rangeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Accept-Ranges", "bytes")
		http.ServeContent(w, r, "fixture.mp4", time.Time{}, strings.NewReader(string(mp4Bytes)))
	}))
	defer rangeSrv.Close()

	// Verify Range server actually speaks 206.
	probeReq, _ := http.NewRequest(http.MethodGet, rangeSrv.URL, nil)
	probeReq.Header.Set("Range", "bytes=0-7")
	probeResp, err := http.DefaultClient.Do(probeReq)
	if err != nil {
		t.Fatalf("probe range server: %v", err)
	}
	_ = probeResp.Body.Close()
	if probeResp.StatusCode != http.StatusPartialContent {
		t.Fatalf("range server status = %d, want 206", probeResp.StatusCode)
	}

	// --- Case A: Local FD MKV (index + init via Slab + video/audio segments via ArenaFile + GBRA AC-3 + VTT subs) ---
	mkvFile, err := os.Open(mkvPath)
	if err != nil {
		t.Fatalf("open mkv: %v", err)
	}
	defer func() { _ = mkvFile.Close() }()

	idx, err := eng.BuildIndex(ctx, RustRemuxInput{File: mkvFile}, 2000, -1, nil)
	if err != nil {
		t.Fatalf("BuildIndex(mkv fd): %v", err)
	}
	if idx.Container != "mkv" || idx.VideoTrack == nil || len(idx.AudioTracks) != 2 || len(idx.SubtitleTracks) != 1 || len(idx.Segments) < 2 {
		t.Fatalf("unexpected MKV index: %+v", idx)
	}

	// Build video init.mp4 (uses resident memfd Slab!)
	vInit, err := eng.BuildInit(ctx, RustRemuxInput{File: mkvFile}, idx.VideoStreamIndex)
	if err != nil {
		t.Fatalf("BuildInit(video): %v", err)
	}
	assertValidISOBMFFBoxes(t, vInit, []string{"ftyp", "moov"})

	// Build AAC audio init.mp4
	aacIdx := -1
	ac3Idx := -1
	for _, a := range idx.AudioTracks {
		if a.Codec == "aac" {
			aacIdx = a.StreamIndex
		} else if a.Codec == "ac3" {
			ac3Idx = a.StreamIndex
		}
	}
	if aacIdx < 0 || ac3Idx < 0 {
		t.Fatalf("missing aac(%d) or ac3(%d) track", aacIdx, ac3Idx)
	}
	aInit, err := eng.BuildInit(ctx, RustRemuxInput{File: mkvFile}, aacIdx)
	if err != nil {
		t.Fatalf("BuildInit(aac): %v", err)
	}
	assertValidISOBMFFBoxes(t, aInit, []string{"ftyp", "moov"})

	// Remux video segment 0 directly into zero-copy memfd ArenaFile!
	arena, err := segcache.NewArenaFile()
	if err != nil {
		t.Fatalf("NewArenaFile: %v", err)
	}
	defer func() { _ = arena.Release() }()

	seg0 := idx.Segments[0]
	vSegRes, err := eng.RemuxSegmentToArena(ctx, RustRemuxInput{File: mkvFile}, RemuxSegmentRequest{
		StreamIndex:    idx.VideoStreamIndex,
		StartMS:        seg0.StartMS,
		EndMS:          seg0.EndMS,
		SequenceNumber: 1,
	}, arena)
	if err != nil {
		t.Fatalf("RemuxSegmentToArena(video): %v", err)
	}
	if vSegRes.BytesWritten <= 0 || vSegRes.SampleCount <= 0 {
		t.Fatalf("unexpected video segment result: %+v", vSegRes)
	}
	vSegBytes, err := arena.ReadRange(vSegRes.ArenaOffset, vSegRes.BytesWritten)
	if err != nil {
		t.Fatalf("arena.ReadRange(video): %v", err)
	}
	assertValidISOBMFFBoxes(t, vSegBytes, []string{"styp", "moof", "mdat"})

	// Remux AAC audio segment 0 into ArenaFile at a non-zero offset!
	aOffset := (vSegRes.BytesWritten + 4095) &^ 4095
	aSegRes, err := eng.RemuxSegmentToArena(ctx, RustRemuxInput{File: mkvFile}, RemuxSegmentRequest{
		StreamIndex:    aacIdx,
		StartMS:        seg0.StartMS,
		EndMS:          seg0.EndMS,
		SequenceNumber: 1,
		ArenaOffset:    aOffset,
	}, arena)
	if err != nil {
		t.Fatalf("RemuxSegmentToArena(aac): %v", err)
	}
	aSegBytes, err := arena.ReadRange(aSegRes.ArenaOffset, aSegRes.BytesWritten)
	if err != nil {
		t.Fatalf("arena.ReadRange(aac): %v", err)
	}
	assertValidISOBMFFBoxes(t, aSegBytes, []string{"styp", "moof", "mdat"})

	// Remux AC-3 track into GBRA v1 binary envelope via ArenaFile and verify byte-for-byte with Go UnmarshalRawAudioSegment!
	gbraOffset := (aOffset + aSegRes.BytesWritten + 4095) &^ 4095
	gbraRes, err := eng.RemuxRawAudioToArena(ctx, RustRemuxInput{File: mkvFile}, RemuxRawAudioRequest{
		StreamIndex: ac3Idx,
		StartMS:     seg0.StartMS,
		EndMS:       seg0.EndMS,
		ArenaOffset: gbraOffset,
	}, arena)
	if err != nil {
		t.Fatalf("RemuxRawAudioToArena(ac3): %v", err)
	}
	gbraBytes, err := arena.ReadRange(gbraRes.ArenaOffset, gbraRes.BytesWritten)
	if err != nil {
		t.Fatalf("arena.ReadRange(gbra): %v", err)
	}
	parsedGBRA, err := cmaf.UnmarshalRawAudioSegment(gbraBytes)
	if err != nil {
		t.Fatalf("cmaf.UnmarshalRawAudioSegment failed on Rust GBRA output: %v", err)
	}
	if parsedGBRA.Version != cmaf.RawAudioFormatVersion || parsedGBRA.CodecID != cmaf.RawAudioCodecAC3 || len(parsedGBRA.Packets) != gbraRes.PacketCount || len(parsedGBRA.Packets) == 0 {
		t.Fatalf("GBRA parity mismatch: parsed=%+v meta=%+v", parsedGBRA, gbraRes)
	}

	// Extract embedded SRT subtitle as WebVTT via resident Slab!
	subRes, err := eng.ExtractTextSubtitles(ctx, RustRemuxInput{File: mkvFile}, idx.SubtitleTracks[0].StreamIndex, "vtt", 0, 0)
	if err != nil {
		t.Fatalf("ExtractTextSubtitles: %v", err)
	}
	if subRes.Format != "vtt" || subRes.CueCount != 2 || !strings.HasPrefix(string(subRes.Data), "WEBVTT\n\n") || !strings.Contains(string(subRes.Data), "Hello Live Worker") {
		t.Fatalf("unexpected VTT extraction: fmt=%q cues=%d data=%q", subRes.Format, subRes.CueCount, string(subRes.Data))
	}

	// --- Case B: Remote MP4 via HTTP Range URL (InputModeRangeURL) ---
	mp4Idx, err := eng.BuildIndex(ctx, RustRemuxInput{RangeURL: rangeSrv.URL}, 2000, -1, nil)
	if err != nil {
		t.Fatalf("BuildIndex(mp4 range_url): %v", err)
	}
	if mp4Idx.Container != "mp4" || mp4Idx.VideoTrack == nil || len(mp4Idx.Segments) < 2 {
		t.Fatalf("unexpected MP4 range_url index: %+v", mp4Idx)
	}
	mp4Init, err := eng.BuildInit(ctx, RustRemuxInput{RangeURL: rangeSrv.URL}, mp4Idx.VideoStreamIndex)
	if err != nil {
		t.Fatalf("BuildInit(mp4 range_url): %v", err)
	}
	assertValidISOBMFFBoxes(t, mp4Init, []string{"ftyp", "moov"})

	mp4Seg1 := mp4Idx.Segments[1]
	mp4SegBytes, mp4SegRes, err := eng.RemuxSegment(ctx, RustRemuxInput{RangeURL: rangeSrv.URL}, RemuxSegmentRequest{
		StreamIndex:    mp4Idx.VideoStreamIndex,
		StartMS:        mp4Seg1.StartMS,
		EndMS:          mp4Seg1.EndMS,
		SequenceNumber: 2,
	})
	if err != nil {
		t.Fatalf("RemuxSegment(mp4 range_url): %v", err)
	}
	if mp4SegRes.SampleCount <= 0 || int64(len(mp4SegBytes)) != mp4SegRes.BytesWritten {
		t.Fatalf("unexpected mp4 range_url segment result: len=%d meta=%+v", len(mp4SegBytes), mp4SegRes)
	}
	assertValidISOBMFFBoxes(t, mp4SegBytes, []string{"styp", "moof", "mdat"})

	// Verify resident Slab served BuildInit / ExtractTextSubtitles without pipes.
	if stats := pool.Stats(); stats.SlabJobsServed == 0 {
		t.Fatalf("expected SlabJobsServed > 0 for BuildInit/ExtractTextSubtitles, got %+v (port=%s)", stats, strconv.Itoa(len(mp4Bytes)))
	}
}

func assertValidISOBMFFBoxes(t *testing.T, data []byte, wantBoxes []string) {
	t.Helper()
	seen := make(map[string]int)
	if err := cmaftest.WalkMP4Boxes(data, func(box cmaftest.MP4Box) error {
		seen[box.Type]++
		return nil
	}); err != nil {
		t.Fatalf("WalkMP4Boxes failed (len=%d): %v", len(data), err)
	}
	for _, want := range wantBoxes {
		if seen[want] == 0 {
			t.Fatalf("missing ISO-BMFF box %q in output (seen=%v, len=%d)", want, seen, len(data))
		}
	}
}
