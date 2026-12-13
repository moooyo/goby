package emby

import (
	"bytes"
	"context"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/catalog/catalogtest"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
	"github.com/moooyo/goby/internal/kernel/idcodec"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/storage"
)

type testGoMediaIndexBuilder struct{}

var _ mediaplane.MediaIndexBuilder = testGoMediaIndexBuilder{}

func (testGoMediaIndexBuilder) BuildMediaIndex(
	ctx context.Context,
	backend storage.Backend,
	relPath string,
	sourceMtimeNS int64,
	videoIdx int,
	audioIdxs []int,
) ([]byte, error) {
	ra, size, err := backend.OpenReaderAt(ctx, relPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = ra.Close() }()

	opts := cmaftest.IndexEncodeOptions{IncludePrebuiltInits: true}
	return cmaftest.BuildRegisteredIndexBlob(ra, size, videoIdx, audioIdxs, sourceMtimeNS, opts)
}

func buildMinimalSubtitleMKV(t *testing.T) []byte {
	t.Helper()
	ebmlID := func(id uint32) []byte {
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
	ebmlSz := func(sz uint64) []byte {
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
	el := func(id uint32, p []byte) []byte { return append(append(ebmlID(id), ebmlSz(uint64(len(p)))...), p...) }
	uEl := func(id uint32, v uint64) []byte {
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], v)
		i := 0
		for i < 7 && b[i] == 0 {
			i++
		}
		return el(id, b[i:])
	}
	f64El := func(id uint32, v float64) []byte {
		var b bytes.Buffer
		_ = binary.Write(&b, binary.BigEndian, v)
		return el(id, b.Bytes())
	}
	blk := func(tn uint64, rel int16, key bool, p []byte) []byte {
		out := ebmlSz(tn)
		out = binary.BigEndian.AppendUint16(out, uint16(rel))
		var fl byte
		if key {
			fl = 0x80
		}
		return append(append(out, fl), p...)
	}

	avcc := []byte{0x01, 0x64, 0x00, 0x28, 0xFF, 0xE1, 0x00, 0x04, 0x67, 0x64, 0x00, 0x28, 0x01, 0x00, 0x04, 0x68, 0xEE, 0x3C, 0x80}
	assHdr := []byte("[Script Info]\nScriptType: v4.00+\n\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n")
	info := el(0x1549A966, append(uEl(0x2AD7B1, 1_000_000), f64El(0x4489, 4000.0)...))
	vTr := el(0xAE, bytes.Join([][]byte{
		uEl(0xD7, 1), uEl(0x83, 1), uEl(0x23E383, 1_000_000_000),
		el(0x86, []byte("V_MPEG4/ISO/AVC")), el(0x63A2, avcc),
		el(0xE0, append(uEl(0xB0, 1280), uEl(0xBA, 720)...)),
	}, nil))
	srtTr := el(0xAE, bytes.Join([][]byte{
		uEl(0xD7, 2), uEl(0x83, 17), el(0x22B59C, []byte("eng")), el(0x86, []byte("S_TEXT/UTF8")),
	}, nil))
	assTr := el(0xAE, bytes.Join([][]byte{
		uEl(0xD7, 3), uEl(0x83, 17), el(0x22B59C, []byte("zho")), el(0x86, []byte("S_TEXT/ASS")), el(0x63A2, assHdr),
	}, nil))
	tracks := el(0x1654AE6B, bytes.Join([][]byte{vTr, srtTr, assTr}, nil))

	idr := append(binary.BigEndian.AppendUint32(nil, 4), 0x65, 0x01, 0x02, 0x03)
	cBody := bytes.Join([][]byte{
		uEl(0xE7, 0),
		el(0xA3, blk(1, 0, true, idr)),
		el(0xA0, append(el(0xA1, blk(2, 1000, false, []byte("Emby on-the-fly VTT"))), uEl(0x9B, 2000)...)),
		el(0xA0, append(el(0xA1, blk(3, 1500, false, []byte(`0,0,Default,,0,0,0,,Emby on-the-fly ASS`))), uEl(0x9B, 1500)...)),
	}, nil)
	cl := el(0x1F43B675, cBody)
	cPos := uint64(len(info) + len(tracks))
	cues := el(0x1C53BB6B, el(0xBB, append(uEl(0xB3, 0), el(0xB7, append(uEl(0xF7, 1), uEl(0xF1, cPos)...))...)))
	ebmlHdr := el(0x1A45DFA3, el(0x4282, []byte("matroska")))
	segBody := bytes.Join([][]byte{info, tracks, cl, cues}, nil)
	segElem := el(0x18538067, segBody)
	mkvBytes := append(ebmlHdr, segElem...)
	segDataOff := int64(len(mkvBytes) - len(segBody))
	cueEntries := []cmaftest.MKVCueEntry{{CueTime: 0, TimeMS: 0, ClusterOffset: segDataOff + int64(cPos)}}
	vCfg := cmaf.TrackConfig{
		TrackID:       1,
		Codec:         cmaf.CodecH264,
		Timescale:     1000,
		Duration:      4000,
		Language:      "und",
		Width:         1280,
		Height:        720,
		CodecConfig:   avcc,
		NALLengthSize: 4,
	}
	built := &cmaftest.BuiltIndex{
		Container:     "mkv",
		DurationMS:    4000,
		VideoTrack:    &vCfg,
		VideoTrackIdx: 0,
		SubtitleTracks: []cmaf.SubtitleTrack{
			{ContainerTrackIndex: 1, TrackNumber: 2, CodecID: "S_TEXT/UTF8", Language: "eng"},
			{ContainerTrackIndex: 2, TrackNumber: 3, CodecID: "S_TEXT/ASS", Language: "zho", CodecPrivate: assHdr},
		},
		Keyframes: cmaftest.BuildMKVKeyframes(1000, 1_000_000, cueEntries),
		MKV: &cmaftest.MKVIndexData{
			FileSize:       int64(len(mkvBytes)),
			SegDataOffset:  segDataOff,
			SegEndOffset:   int64(len(mkvBytes)),
			TimestampScale: 1_000_000,
			Video:          &cmaftest.MKVTrackInfo{TrackNumber: 1, DefaultDurNs: 1_000_000_000},
			RawHeader:      cmaftest.BuildMKVRawHeader(ebmlHdr, info, tracks),
			Cues:           cueEntries,
		},
	}
	cmaftest.RegisterFixture(mkvBytes, built)
	return mkvBytes
}

type singleMKVAssetResolver struct {
	meta    mediaplane.AssetMeta
	backend storage.Backend
}

func (r *singleMKVAssetResolver) ResolveAsset(_ context.Context, assetID int64) (mediaplane.AssetMeta, storage.Backend, error) {
	if assetID == r.meta.AssetID {
		return r.meta, r.backend, nil
	}
	return mediaplane.AssetMeta{}, nil, mediaplane.ErrAssetNotFound
}

func TestEmbySubtitleOnTheFlyMKVFallbackWhenBlobKeyEmpty(t *testing.T) {
	ctx := context.Background()
	mkvBytes := buildMinimalSubtitleMKV(t)
	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{"movies/sub.mkv": mkvBytes})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memStore.Close() }()

	signer, err := ticket.NewSigner(ticket.KeyRing{ActiveEpoch: 1, Keys: map[uint32][]byte{1: bytes.Repeat([]byte("e"), 32)}})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer:       signer,
		IndexBuilder: testGoMediaIndexBuilder{},
		Assets: &singleMKVAssetResolver{
			meta: mediaplane.AssetMeta{
				AssetID:       9001,
				ItemID:        901,
				LibraryID:     1,
				RelPath:       "movies/sub.mkv",
				FileSize:      int64(len(mkvBytes)),
				Container:     "mkv",
				DurationMS:    4000,
				MediaRevision: 1,
				Video:         &mediaplane.VideoTrackMeta{Index: 0, Codec: "h264", Width: 1280, Height: 720},
			},
			backend: memStore,
		},
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}

	idSvc := identity.NewService(identity.NewMemoryRepository(), nil, identity.WithBcryptCost(4))
	defer func() { _ = idSvc.Close() }()
	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "viewer",
		Password:         "pass1234",
		Role:             identity.RoleUser,
		AllowedLibraries: []int64{1},
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	tok, _, err := idSvc.Authenticate(ctx, "viewer", "pass1234", "emby-test", "dev", "emby", 0)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}

	summary := catalog.ItemSummary{ID: 901, LibraryID: 1, Kind: "movie", Title: "Sub Test"}
	catRepo := &testCatalogRepo{
		shards: map[int64]catalogtest.LibraryData{
			1: {
				Library: catalog.LibraryView{ID: 1, Name: "Movies", Kind: "movies"},
				Items:   []catalog.ItemSummary{summary},
			},
		},
		details: map[int64]*catalog.ItemDetail{
			901: {
				ItemSummary: summary,
				Versions: []catalog.MediaVersion{{
					ID: 9010,
					Assets: []catalog.MediaAsset{{
						ID:        9001,
						RelPath:   "movies/sub.mkv",
						Container: "mkv",
						Streams: []catalog.MediaStream{
							{StreamIndex: 0, Kind: "video", Codec: "h264"},
							// BlobKey intentionally empty (background extraction not finished yet)!
							{StreamIndex: 1, Kind: "subtitle", Codec: "srt", Language: "eng", BlobKey: ""},
							{StreamIndex: 2, Kind: "subtitle", Codec: "ass", Language: "zho", BlobKey: ""},
						},
					}},
				}},
			},
		},
	}
	catSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), catRepo)
	if err := catSvc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}
	adapter := NewAdapter(Config{
		Catalog:    catSvc,
		Identity:   idSvc,
		MediaPlane: mpSvc,
		Now:        time.Now,
	})
	handler := adapter.Handler()
	itemHex := idcodec.EncodeHex32(901)
	assetHex := idcodec.EncodeHex32(9001)

	// 1. WebVTT extraction on the fly for SRT track (index 1, BlobKey == "").
	req := httptest.NewRequest(http.MethodGet, "/emby/Videos/"+itemHex+"/"+assetHex+"/Subtitles/1/Stream.vtt", nil)
	req.Header.Set("X-Emby-Token", tok)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("Emby on-the-fly VTT status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.HasPrefix(rec.Body.String(), "WEBVTT\n\n") || !strings.Contains(rec.Body.String(), "Emby on-the-fly VTT") {
		t.Fatalf("unexpected Emby VTT body:\n%s", rec.Body.String())
	}

	// 2. ASS extraction on the fly for ASS track (index 2, BlobKey == "").
	req = httptest.NewRequest(http.MethodGet, "/emby/Videos/"+itemHex+"/"+assetHex+"/Subtitles/2/Stream.ass", nil)
	req.Header.Set("X-Emby-Token", tok)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("Emby on-the-fly ASS status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "[Script Info]") || !strings.Contains(rec.Body.String(), "Emby on-the-fly ASS") {
		t.Fatalf("unexpected Emby ASS body:\n%s", rec.Body.String())
	}
}
