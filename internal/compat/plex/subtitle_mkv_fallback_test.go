package plex_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/compat/plex"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/storage"
)

func buildMinimalPlexSubtitleMKV(t *testing.T) []byte {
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
	info := el(0x1549A966, append(uEl(0x2AD7B1, 1_000_000), f64El(0x4489, 4000.0)...))
	vTr := el(0xAE, bytes.Join([][]byte{
		uEl(0xD7, 1), uEl(0x83, 1), uEl(0x23E383, 1_000_000_000),
		el(0x86, []byte("V_MPEG4/ISO/AVC")), el(0x63A2, avcc),
		el(0xE0, append(uEl(0xB0, 1280), uEl(0xBA, 720)...)),
	}, nil))
	srtTr := el(0xAE, bytes.Join([][]byte{
		uEl(0xD7, 2), uEl(0x83, 17), el(0x22B59C, []byte("eng")), el(0x86, []byte("S_TEXT/UTF8")),
	}, nil))
	tracks := el(0x1654AE6B, append(vTr, srtTr...))

	idr := append(binary.BigEndian.AppendUint32(nil, 4), 0x65, 0x01, 0x02, 0x03)
	cBody := bytes.Join([][]byte{
		uEl(0xE7, 0),
		el(0xA3, blk(1, 0, true, idr)),
		el(0xA0, append(el(0xA1, blk(2, 1200, false, []byte("Plex live MKV cue"))), uEl(0x9B, 1800)...)),
	}, nil)
	cl := el(0x1F43B675, cBody)
	cPos := uint64(len(info) + len(tracks))
	cues := el(0x1C53BB6B, el(0xBB, append(uEl(0xB3, 0), el(0xB7, append(uEl(0xF7, 1), uEl(0xF1, cPos)...))...)))
	return append(el(0x1A45DFA3, el(0x4282, []byte("matroska"))), el(0x18538067, bytes.Join([][]byte{info, tracks, cl, cues}, nil))...)
}

type singlePlexMKVResolver struct {
	meta    mediaplane.AssetMeta
	backend storage.Backend
}

func (r *singlePlexMKVResolver) ResolveAsset(_ context.Context, assetID int64) (mediaplane.AssetMeta, storage.Backend, error) {
	if assetID == r.meta.AssetID {
		return r.meta, r.backend, nil
	}
	return mediaplane.AssetMeta{}, nil, mediaplane.ErrAssetNotFound
}

func TestPlexSubtitleOnTheFlyMKVFallbackWhenBlobKeyEmpty(t *testing.T) {
	ctx := context.Background()
	mkvBytes := buildMinimalPlexSubtitleMKV(t)
	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{"movies/plex.mkv": mkvBytes})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memStore.Close() }()

	signer, err := ticket.NewSigner(ticket.KeyRing{ActiveEpoch: 1, Keys: map[uint32][]byte{1: bytes.Repeat([]byte("p"), 32)}})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer: signer,
		Assets: &singlePlexMKVResolver{
			meta: mediaplane.AssetMeta{
				AssetID:       8001,
				ItemID:        801,
				LibraryID:     1,
				RelPath:       "movies/plex.mkv",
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
		Username:         "plexuser",
		Password:         "pass1234",
		Role:             identity.RoleUser,
		AllowedLibraries: []int64{1},
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	tok, _, err := idSvc.Authenticate(ctx, "plexuser", "pass1234", "plex-test", "dev", "plex", 0)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}

	summary := catalog.ItemSummary{ID: 801, LibraryID: 1, Kind: "movie", Title: "Plex Sub Test"}
	lib := catalog.LibraryView{ID: 1, Name: "Movies", Kind: "movies"}
	catRepo := &testCatalogRepo{
		libs: []catalog.LibraryView{lib},
		shards: map[int64]catalog.LibraryShardData{
			1: {
				Library: lib,
				Items:   []catalog.ItemSummary{summary},
			},
		},
		details: map[int64]*catalog.ItemDetail{
			801: {
				ItemSummary: summary,
				Versions: []catalog.MediaVersion{{
					ID: 8010,
					Assets: []catalog.MediaAsset{{
						ID:        8001,
						RelPath:   "movies/plex.mkv",
						Container: "mkv",
						Streams: []catalog.MediaStream{
							{StreamIndex: 0, Kind: "video", Codec: "h264"},
							// BlobKey intentionally empty!
							{StreamIndex: 1, Kind: "subtitle", Codec: "srt", Language: "eng", BlobKey: ""},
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
	adapter := plex.NewAdapter(plex.Config{
		Catalog:    catSvc,
		Identity:   idSvc,
		MediaPlane: mpSvc,
		Now:        time.Now,
	})
	handler := adapter.Handler()

	// 1. Default format (srt) served on the fly even though BlobKey == "".
	req := httptest.NewRequest(http.MethodGet, "/library/streams/8001/1", nil)
	req.Header.Set("X-Plex-Token", tok)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Plex live MKV cue") {
		t.Fatalf("Plex on-the-fly SRT status=%d body=%q", rec.Code, rec.Body.String())
	}

	// 2. Explicit ?format=vtt served on the fly as WebVTT.
	req = httptest.NewRequest(http.MethodGet, "/library/streams/8001/1?format=vtt", nil)
	req.Header.Set("X-Plex-Token", tok)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Body.String(), "WEBVTT\n\n") || !strings.Contains(rec.Body.String(), "Plex live MKV cue") {
		t.Fatalf("Plex on-the-fly VTT status=%d body=%q", rec.Code, rec.Body.String())
	}
}
