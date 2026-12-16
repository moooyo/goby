package emby

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
	"github.com/moooyo/goby/internal/kernel/idcodec"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

type embyStubRemuxEngine struct {
	idx      *mediaplane.RemuxIndex
	textSubs map[int]map[string][]byte
}

var _ mediaplane.RemuxEngine = (*embyStubRemuxEngine)(nil)

func newDefaultEmbyMP4RemuxEngine() *embyStubRemuxEngine {
	return &embyStubRemuxEngine{
		idx: &mediaplane.RemuxIndex{
			Container:        "mp4",
			DurationMS:       8000,
			GridMS:           4000,
			VideoStreamIndex: 0,
			VideoTrack: &mediaplane.RemuxVideoTrack{
				StreamIndex: 0,
				Codec:       "h264",
				CMAFMuxable: true,
				Timescale:   1000,
				Width:       1280,
				Height:      720,
				CodecConfig: makeTestAVCC(),
			},
			AudioTracks: []mediaplane.RemuxAudioTrack{{
				StreamIndex: 1,
				Codec:       "aac",
				CMAFMuxable: true,
				Timescale:   48000,
				SampleRate:  48000,
				Channels:    2,
				SampleSize:  16,
				Language:    "eng",
				CodecConfig: []byte{0x11, 0x90},
			}},
			Segments: []mediaplane.RemuxSegmentEntry{
				{Index: 0, StartMS: 0, EndMS: 4000, KeyframeTimeMS: 0, StartSample: 0, EndSample: 4},
				{Index: 1, StartMS: 4000, EndMS: 8000, KeyframeTimeMS: 4000, StartSample: 4, EndSample: 8},
			},
		},
	}
}

func (e *embyStubRemuxEngine) BuildIndex(_ context.Context, _ mediaplane.RemuxInput, _ int64, _ int, _ []int) (*mediaplane.RemuxIndex, error) {
	return e.idx, nil
}

func (e *embyStubRemuxEngine) BuildInit(_ context.Context, _ mediaplane.RemuxInput, streamIdx int) ([]byte, error) {
	if e.idx.VideoTrack != nil && streamIdx == e.idx.VideoStreamIndex {
		return cmaftest.BuildInitSegment([]cmaf.TrackConfig{*e.idx.VideoTrackConfig()})
	}
	for _, a := range e.idx.AudioTrackMetas() {
		if a.ContainerTrackIndex == streamIdx {
			return cmaftest.BuildInitSegment([]cmaf.TrackConfig{a.Config})
		}
	}
	return nil, mediaplane.ErrTrackNotFound
}

func (e *embyStubRemuxEngine) buildSegBytes(req mediaplane.RemuxSegmentRequest) ([]byte, mediaplane.RemuxSegmentResult, error) {
	durMS := max(int64(1), req.EndMS-req.StartMS)
	var track cmaf.SegmentTrack
	if e.idx.VideoTrack != nil && req.StreamIndex == e.idx.VideoStreamIndex {
		track = cmaf.SegmentTrack{
			TrackID:             1,
			Codec:               cmaf.CodecH264,
			Timescale:           1000,
			BaseMediaDecodeTime: uint64(max(int64(0), req.StartMS)),
			Samples:             []cmaf.Sample{{Data: []byte{0, 0, 0, 2, 0x65, 0x88}, Duration: uint32(durMS), IsSync: true}},
		}
	} else {
		track = cmaf.SegmentTrack{
			TrackID:             1,
			Codec:               cmaf.CodecAAC,
			Timescale:           48000,
			BaseMediaDecodeTime: uint64(max(int64(0), req.StartMS)) * 48,
			Samples:             []cmaf.Sample{{Data: []byte{0x21, 0x10, 0x04, 0x60}, Duration: uint32(durMS * 48), IsSync: true}},
		}
	}
	seg, err := cmaftest.BuildMediaSegment(max(req.SequenceNumber, uint32(1)), []cmaf.SegmentTrack{track})
	if err != nil {
		return nil, mediaplane.RemuxSegmentResult{}, err
	}
	return seg, mediaplane.RemuxSegmentResult{
		BytesWritten:       int64(len(seg)),
		ArenaOffset:        req.ArenaOffset,
		FragmentCount:      1,
		SampleCount:        1,
		BaseDecodeTime:     track.BaseMediaDecodeTime,
		Timescale:          track.Timescale,
		NextSequenceNumber: max(req.SequenceNumber, uint32(1)) + 1,
	}, nil
}

func (e *embyStubRemuxEngine) RemuxSegment(_ context.Context, _ mediaplane.RemuxInput, req mediaplane.RemuxSegmentRequest) ([]byte, mediaplane.RemuxSegmentResult, error) {
	return e.buildSegBytes(req)
}

func (e *embyStubRemuxEngine) RemuxSegmentToArena(_ context.Context, _ mediaplane.RemuxInput, req mediaplane.RemuxSegmentRequest, arena *segcache.ArenaFile) (mediaplane.RemuxSegmentResult, error) {
	seg, res, err := e.buildSegBytes(req)
	if err != nil {
		return mediaplane.RemuxSegmentResult{}, err
	}
	if _, err := arena.File().WriteAt(seg, req.ArenaOffset); err != nil {
		return mediaplane.RemuxSegmentResult{}, err
	}
	return res, nil
}

func (e *embyStubRemuxEngine) RemuxRawAudio(context.Context, mediaplane.RemuxInput, mediaplane.RemuxRawAudioRequest) ([]byte, mediaplane.RemuxRawAudioResult, error) {
	return nil, mediaplane.RemuxRawAudioResult{}, cmaf.ErrUnsupported
}

func (e *embyStubRemuxEngine) RemuxRawAudioToArena(context.Context, mediaplane.RemuxInput, mediaplane.RemuxRawAudioRequest, *segcache.ArenaFile) (mediaplane.RemuxRawAudioResult, error) {
	return mediaplane.RemuxRawAudioResult{}, cmaf.ErrUnsupported
}

func (e *embyStubRemuxEngine) ExtractTextSubtitles(_ context.Context, _ mediaplane.RemuxInput, streamIdx int, format string, _, _ int64) (mediaplane.ExtractTextSubsResult, error) {
	if m := e.textSubs[streamIdx]; m != nil {
		if data, ok := m[format]; ok {
			return mediaplane.ExtractTextSubsResult{Data: data, BytesWritten: int64(len(data)), Format: format, CueCount: 1}, nil
		}
	}
	return mediaplane.ExtractTextSubsResult{}, cmaf.ErrUnsupported
}

func (e *embyStubRemuxEngine) ExtractPGSWindow(context.Context, mediaplane.RemuxInput, int, int64, int64) (mediaplane.ExtractPGSWindowResult, error) {
	return mediaplane.ExtractPGSWindowResult{}, cmaf.ErrUnsupported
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
	mkvBytes := []byte("stub-mkv-subtitle-fixture")
	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{"movies/sub.mkv": mkvBytes})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memStore.Close() }()

	assHdr := "[Script Info]\nScriptType: v4.00+\n\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: 0,0:00:01.50,0:00:03.00,Default,,0,0,0,,Emby on-the-fly ASS\n"
	remuxEng := &embyStubRemuxEngine{
		idx: &mediaplane.RemuxIndex{
			Container:        "mkv",
			DurationMS:       4000,
			GridMS:           4000,
			VideoStreamIndex: 0,
			VideoTrack: &mediaplane.RemuxVideoTrack{
				StreamIndex: 0,
				Codec:       "h264",
				CMAFMuxable: true,
				Timescale:   1000,
				Width:       1280,
				Height:      720,
				CodecConfig: makeTestAVCC(),
			},
			SubtitleTracks: []mediaplane.RemuxSubtitleTrack{
				{StreamIndex: 1, Codec: "srt", IsText: true, Language: "eng"},
				{StreamIndex: 2, Codec: "ass", IsText: true, Language: "zho"},
			},
			Segments: []mediaplane.RemuxSegmentEntry{
				{Index: 0, StartMS: 0, EndMS: 4000},
			},
		},
		textSubs: map[int]map[string][]byte{
			1: {"vtt": []byte("WEBVTT\n\n00:00:01.000 --> 00:00:03.000\nEmby on-the-fly VTT\n")},
			2: {"ass": []byte(assHdr)},
		},
	}

	signer, err := ticket.NewSigner(ticket.KeyRing{ActiveEpoch: 1, Keys: map[uint32][]byte{1: bytes.Repeat([]byte("e"), 32)}})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer:      signer,
		RemuxEngine: remuxEng,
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

	summary := catalog.ItemSummary{ID: 901, LibraryID: 1, Kind: "movie", Title: "Sub Test"}
	catRepo := (&testCatalogRepo{
		shards: map[int64]testLibraryData{
			1: {
				Library: catalog.LibraryView{ID: 1, Name: "Movies", Kind: "movie"},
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
	}).initPG(t)
	catSvc := catalog.NewService(catRepo)
	if err := catSvc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	idSvc := identity.NewService(identity.NewPGRepository(catRepo.pool), identity.WithBcryptCost(4))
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
