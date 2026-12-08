//go:build linux

package transcode_test

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/hlsruntime"
	"github.com/moooyo/goby/internal/transcode"
)

func topLevelBoxTypes(t *testing.T, data []byte) []string {
	t.Helper()
	var types []string
	pos := 0
	for pos+8 <= len(data) {
		size := int64(binary.BigEndian.Uint32(data[pos : pos+4]))
		typ := string(data[pos+4 : pos+8])
		hdrLen := int64(8)
		if size == 1 {
			if pos+16 > len(data) {
				t.Fatalf("truncated extended box header at offset %d", pos)
			}
			size = int64(binary.BigEndian.Uint64(data[pos+8 : pos+16]))
			hdrLen = 16
		}
		if size < hdrLen || int64(pos)+size > int64(len(data)) {
			t.Fatalf("invalid box %q size %d at offset %d (total %d)", typ, size, pos, len(data))
		}
		types = append(types, typ)
		pos += int(size)
	}
	if pos != len(data) {
		t.Fatalf("trailing %d bytes after top-level boxes", len(data)-pos)
	}
	return types
}

func TestStartPipeFMP4RealFFmpegZeroDisk(t *testing.T) {
	ffmpeg := os.Getenv("GOBY_FFMPEG")
	if ffmpeg == "" {
		t.Skip("GOBY_FFMPEG is required for real Linux pipe fMP4 verification")
	}

	t.Run("synthetic_av_to_live_ring_and_playlist", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		ring := hlsruntime.NewLiveSegmentRing(hlsruntime.LiveSegmentRingOptions{
			MaxSegments: 16,
			MaxBytes:    32 << 20,
		})

		spec := transcode.PipeFMP4Spec{
			Inputs: []transcode.PipeFMP4Input{
				{Format: "lavfi", Source: "testsrc2=size=320x180:rate=24:duration=6"},
				{Format: "lavfi", Source: "sine=frequency=440:sample_rate=48000:duration=6"},
			},
			VideoInputIndex:  0,
			VideoStreamIndex: 0,
			AudioInputIndex:  1,
			AudioStreamIndex: 0,
			VideoCodec:       "h264",
			VideoPreset:      "ultrafast",
			VideoBitrate:     400_000,
			FrameRate:        24,
			AudioCodec:       "aac",
			AudioBitrate:     96_000,
			AudioChannels:    2,
			AudioSampleRate:  48000,
			SegmentSeconds:   2,
			Threads:          2,
		}

		sess, err := transcode.StartPipeFMP4(ctx, ffmpeg, spec, ring)
		if err != nil {
			t.Fatalf("StartPipeFMP4: %v", err)
		}
		defer sess.Close()

		initData, err := ring.WaitInit(ctx)
		if err != nil {
			t.Fatalf("WaitInit: %v (stderr=%q)", err, sess.Stderr())
		}
		initBoxes := topLevelBoxTypes(t, initData)
		hasFTYP, hasMoov := false, false
		for _, typ := range initBoxes {
			if typ == "ftyp" {
				hasFTYP = true
			}
			if typ == "moov" {
				hasMoov = true
			}
		}
		if !hasFTYP || !hasMoov {
			t.Fatalf("init.mp4 missing ftyp/moov boxes: %v", initBoxes)
		}

		var segments []hlsruntime.LiveSegment
		for seq := uint64(0); ; seq++ {
			seg, err := ring.WaitSegment(ctx, seq)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("WaitSegment(%d): %v (stderr=%q)", seq, err, sess.Stderr())
			}
			segBoxes := topLevelBoxTypes(t, seg.Data)
			hasMoof, hasMdat := false, false
			for _, typ := range segBoxes {
				if typ == "moof" {
					hasMoof = true
				}
				if typ == "mdat" {
					hasMdat = true
				}
			}
			if !hasMoof || !hasMdat {
				t.Fatalf("segment %d missing moof/mdat boxes: %v", seq, segBoxes)
			}
			if seg.Timescale == 0 || seg.DurationSeconds <= 0 {
				t.Fatalf("segment %d invalid timing: %+v", seq, seg)
			}
			if !seg.Keyframe {
				t.Errorf("segment %d expected Keyframe=true for keyframe-aligned fMP4", seq)
			}
			segments = append(segments, seg)
		}

		if err := sess.Wait(); err != nil {
			t.Fatalf("sess.Wait: %v (stderr=%q)", err, sess.Stderr())
		}
		if len(segments) < 2 {
			t.Fatalf("expected multiple fMP4 fragments from 6s/2s stream, got %d", len(segments))
		}

		playlist := ring.RenderMediaPlaylist("init.mp4", func(seq uint64) string {
			return fmt.Sprintf("segment-%06d.m4s", seq)
		})
		for _, want := range []string{
			"#EXTM3U\n",
			"#EXT-X-VERSION:7\n",
			"#EXT-X-TARGETDURATION:",
			"#EXT-X-MEDIA-SEQUENCE:0\n",
			"#EXT-X-MAP:URI=\"init.mp4\"\n",
			"#EXTINF:",
			"segment-000000.m4s\n",
			"segment-000001.m4s\n",
			"#EXT-X-ENDLIST\n",
		} {
			if !strings.Contains(playlist, want) {
				t.Errorf("rendered playlist missing %q:\n%s", want, playlist)
			}
		}
	})

	t.Run("clean_cancellation_reaps_ffmpeg", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		ring := hlsruntime.NewLiveSegmentRing(hlsruntime.LiveSegmentRingOptions{
			MaxSegments: 8,
			MaxBytes:    16 << 20,
		})

		spec := transcode.PipeFMP4Spec{
			Inputs: []transcode.PipeFMP4Input{
				{Format: "lavfi", Source: "testsrc2=size=320x180:rate=24:duration=120"},
				{Format: "lavfi", Source: "sine=frequency=440:sample_rate=48000:duration=120"},
			},
			VideoInputIndex:  0,
			VideoStreamIndex: 0,
			AudioInputIndex:  1,
			AudioStreamIndex: 0,
			VideoCodec:       "h264",
			VideoPreset:      "ultrafast",
			VideoBitrate:     400_000,
			FrameRate:        24,
			AudioCodec:       "aac",
			AudioBitrate:     96_000,
			AudioChannels:    2,
			AudioSampleRate:  48000,
			SegmentSeconds:   2,
			Threads:          2,
		}

		sess, err := transcode.StartPipeFMP4(ctx, ffmpeg, spec, ring)
		if err != nil {
			t.Fatalf("StartPipeFMP4: %v", err)
		}

		if _, err := ring.WaitInit(ctx); err != nil {
			_ = sess.Close()
			t.Fatalf("WaitInit: %v", err)
		}
		if _, err := ring.WaitSegment(ctx, 0); err != nil {
			_ = sess.Close()
			t.Fatalf("WaitSegment(0): %v", err)
		}

		closeStart := time.Now()
		if err := sess.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if time.Since(closeStart) > 5*time.Second {
			t.Fatalf("Close took too long to terminate and reap FFmpeg: %v", time.Since(closeStart))
		}

		snap := ring.Snapshot()
		if !snap.Ended || !errors.Is(snap.Err, context.Canceled) {
			t.Fatalf("expected ended ring with context.Canceled after Close, got %+v", snap)
		}
		if pl := ring.RenderMediaPlaylist("init.mp4", nil); strings.Contains(pl, "#EXT-X-ENDLIST") {
			t.Errorf("cancelled playlist must not contain #EXT-X-ENDLIST:\n%s", pl)
		}
	})
}
