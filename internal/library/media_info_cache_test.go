package library

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/moooyo/goby/internal/media"
)

func TestDecodeMediaInfoCachedClonesAndIsolatesMutations(t *testing.T) {
	original := media.Info{
		ProbeVersion:     media.CurrentProbeVersion,
		FileChangeTimeNs: 123456789,
		Container:        "matroska,webm",
		DurationTicks:    3600 * media.TicksPerSecond,
		Bitrate:          8_000_000,
		Size:             1_000_000_000,
		Streams: []media.Stream{
			{
				Index:     0,
				Codec:     "hevc",
				CodecType: "video",
				Width:     3840,
				Height:    2160,
				DolbyVision: &media.DolbyVisionMetadata{
					Profile:    8,
					Level:      6,
					RPUPresent: true,
					BLPresent:  true,
				},
			},
			{
				Index:       1,
				Codec:       "aac",
				CodecType:   "audio",
				Channels:    6,
				AudioTiming: &media.AudioTiming{Exact: true, SampleCount: 48000},
			},
		},
		Chapters: []media.Chapter{{StartTicks: 0, EndTicks: 1000, Title: "Intro"}},
		EmbeddedMusic: &media.MusicMetadata{
			Version:     1,
			Artists:     []string{"Artist A"},
			ProviderIDs: map[string]string{"mb": "123"},
		},
		VideoSeekIndexes: []media.VideoSeekIndex{
			{
				Version: media.VideoSeekIndexVersion,
				Entries: []media.VideoSeekPoint{
					{PTS: 0, Audio: []media.VideoCopySeekAudio{{StreamIndex: 1, PTS: 0}}},
				},
			},
		},
	}
	raw, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	var cache mediaInfoDecodeCache
	first, err := cache.decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	// Mutate every nested slice/pointer/map in the first returned value.
	first.Container = "mutated"
	first.Streams[0].Codec = "mutated"
	first.Streams[0].DolbyVision.Profile = 99
	first.Streams[1].AudioTiming.SampleCount = 1
	first.Chapters[0].Title = "Mutated"
	first.EmbeddedMusic.Artists[0] = "Mutated"
	first.EmbeddedMusic.ProviderIDs["mb"] = "999"
	first.VideoSeekIndexes[0].Entries[0].PTS = 999
	first.VideoSeekIndexes[0].Entries[0].Audio[0].PTS = 999

	second, err := cache.decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	if second.Container != "matroska,webm" ||
		second.Streams[0].Codec != "hevc" ||
		second.Streams[0].DolbyVision.Profile != 8 ||
		second.Streams[1].AudioTiming.SampleCount != 48000 ||
		second.Chapters[0].Title != "Intro" ||
		second.EmbeddedMusic.Artists[0] != "Artist A" ||
		second.EmbeddedMusic.ProviderIDs["mb"] != "123" ||
		second.VideoSeekIndexes[0].Entries[0].PTS != 0 ||
		second.VideoSeekIndexes[0].Entries[0].Audio[0].PTS != 0 {
		t.Fatalf("cache returned aliased/mutated media.Info: %+v", second)
	}

	// Nil cache and nil Store fall back cleanly without global mutable state.
	var nilStore *Store
	third, err := nilStore.decodeMediaInfo(raw)
	if err != nil || third == nil || third.Container != "matroska,webm" {
		t.Fatalf("nil Store decodeMediaInfo = (%+v, %v)", third, err)
	}
}

func TestDecodeMediaInfoCachedNullAndEviction(t *testing.T) {
	var cache mediaInfoDecodeCache
	if got, err := cache.decode(nil); err != nil || got != nil {
		t.Fatalf("nil raw = (%v, %v), want (nil, nil)", got, err)
	}
	if got, err := cache.decode([]byte("null")); err != nil || got != nil {
		t.Fatalf("null raw = (%v, %v), want (nil, nil)", got, err)
	}
	for i := 0; i < mediaInfoDecodeCacheLimit+32; i++ {
		raw := []byte(fmt.Sprintf(`{"ProbeVersion":1,"Container":"mp4","Size":%d}`, i+1))
		got, err := cache.decode(raw)
		if err != nil || got == nil || got.Size != int64(i+1) {
			t.Fatalf("entry %d = (%+v, %v)", i, got, err)
		}
	}
	if size := cache.len(); size > mediaInfoDecodeCacheLimit {
		t.Fatalf("cache size %d exceeded limit %d", size, mediaInfoDecodeCacheLimit)
	}
	cache.clear()
	if size := cache.len(); size != 0 {
		t.Fatalf("cleared cache still has %d entries", size)
	}
}

func BenchmarkDecodeMediaInfoCached(b *testing.B) {
	sample := media.Info{
		ProbeVersion:     media.CurrentProbeVersion,
		FileChangeTimeNs: 123456789,
		Container:        "mov,mp4,m4a,3gp,3g2,mj2",
		DurationTicks:    7200 * media.TicksPerSecond,
		Bitrate:          20_000_000,
		Size:             18_000_000_000,
		Streams: []media.Stream{
			{Index: 0, Codec: "h264", CodecType: "video", Width: 1920, Height: 1080, Bitrate: 19_000_000, Profile: "High", Level: 41, PixelFormat: "yuv420p"},
			{Index: 1, Codec: "aac", CodecType: "audio", Language: "eng", Channels: 6, SampleRate: 48000, Bitrate: 384000},
			{Index: 2, Codec: "subrip", CodecType: "subtitle", Language: "eng"},
		},
		Chapters: []media.Chapter{
			{StartTicks: 0, EndTicks: 600_000_000, Title: "Chapter 1"},
			{StartTicks: 600_000_000, EndTicks: 1_200_000_000, Title: "Chapter 2"},
		},
	}
	raw, err := json.Marshal(sample)
	if err != nil {
		b.Fatal(err)
	}
	b.Run("cached", func(b *testing.B) {
		var cache mediaInfoDecodeCache
		for i := 0; i < b.N; i++ {
			info, err := cache.decode(raw)
			if err != nil || info == nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("uncached_json", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			info := &media.Info{}
			if err := json.Unmarshal(raw, info); err != nil {
				b.Fatal(err)
			}
		}
	})
}
