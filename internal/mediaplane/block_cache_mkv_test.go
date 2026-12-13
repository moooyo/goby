package mediaplane

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/storage"
)

type countingOpenRangeBackend struct {
	storage.Backend
	openRangeCalls atomic.Int64
	openRangeHook  func(ctx context.Context, offset, length int64) error
}

func (c *countingOpenRangeBackend) OpenRange(ctx context.Context, relPath string, offset, length int64) (io.ReadCloser, error) {
	c.openRangeCalls.Add(1)
	if c.openRangeHook != nil {
		if err := c.openRangeHook(ctx, offset, length); err != nil {
			return nil, err
		}
	}
	return c.Backend.OpenRange(ctx, relPath, offset, length)
}

func testEBMLID(id uint32) []byte {
	switch {
	case id <= 0xFF:
		return []byte{byte(id)}
	case id <= 0xFFFF:
		return []byte{byte(id >> 8), byte(id)}
	case id <= 0xFFFFFF:
		return []byte{byte(id >> 16), byte(id >> 8), byte(id)}
	default:
		return []byte{byte(id >> 24), byte(id >> 16), byte(id >> 8), byte(id)}
	}
}

func testEBMLSize(sz uint64) []byte {
	for n := uint(1); n <= 8; n++ {
		if sz <= (uint64(1)<<(7*n))-2 {
			var tmp [8]byte
			v := sz
			for i := int(n) - 1; i >= 0; i-- {
				tmp[i] = byte(v & 0xFF)
				v >>= 8
			}
			tmp[0] |= byte(0x80) >> (n - 1)
			return append([]byte(nil), tmp[:n]...)
		}
	}
	return []byte{0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}
}

func testEBMLElem(id uint32, payload []byte) []byte {
	out := testEBMLID(id)
	out = append(out, testEBMLSize(uint64(len(payload)))...)
	return append(out, payload...)
}

func testEBMLUint(id uint32, v uint64) []byte {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], v)
	i := 0
	for i < 7 && buf[i] == 0 {
		i++
	}
	return testEBMLElem(id, buf[i:])
}

func testEBMLFloat64(id uint32, v float64) []byte {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64FromFloat64(v))
	return testEBMLElem(id, buf[:])
}

func uint64FromFloat64(v float64) uint64 {
	// Minimal IEEE 754 float64 helper avoiding extra math import.
	var b bytes.Buffer
	_ = binary.Write(&b, binary.BigEndian, v)
	return binary.BigEndian.Uint64(b.Bytes())
}

func testMKVBlock(trackNum uint64, relTS int16, keyframe bool, payload []byte) []byte {
	out := testEBMLSize(trackNum)
	out = binary.BigEndian.AppendUint16(out, uint16(relTS))
	var flags byte
	if keyframe {
		flags = 0x80
	}
	out = append(out, flags)
	return append(out, payload...)
}

func buildTestMultiTrackMKVFixture(t *testing.T, numClusters int) ([]byte, *cmaftest.BuiltIndex) {
	t.Helper()
	// Minimal valid H.264 avcC (4-byte NAL length prefix).
	avcc := []byte{
		0x01, 0x64, 0x00, 0x28, 0xFF, 0xE1, 0x00, 0x04,
		0x67, 0x64, 0x00, 0x28, 0x01, 0x00, 0x04, 0x68, 0xEE, 0x3C, 0x80,
	}
	// AAC-LC 48kHz stereo AudioSpecificConfig.
	aacASC := []byte{0x11, 0x90}
	assHdr := []byte("[Script Info]\nScriptType: v4.00+\n\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n")

	makeIDR := func(tag byte) []byte {
		nal := []byte{0x65, tag, 0xAA, 0xBB, 0xCC}
		return append(binary.BigEndian.AppendUint32(nil, uint32(len(nal))), nal...)
	}
	makeNonIDR := func(tag byte) []byte {
		nal := []byte{0x41, tag, 0x11, 0x22}
		return append(binary.BigEndian.AppendUint32(nil, uint32(len(nal))), nal...)
	}

	info := testEBMLElem(0x1549A966, append(
		testEBMLUint(0x2AD7B1, 1_000_000),
		testEBMLFloat64(0x4489, float64(numClusters*4000))...,
	))

	// Track 0: H.264 video (TrackNumber=1)
	vTr := testEBMLElem(0xAE, bytes.Join([][]byte{
		testEBMLUint(0xD7, 1),
		testEBMLUint(0x83, 1),
		testEBMLUint(0x23E383, 1_000_000_000),
		testEBMLElem(0x86, []byte("V_MPEG4/ISO/AVC")),
		testEBMLElem(0x63A2, avcc),
		testEBMLElem(0xE0, append(testEBMLUint(0xB0, 1920), testEBMLUint(0xBA, 1080)...)),
	}, nil))
	// Track 1: AAC audio (TrackNumber=2, CMAF-muxable)
	aTr := testEBMLElem(0xAE, bytes.Join([][]byte{
		testEBMLUint(0xD7, 2),
		testEBMLUint(0x83, 2),
		testEBMLElem(0x536E, []byte("English AAC")),
		testEBMLElem(0x22B59C, []byte("eng")),
		testEBMLElem(0x86, []byte("A_AAC")),
		testEBMLElem(0x63A2, aacASC),
		testEBMLElem(0xE1, append(testEBMLFloat64(0xB5, 48000), testEBMLUint(0x9F, 2)...)),
	}, nil))
	// Track 2: TrueHD audio (TrackNumber=3, transcode-only)
	thdTr := testEBMLElem(0xAE, bytes.Join([][]byte{
		testEBMLUint(0xD7, 3),
		testEBMLUint(0x83, 2),
		testEBMLElem(0x536E, []byte("English TrueHD")),
		testEBMLElem(0x22B59C, []byte("eng")),
		testEBMLElem(0x86, []byte("A_TRUEHD")),
		testEBMLElem(0xE1, append(testEBMLFloat64(0xB5, 48000), testEBMLUint(0x9F, 8)...)),
	}, nil))
	// Track 3: UTF-8 SRT subtitle (TrackNumber=4)
	srtTr := testEBMLElem(0xAE, bytes.Join([][]byte{
		testEBMLUint(0xD7, 4),
		testEBMLUint(0x83, 17),
		testEBMLElem(0x22B59C, []byte("eng")),
		testEBMLElem(0x86, []byte("S_TEXT/UTF8")),
	}, nil))
	// Track 4: ASS subtitle (TrackNumber=5)
	assTr := testEBMLElem(0xAE, bytes.Join([][]byte{
		testEBMLUint(0xD7, 5),
		testEBMLUint(0x83, 17),
		testEBMLElem(0x22B59C, []byte("zho")),
		testEBMLElem(0x86, []byte("S_TEXT/ASS")),
		testEBMLElem(0x63A2, assHdr),
	}, nil))
	// Track 5: PGS bitmap subtitle (TrackNumber=6)
	pgsTr := testEBMLElem(0xAE, bytes.Join([][]byte{
		testEBMLUint(0xD7, 6),
		testEBMLUint(0x83, 17),
		testEBMLElem(0x22B59C, []byte("eng")),
		testEBMLElem(0x86, []byte("S_HDMV/PGS")),
	}, nil))

	tracks := testEBMLElem(0x1654AE6B, bytes.Join([][]byte{vTr, aTr, thdTr, srtTr, assTr, pgsTr}, nil))

	var (
		clusters [][]byte
		cuePts   [][]byte
		cuePos   []uint64
	)
	curPos := uint64(len(info) + len(tracks))
	for c := 0; c < numClusters; c++ {
		ts := uint64(c * 4000)
		var body []byte
		body = append(body, testEBMLUint(0xE7, ts)...)
		for f := 0; f < 4; f++ {
			rel := int16(f * 1000)
			var vf []byte
			if f == 0 {
				vf = makeIDR(byte(c*10 + f))
			} else {
				vf = makeNonIDR(byte(c*10 + f))
			}
			body = append(body, testEBMLElem(0xA3, testMKVBlock(1, rel, f == 0, vf))...)
			body = append(body, testEBMLElem(0xA3, testMKVBlock(2, rel, true, []byte{0x21, byte(c), byte(f)}))...)
			body = append(body, testEBMLElem(0xA3, testMKVBlock(3, rel, true, []byte{0xF8, 0x72, 0x6F, 0xBA, byte(c), byte(f)}))...)
		}
		srtBG := testEBMLElem(0xA0, append(
			testEBMLElem(0xA1, testMKVBlock(4, 500, false, []byte("MKV cue line"))),
			testEBMLUint(0x9B, 2000)...,
		))
		assBG := testEBMLElem(0xA0, append(
			testEBMLElem(0xA1, testMKVBlock(5, 600, false, []byte(`0,0,Default,,0,0,0,,{\i1}Hello{\i0} ASS`))),
			testEBMLUint(0x9B, 1800)...,
		))
		body = append(body, srtBG...)
		body = append(body, assBG...)

		cl := testEBMLElem(0x1F43B675, body)
		clusters = append(clusters, cl)
		cuePos = append(cuePos, curPos)
		tp := testEBMLElem(0xB7, append(testEBMLUint(0xF7, 1), testEBMLUint(0xF1, curPos)...))
		cuePts = append(cuePts, testEBMLElem(0xBB, append(testEBMLUint(0xB3, ts), tp...)))
		curPos += uint64(len(cl))
	}

	cues := testEBMLElem(0x1C53BB6B, bytes.Join(cuePts, nil))
	ebmlHdr := testEBMLElem(0x1A45DFA3, testEBMLElem(0x4282, []byte("matroska")))
	segBody := bytes.Join(append(append([][]byte{info, tracks}, clusters...), cues), nil)
	segElem := testEBMLElem(0x18538067, segBody)
	mkvBytes := append(ebmlHdr, segElem...)
	segDataOff := int64(len(mkvBytes) - len(segBody))

	cueEntries := make([]cmaftest.MKVCueEntry, numClusters)
	for c := 0; c < numClusters; c++ {
		ts := int64(c * 4000)
		cueEntries[c] = cmaftest.MKVCueEntry{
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
		Width:         1920,
		Height:        1080,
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
				Title:               "English AAC",
				CMAFMuxable:         true,
				Config: cmaf.TrackConfig{
					TrackID:     2,
					Codec:       cmaf.CodecAAC,
					Timescale:   48000,
					SampleRate:  48000,
					Channels:    2,
					SampleSize:  16,
					Language:    "eng",
					CodecConfig: aacASC,
				},
			},
			{
				ContainerTrackIndex: 2,
				TrackNumber:         3,
				CodecID:             "A_TRUEHD",
				Title:               "English TrueHD",
				CMAFMuxable:         false,
				Config: cmaf.TrackConfig{
					TrackID:    3,
					Codec:      cmaf.CodecTrueHD,
					Timescale:  48000,
					SampleRate: 48000,
					Channels:   8,
					SampleSize: 16,
					Language:   "eng",
				},
			},
		},
		SubtitleTracks: []cmaf.SubtitleTrack{
			{ContainerTrackIndex: 3, TrackNumber: 4, CodecID: "S_TEXT/UTF8", Language: "eng"},
			{ContainerTrackIndex: 4, TrackNumber: 5, CodecID: "S_TEXT/ASS", Language: "zho", CodecPrivate: assHdr},
			{ContainerTrackIndex: 5, TrackNumber: 6, CodecID: "S_HDMV/PGS", Language: "eng"},
		},
		Keyframes: cmaftest.BuildMKVKeyframes(1000, 1_000_000, cueEntries),
		MKV: &cmaftest.MKVIndexData{
			FileSize:       int64(len(mkvBytes)),
			SegDataOffset:  segDataOff,
			SegEndOffset:   int64(len(mkvBytes)),
			TimestampScale: 1_000_000,
			Video:          &cmaftest.MKVTrackInfo{TrackNumber: 1, DefaultDurNs: 1_000_000_000},
			Audios: []*cmaftest.MKVTrackInfo{
				{TrackNumber: 2},
				{TrackNumber: 3},
			},
			RawHeader: cmaftest.BuildMKVRawHeader(ebmlHdr, info, tracks),
			Cues:      cueEntries,
		},
	}
	cmaftest.RegisterFixture(mkvBytes, built)
	return mkvBytes, built
}

func buildTestMultiTrackMKV(t *testing.T, numClusters int) []byte {
	data, _ := buildTestMultiTrackMKVFixture(t, numClusters)
	return data
}

func TestMKVClusterLRUCacheDeduplicatesVideoAudioAndSubtitleReads(t *testing.T) {
	// Single-cluster MKV with video (H.264), AAC, TrueHD, and SRT/ASS subtitles.
	mkvBytes, origIdx := buildTestMultiTrackMKVFixture(t, 1)

	idxBlobBytes, err := cmaftest.MarshalMultiAudioIndex(origIdx, 1000, cmaftest.IndexEncodeOptions{IncludePrebuiltInits: true})
	if err != nil {
		t.Fatalf("MarshalMultiAudioIndex: %v", err)
	}

	memBlobs := blob.NewMemoryStore()
	idxBlobKey, _, err := memBlobs.Put(context.Background(), bytes.NewReader(idxBlobBytes))
	if err != nil {
		t.Fatalf("blobs.Put: %v", err)
	}

	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{"movies/single.mkv": mkvBytes})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memStore.Close() }()
	counting := &countingOpenRangeBackend{Backend: memStore}

	svc, err := NewService(Config{
		Signer:             newTestSigner(t),
		Blobs:              memBlobs,
		BlockCacheMaxBytes: 8 << 20,
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				701: {
					AssetID:       701,
					LibraryID:     1,
					RelPath:       "movies/single.mkv",
					FileSize:      int64(len(mkvBytes)),
					Container:     "mkv",
					DurationMS:    4000,
					MediaRevision: 1,
					IndexBlobKey:  idxBlobKey,
					IndexVersion:  int16(cmaf.IndexFormatVersion),
					Video:         &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1920, Height: 1080},
					AudioTracks: []TrackMeta{
						{Index: 1, Codec: "aac", Language: "eng", Channels: 2, IsDefault: true},
						{Index: 2, Codec: "truehd", Language: "eng", Channels: 8},
					},
					Subtitles: []SubtitleMeta{
						{Index: 3, Codec: "srt", Language: "eng"},
						{Index: 4, Codec: "ass", Language: "zho"},
					},
				},
			},
			backend: counting,
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// 1. Tier 1 Remux master playlist exposes ONLY CMAF-muxable AAC (audio-1), NOT TrueHD (audio-2).
	rec := httptest.NewRecorder()
	if err := svc.ServeRemuxMaster(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), 701, ""); err != nil {
		t.Fatalf("ServeRemuxMaster: %v", err)
	}
	masterBody := rec.Body.String()
	if !strings.Contains(masterBody, "audio-1/main.m3u8") || strings.Contains(masterBody, "audio-2/main.m3u8") {
		t.Fatalf("Tier 1 Remux master must expose only CMAF-muxable tracks, got:\n%s", masterBody)
	}

	// 2. Serve Tier 1 video seg 0 -> reads cluster via OpenRange ONCE.
	rec = httptest.NewRecorder()
	if err := svc.ServeRemuxSegment(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), 701, "video", 0); err != nil {
		t.Fatalf("ServeRemuxSegment(video, 0): %v", err)
	}
	if calls := counting.openRangeCalls.Load(); calls != 1 {
		t.Fatalf("expected 1 OpenRange call after video seg 0, got %d", calls)
	}

	// 3. Serve Tier 1 audio seg 0 from the SAME cluster -> 0 additional OpenRange calls!
	rec = httptest.NewRecorder()
	if err := svc.ServeRemuxSegment(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), 701, "audio-1", 0); err != nil {
		t.Fatalf("ServeRemuxSegment(audio-1, 0): %v", err)
	}
	if calls := counting.openRangeCalls.Load(); calls != 1 {
		t.Fatalf("expected OpenRange call count to remain 1 after audio seg 0 (LRU cache hit), got %d", calls)
	}

	// 4. On-the-fly MKV text subtitle extraction from the SAME cluster -> still 1 total OpenRange call!
	rec = httptest.NewRecorder()
	if err := svc.ServeEmbeddedSubtitle(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), 701, 3, "vtt"); err != nil {
		t.Fatalf("ServeEmbeddedSubtitle(vtt): %v", err)
	}
	if !strings.Contains(rec.Body.String(), "WEBVTT") || !strings.Contains(rec.Body.String(), "MKV cue line") {
		t.Fatalf("unexpected WebVTT subtitle body:\n%s", rec.Body.String())
	}
	if calls := counting.openRangeCalls.Load(); calls != 1 {
		t.Fatalf("expected OpenRange call count to remain 1 after subtitle extraction, got %d", calls)
	}

	// 5. ASS subtitle extraction preserves [Script Info] and Dialogue line.
	rec = httptest.NewRecorder()
	if err := svc.ServeEmbeddedSubtitle(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), 701, 4, "ass"); err != nil {
		t.Fatalf("ServeEmbeddedSubtitle(ass): %v", err)
	}
	if !strings.Contains(rec.Body.String(), "[Script Info]") || !strings.Contains(rec.Body.String(), `Dialogue: 0,0:00:00.60,0:00:02.40,Default,,0,0,0,,{\i1}Hello{\i0} ASS`) {
		t.Fatalf("unexpected ASS subtitle body:\n%s", rec.Body.String())
	}

	// 6. Serve raw GBRA TrueHD segment (track 2) from the SAME cached MKV cluster -> still 1 total OpenRange call!
	rec = httptest.NewRecorder()
	if err := svc.ServeRemuxRawAudioSegment(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), 701, "raw-audio-2", 0); err != nil {
		t.Fatalf("ServeRemuxRawAudioSegment(raw-audio-2, 0): %v", err)
	}
	if rec.Header().Get("Content-Type") != "application/vnd.goby.raw-audio" {
		t.Fatalf("unexpected raw audio Content-Type: %q", rec.Header().Get("Content-Type"))
	}
	parsedRaw, err := cmaf.UnmarshalRawAudioSegment(rec.Body.Bytes())
	if err != nil {
		t.Fatalf("UnmarshalRawAudioSegment: %v", err)
	}
	if parsedRaw.CodecID != cmaf.RawAudioCodecTrueHD || parsedRaw.Channels != 8 || len(parsedRaw.Packets) == 0 {
		t.Fatalf("unexpected TrueHD GBRA payload: %+v", parsedRaw)
	}
	if calls := counting.openRangeCalls.Load(); calls != 1 {
		t.Fatalf("expected OpenRange call count to remain 1 after raw TrueHD segment (unified BlockReadAheadCache hit), got %d", calls)
	}
}

func TestUnifiedBlockCacheDefaultBudgetAndSingleflightSurvivesCancel(t *testing.T) {
	if DefaultBlockCacheMaxBytes != 128<<20 {
		t.Fatalf("DefaultBlockCacheMaxBytes = %d, want 128 MiB", DefaultBlockCacheMaxBytes)
	}

	// 1. LRU eviction bound on unified BlockReadAheadCache.
	cache := NewBlockReadAheadCache(64, 128)
	defer func() { _ = cache.Close() }()
	k0 := makeBlockKey(1, 1, "", 0)
	k1 := makeBlockKey(1, 1, "", 1)
	k2 := makeBlockKey(1, 1, "", 2)
	cache.put(k0, make([]byte, 64))
	cache.put(k1, make([]byte, 64))
	cache.put(k2, make([]byte, 64))
	if _, ok := cache.get(k0); ok {
		t.Fatal("expected oldest block (index=0) to be evicted beyond 128-byte LRU cap")
	}
	if _, ok := cache.get(k2); !ok {
		t.Fatal("expected newest block (index=2) to remain cached")
	}

	// 2. Singleflight survives Caller A cancellation (context.WithoutCancel).
	sfCache := NewBlockReadAheadCache(1<<20, 4<<20)
	defer func() { _ = sfCache.Close() }()
	started := make(chan struct{})
	release := make(chan struct{})
	var loads atomic.Int64

	ctxA, cancelA := context.WithCancel(context.Background())
	key := makeBlockKey(9, 1, "", 0)

	errACh := make(chan error, 1)
	go func() {
		_, err := sfCache.getOrLoadBlockWith(ctxA, key, 16, func(loadCtx context.Context, _, _ int64) ([]byte, error) {
			loads.Add(1)
			close(started)
			<-release
			if loadCtx.Err() != nil {
				return nil, loadCtx.Err()
			}
			return []byte("0123456789abcdef"), nil
		})
		errACh <- err
	}()

	<-started
	var wg sync.WaitGroup
	wg.Add(1)
	var dataB []byte
	var errB error
	go func() {
		defer wg.Done()
		dataB, errB = sfCache.getOrLoadBlockWith(context.Background(), key, 16, func(context.Context, int64, int64) ([]byte, error) {
			t.Error("coalesced waiter must not invoke load twice")
			return nil, errors.New("unexpected duplicate load")
		})
	}()

	// Let waiter B join the flight, then cancel leader A!
	time.Sleep(15 * time.Millisecond)
	cancelA()
	if errA := <-errACh; !errors.Is(errA, context.Canceled) {
		t.Fatalf("expected leader A to get context.Canceled, got %v", errA)
	}
	close(release)
	wg.Wait()

	if errB != nil || string(dataB) != "0123456789abcdef" {
		t.Fatalf("expected waiter B to succeed despite leader A cancel, got data=%q err=%v", string(dataB), errB)
	}
	if loads.Load() != 1 {
		t.Fatalf("expected singleflight load count=1, got %d", loads.Load())
	}
}

func TestUnifiedBlockCacheMKVPrefetchWarmsNextSegment(t *testing.T) {
	// Build a 2-cluster MKV where cluster 0 and cluster 1 live in separate aligned blocks.
	mkvBytes, built := buildMultiClusterBlockTestMKV(t)
	idxBlobBytes, err := cmaftest.MarshalMultiAudioIndex(built, 1000, cmaftest.IndexEncodeOptions{})
	if err != nil {
		t.Fatalf("MarshalMultiAudioIndex: %v", err)
	}
	memBlobs := blob.NewMemoryStore()
	idxBlobKey, _, err := memBlobs.Put(context.Background(), bytes.NewReader(idxBlobBytes))
	if err != nil {
		t.Fatalf("blobs.Put: %v", err)
	}
	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{"movies/prefetch.mkv": mkvBytes})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memStore.Close() }()
	counting := &countingOpenRangeBackend{Backend: memStore}

	svc, err := NewService(Config{
		Signer:              newTestSigner(t),
		Blobs:               memBlobs,
		GridDurationMS:      4000,
		BlockCacheBlockSize: 64 << 10, // 64 KiB aligned blocks so cluster 0 & cluster 1 span distinct blocks
		BlockCacheMaxBytes:  8 << 20,
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				702: {
					AssetID:       702,
					LibraryID:     1,
					RelPath:       "movies/prefetch.mkv",
					FileSize:      int64(len(mkvBytes)),
					Container:     "mkv",
					DurationMS:    12000,
					MediaRevision: 1,
					IndexBlobKey:  idxBlobKey,
					IndexVersion:  int16(cmaf.IndexFormatVersion),
					Video:         &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1920, Height: 1080},
					AudioTracks: []TrackMeta{
						{Index: 1, Codec: "aac", Language: "eng", Channels: 2, IsDefault: true},
					},
				},
			},
			backend: counting,
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	// Serve seg 0 -> loads cluster 0's blocks and triggers async PrefetchRange for seg 1.
	rec := httptest.NewRecorder()
	if err := svc.ServeRemuxSegment(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), 702, "video", 0); err != nil {
		t.Fatalf("ServeRemuxSegment(video, 0): %v", err)
	}

	// Wait briefly for the background prefetch worker to populate cluster 1's blocks.
	deadline := time.Now().Add(2 * time.Second)
	for svc.BlockCache().Stats().Prefetches == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if svc.BlockCache().Stats().Prefetches == 0 {
		t.Fatal("expected async PrefetchRange to warm seg 1 blocks in unified BlockReadAheadCache")
	}
	// Let the in-flight prefetch goroutine finish storing its blocks.
	time.Sleep(30 * time.Millisecond)
	beforeSeg1 := counting.openRangeCalls.Load()

	// Serving seg 1 video + audio MUST hit the prefetched unified BlockReadAheadCache with ZERO extra OpenRange calls!
	rec = httptest.NewRecorder()
	if err := svc.ServeRemuxSegment(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), 702, "video", 1); err != nil {
		t.Fatalf("ServeRemuxSegment(video, 1): %v", err)
	}
	rec = httptest.NewRecorder()
	if err := svc.ServeRemuxSegment(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), 702, "audio-1", 1); err != nil {
		t.Fatalf("ServeRemuxSegment(audio-1, 1): %v", err)
	}
	if afterSeg1 := counting.openRangeCalls.Load(); afterSeg1 != beforeSeg1 {
		t.Fatalf("expected 0 foreground OpenRange calls for prefetched MKV seg 1, got %d extra (%d -> %d)",
			afterSeg1-beforeSeg1, beforeSeg1, afterSeg1)
	}
}

func buildMultiClusterBlockTestMKV(t *testing.T) ([]byte, *cmaftest.BuiltIndex) {
	t.Helper()
	avcc := []byte{
		0x01, 0x64, 0x00, 0x28, 0xFF, 0xE1,
		0x00, 0x04, 0x67, 0x64, 0x00, 0x28,
		0x01, 0x00, 0x02, 0x68, 0xEE,
	}
	infoEl := testEBMLElem(0x1549A966, append(
		testEBMLUint(0x2AD7B1, 1_000_000),
		testEBMLFloat64(0x4489, 12000.0)...,
	))
	vTrack := testEBMLElem(0xAE, bytes.Join([][]byte{
		testEBMLUint(0xD7, 1),
		testEBMLUint(0x83, 1),
		testEBMLUint(0x23E383, 1_000_000_000),
		testEBMLElem(0x86, []byte("V_MPEG4/ISO/AVC")),
		testEBMLElem(0x63A2, avcc),
		testEBMLElem(0xE0, append(testEBMLUint(0xB0, 1920), testEBMLUint(0xBA, 1080)...)),
	}, nil))
	aTrack := testEBMLElem(0xAE, bytes.Join([][]byte{
		testEBMLUint(0xD7, 2),
		testEBMLUint(0x83, 2),
		testEBMLUint(0x23E383, 1_000_000_000),
		testEBMLElem(0x86, []byte("A_AAC")),
		testEBMLElem(0x63A2, []byte{0x11, 0x90}),
		testEBMLElem(0xE1, append(testEBMLFloat64(0xB5, 48000), testEBMLUint(0x9F, 2)...)),
	}, nil))
	tracksEl := testEBMLElem(0x1654AE6B, append(vTrack, aTrack...))

	makeFrame := func(tag byte, size int) []byte {
		payload := make([]byte, size)
		payload[0] = 0x65
		payload[1] = tag
		var hdr [4]byte
		binary.BigEndian.PutUint32(hdr[:], uint32(len(payload)))
		return append(hdr[:], payload...)
	}
	makeCluster := func(ts uint64, tag byte) []byte {
		var body []byte
		body = append(body, testEBMLUint(0xE7, ts)...)
		for i := 0; i < 4; i++ {
			rel := int16(i * 1000)
			body = append(body, testEBMLElem(0xA3, testMKVBlock(1, rel, i == 0, makeFrame(tag+byte(i), 24<<10)))...)
			body = append(body, testEBMLElem(0xA3, testMKVBlock(2, rel, true, []byte{0x21, tag, byte(i)}))...)
		}
		return testEBMLElem(0x1F43B675, body)
	}

	c0 := makeCluster(0, 0x10)
	c1 := makeCluster(4000, 0x20)
	c2 := makeCluster(8000, 0x30)
	ebmlHdr := testEBMLElem(0x1A45DFA3, testEBMLElem(0x4282, []byte("matroska")))
	segBody := bytes.Join([][]byte{infoEl, tracksEl, c0, c1, c2}, nil)
	segHdr := append(testEBMLID(0x18538067), testEBMLSize(uint64(len(segBody)))...)
	mkvBytes := bytes.Join([][]byte{ebmlHdr, segHdr, segBody}, nil)
	segDataOff := int64(len(ebmlHdr) + len(segHdr))
	off0 := segDataOff + int64(len(infoEl)+len(tracksEl))
	off1 := off0 + int64(len(c0))
	off2 := off1 + int64(len(c1))
	cues := []cmaftest.MKVCueEntry{
		{CueTime: 0, TimeMS: 0, ClusterOffset: off0},
		{CueTime: 4000, TimeMS: 4000, ClusterOffset: off1},
		{CueTime: 8000, TimeMS: 8000, ClusterOffset: off2},
	}
	vCfg := cmaf.TrackConfig{
		TrackID:       1,
		Codec:         cmaf.CodecH264,
		Timescale:     1000,
		Duration:      12000,
		Language:      "und",
		Width:         1920,
		Height:        1080,
		CodecConfig:   avcc,
		NALLengthSize: 4,
	}
	built := &cmaftest.BuiltIndex{
		Container:     "mkv",
		DurationMS:    12000,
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
					Duration:    12000 * 48,
					Channels:    2,
					SampleSize:  16,
					Language:    "eng",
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
			Audios:         []*cmaftest.MKVTrackInfo{{TrackNumber: 2, DefaultDurNs: 1_000_000_000}},
			RawHeader:      cmaftest.BuildMKVRawHeader(ebmlHdr, infoEl, tracksEl),
			Cues:           cues,
		},
	}
	return mkvBytes, built
}

func TestMediaIndexCacheSingleflightSurvivesFirstCallerCancel(t *testing.T) {
	ic := newMediaIndexCache(16, 1<<20)
	key := indexCacheKey{assetID: 42, mediaRev: 1}
	started := make(chan struct{})
	release := make(chan struct{})
	var loads atomic.Int64
	want := &cachedMediaIndex{sizeBytes: 2048, videoCodec: "avc1.640028"}

	ctxA, cancelA := context.WithCancel(context.Background())
	errACh := make(chan error, 1)
	go func() {
		_, err := ic.getOrLoad(ctxA, key, func(loadCtx context.Context) (*cachedMediaIndex, error) {
			loads.Add(1)
			close(started)
			<-release
			if loadCtx.Err() != nil {
				return nil, loadCtx.Err()
			}
			return want, nil
		})
		errACh <- err
	}()

	<-started
	var (
		gotB *cachedMediaIndex
		errB error
		wg   sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		gotB, errB = ic.getOrLoad(context.Background(), key, func(context.Context) (*cachedMediaIndex, error) {
			t.Error("waiter B should coalesce on existing flight")
			return nil, errors.New("duplicate load")
		})
	}()

	time.Sleep(15 * time.Millisecond)
	cancelA()
	if errA := <-errACh; !errors.Is(errA, context.Canceled) {
		t.Fatalf("expected caller A to observe context.Canceled, got %v", errA)
	}
	close(release)
	wg.Wait()

	if errB != nil || gotB != want {
		t.Fatalf("expected waiter B to receive cached index after caller A cancel, got (%v, %v)", gotB, errB)
	}
	if loads.Load() != 1 {
		t.Fatalf("expected 1 singleflight load, got %d", loads.Load())
	}
}

func TestRawMKVDemuxAtEdgeSupportsTrueHDAndSubtitlesInTier2AndTier3(t *testing.T) {
	mkvBytes := buildTestMultiTrackMKV(t, 3)
	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{"movies/remux.mkv": mkvBytes})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memStore.Close() }()

	mockTC := &mockTranscodeProvider{nodeTag: "mkv-demux"}
	svc, err := NewService(Config{
		Signer:       newTestSigner(t),
		Transcoder:   mockTC,
		IndexBuilder: testGoMediaIndexBuilder{},
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				702: {
					AssetID:       702,
					LibraryID:     1,
					RelPath:       "movies/remux.mkv",
					FileSize:      int64(len(mkvBytes)),
					Container:     "mkv",
					DurationMS:    12_000,
					MediaRevision: 1,
					Video:         &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1920, Height: 1080},
					AudioTracks: []TrackMeta{
						{Index: 1, Codec: "aac", Language: "eng", Channels: 2},
						{Index: 2, Codec: "truehd", Language: "eng", Channels: 8, IsDefault: true},
					},
					Subtitles: []SubtitleMeta{
						{Index: 5, Codec: "pgs", Language: "eng", IsExternal: false},
					},
				},
			},
			backend: memStore,
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	claims := ticket.Claims{UserID: 1, SessionID: 1, AssetID: 702, MediaRevision: 1, AllowTranscode: true}

	// 1. Tier 2 Audio-Only Hybrid on TrueHD track (audio-2) MUST attach raw Matroska DemuxWindowReader!
	rec := httptest.NewRecorder()
	if err := svc.ServeHybridAudioSegment(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), claims, 702, "hybrid-h264-aac-111111", "audio-2", 1); err != nil {
		t.Fatalf("ServeHybridAudioSegment(truehd): %v", err)
	}
	calls := mockTC.snapshotCalls()
	tier2Req := calls[len(calls)-1]
	if tier2Req.DemuxWindowReader == nil || tier2Req.DemuxInputFormat != "matroska" {
		t.Fatalf("Tier 2 MKV TrueHD expected DemuxInputFormat=matroska + reader, got fmt=%q reader=%v",
			tier2Req.DemuxInputFormat, tier2Req.DemuxWindowReader != nil)
	}
	rc, preRoll, err := tier2Req.DemuxWindowReader(context.Background(), 5000, 3000)
	if err != nil {
		t.Fatalf("Tier 2 MKV DemuxWindowReader: %v", err)
	}
	rawWin, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("ReadAll MKV window: %v", err)
	}
	if preRoll != 1000 {
		t.Fatalf("expected preRoll=1000ms for startMS=5000ms on 4000ms cue, got %d", preRoll)
	}
	if !bytes.HasPrefix(rawWin, []byte{0x1A, 0x45, 0xDF, 0xA3}) || !bytes.Contains(rawWin, []byte("A_TRUEHD")) {
		t.Fatalf("expected valid Matroska stream containing A_TRUEHD, got %d bytes", len(rawWin))
	}

	// 2. Tier 3 Window Transcode with TrueHD + embedded PGS burn-in MUST ALSO attach raw Matroska DemuxWindowReader!
	burnProfile := playback.EncodeProfileToken(playback.ProfileSpec{
		Label:            "1080p-8m",
		VideoCodec:       "h264",
		AudioCodec:       "aac",
		TargetWidth:      1920,
		TargetHeight:     1080,
		VideoBitrateBPS:  8_000_000,
		AudioChannels:    6,
		TargetBitDepth:   8,
		SelectedAudioIdx: 2,
		BurnSubtitleIdx:  5,
	})
	rec = httptest.NewRecorder()
	if err := svc.ServeTranscodeSegment(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), claims, 702, burnProfile, 1); err != nil {
		t.Fatalf("ServeTranscodeSegment(mkv truehd+pgs): %v", err)
	}
	calls = mockTC.snapshotCalls()
	tier3Req := calls[len(calls)-1]
	if tier3Req.DemuxWindowReader == nil || tier3Req.DemuxInputFormat != "matroska" {
		t.Fatalf("Tier 3 MKV TrueHD+PGS expected DemuxInputFormat=matroska + reader, got fmt=%q reader=%v",
			tier3Req.DemuxInputFormat, tier3Req.DemuxWindowReader != nil)
	}
}

type failOnSecondReadAt struct {
	r     storage.ReaderAtCloser
	calls atomic.Int64
	err   error
}

func (f *failOnSecondReadAt) ReadAt(p []byte, off int64) (int, error) {
	if f.calls.Add(1) >= 2 {
		return 0, f.err
	}
	return f.r.ReadAt(p, off)
}

func (f *failOnSecondReadAt) Close() error { return f.r.Close() }

type failAudioBackend struct {
	storage.Backend
	failErr error
}

func (b *failAudioBackend) OpenReaderAt(ctx context.Context, relPath string) (storage.ReaderAtCloser, int64, error) {
	ra, sz, err := b.Backend.OpenReaderAt(ctx, relPath)
	if err != nil {
		return nil, 0, err
	}
	return &failOnSecondReadAt{r: ra, err: b.failErr}, sz, nil
}

func TestStreamDemuxWindowPropagatesAudioReadErrors(t *testing.T) {
	mp4Bytes, built := buildMultiGOPSyntheticAVMP4Fixture(2, 4, 2048, 256)
	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{"movies/fail.mp4": mp4Bytes})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memStore.Close() }()

	idx, err := cmaftest.UnmarshalBuiltIndex(built)
	if err != nil {
		t.Fatalf("UnmarshalBuiltIndex: %v", err)
	}
	svc, err := NewService(Config{Signer: newTestSigner(t)})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	cached := svc.buildCachedMediaIndex(idx, nil)

	sentinel := errors.New("simulated storage read failure on audio")
	failingBackend := &failAudioBackend{Backend: memStore, failErr: sentinel}
	rc, _, err := svc.streamDemuxWindow(
		context.Background(),
		AssetMeta{AssetID: 703, RelPath: "movies/fail.mp4", Container: "mp4", FileSize: int64(len(mp4Bytes))},
		failingBackend,
		cached,
		true,
		0,
		0,
		4000,
	)
	if err != nil {
		t.Fatalf("streamDemuxWindow setup: %v", err)
	}
	_, readErr := io.ReadAll(rc)
	_ = rc.Close()
	if !errors.Is(readErr, sentinel) {
		t.Fatalf("expected streamDemuxWindow to propagate audio read error %v, got %v", sentinel, readErr)
	}
}
