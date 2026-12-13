package mediaplane

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
	"github.com/moooyo/goby/internal/platform/storage"
)

func BenchmarkMKVClusterCacheRemuxAndRawWindow(b *testing.B) {
	// Build a realistic high-bitrate MKV cluster (~2 MiB per cluster) to measure
	// cluster-cache read allocations and CPU during Tier 1 remux & Demux-at-Edge.
	mkvBytes, built := buildLargePayloadMultiTrackMKV(b, 4, 512<<10)
	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"movies/4k-remux.mkv": mkvBytes,
	})
	if err != nil {
		b.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memStore.Close() }()

	idx, err := cmaftest.UnmarshalBuiltIndex(built)
	if err != nil {
		b.Fatalf("UnmarshalBuiltIndex: %v", err)
	}
	segs := idx.Segments(4000)
	if len(segs) == 0 {
		b.Fatal("expected >= 1 segment")
	}

	asset := AssetMeta{
		AssetID:       999,
		MediaRevision: 1,
		RelPath:       "movies/4k-remux.mkv",
		FileSize:      int64(len(mkvBytes)),
		Container:     "mkv",
	}
	bc := NewBlockReadAheadCache(0, DefaultBlockCacheMaxBytes)
	defer func() { _ = bc.Close() }()
	ctx := context.Background()
	ra := bc.WrapReaderAt(ctx, asset.AssetID, asset.MediaRevision, asset.FileSize, memStore, asset.RelPath)
	defer func() { _ = ra.Close() }()

	// Warm the cluster cache once before measuring cache-hit steady state.
	if _, err := idx.BuildVideoMediaSegment(ra, 1, segs[0]); err != nil {
		b.Fatalf("warmup BuildVideoMediaSegment: %v", err)
	}
	if _, err := idx.BuildAudioMediaSegment(ra, 0, 1, segs[0]); err != nil {
		b.Fatalf("warmup BuildAudioMediaSegment: %v", err)
	}

	b.Run("Tier1RemuxAudioFromCachedCluster", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := idx.BuildAudioMediaSegment(ra, 0, 1, segs[0]); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("DemuxAtEdgeWriteRawMKVWindow", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := cmaf.WriteMKVRawWindow(ctx, ra, idx, 0, 4000, io.Discard); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func buildLargePayloadMultiTrackMKV(b *testing.B, numClusters, videoFrameBytes int) ([]byte, *cmaftest.BuiltIndex) {
	b.Helper()
	ebmlElem := func(id uint32, payload []byte) []byte {
		return testEBMLElem(id, payload)
	}
	ebmlUint := func(id uint32, v uint64) []byte {
		return testEBMLUint(id, v)
	}
	ebmlFloat64 := func(id uint32, v float64) []byte {
		return testEBMLFloat64(id, v)
	}

	avcc := []byte{
		0x01, 0x64, 0x00, 0x28, 0xFF, 0xE1,
		0x00, 0x04, 0x67, 0x64, 0x00, 0x28,
		0x01, 0x00, 0x02, 0x68, 0xEE,
	}
	infoEl := ebmlElem(0x1549A966, append(
		ebmlUint(0x2AD7B1, 1_000_000),
		ebmlFloat64(0x4489, float64(numClusters*4000))...,
	))
	vTrack := ebmlElem(0xAE, bytes.Join([][]byte{
		ebmlUint(0xD7, 1),
		ebmlUint(0x83, 1),
		ebmlUint(0x23E383, 1_000_000_000),
		ebmlElem(0x86, []byte("V_MPEG4/ISO/AVC")),
		ebmlElem(0x63A2, avcc),
		ebmlElem(0xE0, append(ebmlUint(0xB0, 3840), ebmlUint(0xBA, 2160)...)),
	}, nil))
	aTrack := ebmlElem(0xAE, bytes.Join([][]byte{
		ebmlUint(0xD7, 2),
		ebmlUint(0x83, 2),
		ebmlUint(0x23E383, 21_333_333),
		ebmlElem(0x86, []byte("A_AAC")),
		ebmlElem(0x63A2, []byte{0x11, 0x90}),
		ebmlElem(0xE1, append(ebmlFloat64(0xB5, 48000.0), ebmlUint(0x9F, 2)...)),
	}, nil))
	tracksEl := ebmlElem(0x1654AE6B, append(vTrack, aTrack...))

	vFrame := make([]byte, 4+videoFrameBytes)
	vFrame[0] = byte(videoFrameBytes >> 24)
	vFrame[1] = byte(videoFrameBytes >> 16)
	vFrame[2] = byte(videoFrameBytes >> 8)
	vFrame[3] = byte(videoFrameBytes)
	vFrame[4] = 0x65 // IDR slice
	aFrame := bytes.Repeat([]byte{0x21}, 256)

	var clusters [][]byte
	var cuePoints [][]byte
	var cuePos []uint64
	clusterOff := uint64(len(infoEl) + len(tracksEl))
	for c := 0; c < numClusters; c++ {
		ts := uint64(c * 4000)
		var body []byte
		body = append(body, ebmlUint(0xE7, ts)...)
		for f := 0; f < 4; f++ {
			body = append(body, ebmlElem(0xA3, testMKVBlock(1, int16(f*1000), f == 0, vFrame))...)
			body = append(body, ebmlElem(0xA3, testMKVBlock(2, int16(f*1000), true, aFrame))...)
		}
		cl := ebmlElem(0x1F43B675, body)
		clusters = append(clusters, cl)
		cuePos = append(cuePos, clusterOff)
		cuePosEl := ebmlElem(0xB7, append(ebmlUint(0xF7, 1), ebmlUint(0xF1, clusterOff)...))
		cuePoints = append(cuePoints, ebmlElem(0xBB, append(ebmlUint(0xB3, ts), cuePosEl...)))
		clusterOff += uint64(len(cl))
	}
	cuesEl := ebmlElem(0x1C53BB6B, bytes.Join(cuePoints, nil))

	hdr := ebmlElem(0x1A45DFA3, ebmlElem(0x4282, []byte("matroska")))
	segHdr := []byte{0x18, 0x53, 0x80, 0x67, 0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}
	parts := [][]byte{hdr, segHdr, infoEl, tracksEl}
	parts = append(parts, clusters...)
	parts = append(parts, cuesEl)
	mkvBytes := bytes.Join(parts, nil)
	segDataOff := int64(len(hdr) + len(segHdr))
	cues := make([]cmaftest.MKVCueEntry, numClusters)
	for c := 0; c < numClusters; c++ {
		ts := int64(c * 4000)
		cues[c] = cmaftest.MKVCueEntry{
			CueTime:       ts,
			TimeMS:        ts,
			ClusterOffset: segDataOff + int64(cuePos[c]),
		}
	}
	vCfg := cmaf.TrackConfig{
		TrackID:       1,
		Codec:         cmaf.CodecH264,
		Timescale:     1000,
		Duration:      uint64(numClusters * 4000),
		Language:      "und",
		Width:         3840,
		Height:        2160,
		CodecConfig:   avcc,
		NALLengthSize: 4,
	}
	built := &cmaftest.BuiltIndex{
		Container:     "mkv",
		DurationMS:    int64(numClusters * 4000),
		VideoTrack:    &vCfg,
		VideoTrackIdx: 0,
		AudioTracks: []cmaf.MultiAudioTrack{
			{
				ContainerTrackIndex: 1,
				TrackNumber:         2,
				CodecID:             "A_AAC",
				CMAFMuxable:         true,
				Config: cmaf.TrackConfig{
					TrackID:     2,
					Codec:       cmaf.CodecAAC,
					Timescale:   48000,
					SampleRate:  48000,
					Channels:    2,
					SampleSize:  16,
					Language:    "und",
					CodecConfig: []byte{0x11, 0x90},
				},
			},
		},
		Keyframes: cmaftest.BuildMKVKeyframes(1000, 1_000_000, cues),
		MKV: &cmaftest.MKVIndexData{
			FileSize:       int64(len(mkvBytes)),
			SegDataOffset:  segDataOff,
			SegEndOffset:   int64(len(mkvBytes)),
			TimestampScale: 1_000_000,
			Video:          &cmaftest.MKVTrackInfo{TrackNumber: 1, DefaultDurNs: 1_000_000_000},
			Audios:         []*cmaftest.MKVTrackInfo{{TrackNumber: 2, DefaultDurNs: 21_333_333}},
			RawHeader:      cmaftest.BuildMKVRawHeader(hdr, infoEl, tracksEl),
			Cues:           cues,
		},
	}
	return mkvBytes, built
}
