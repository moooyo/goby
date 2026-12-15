package emby

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/moooyo/goby/internal/core/catalog"
)

type deliveryDetailRepo struct {
	catalog.UnimplementedRepository
	details     map[int64]*catalog.ItemDetail
	detailCalls atomic.Int64
}

func (r *deliveryDetailRepo) ListLibraries(context.Context) ([]catalog.LibraryView, error) {
	return nil, nil
}

func (r *deliveryDetailRepo) GetItemDetail(_ context.Context, itemID int64) (*catalog.ItemDetail, error) {
	r.detailCalls.Add(1)
	if d, ok := r.details[itemID]; ok {
		cp := *d
		return &cp, nil
	}
	return nil, catalog.ErrNotFound
}

func deliveryRepo() *deliveryDetailRepo {
	return &deliveryDetailRepo{details: map[int64]*catalog.ItemDetail{42: {
		ItemSummary: catalog.ItemSummary{ID: 42, LibraryID: 3, Kind: catalog.KindMovie},
		Tags:        []string{"restricted"},
		Versions: []catalog.MediaVersion{
			{Assets: []catalog.MediaAsset{{ID: 11, RelPath: "other.mp4"}}},
			{IsDefault: true, Assets: []catalog.MediaAsset{{ID: 12}, {ID: 13, Container: "mkv", RelPath: "film.mkv", Streams: make([]catalog.MediaStream, 12), Attachments: make([]catalog.MediaAttachment, 8)}}},
			{Assets: []catalog.MediaAsset{{ID: 14}}},
		},
	}}}
}

func TestDeliveryAssetPolicyAndSelection(t *testing.T) {
	repo := deliveryRepo()
	a := Adapter{catalog: catalog.NewService(repo)}
	allowed := catalog.UserAccess{AllLibraries: true}
	denied := catalog.UserAccess{AllLibraries: true, BlockedTags: []string{"restricted"}}
	for _, access := range []catalog.UserAccess{denied, {}, denied} {
		got, err := a.deliveryAsset(t.Context(), access, 42, "11", 11)
		if !errors.Is(err, catalog.ErrForbidden) || got.ID != 0 {
			t.Fatalf("denied lookup: %+v %v", got, err)
		}
	}
	for _, tc := range []struct {
		raw            string
		required, want int64
	}{
		{"", 0, 13}, {"missing", 0, 13}, {"1234", 0, 13}, {"11", 0, 11}, {"14", 0, 14}, {"11", 12, 12}, {"11", 99, 0},
	} {
		got, err := a.deliveryAsset(t.Context(), allowed, 42, tc.raw, tc.required)
		if err != nil || got.ID != tc.want {
			t.Fatalf("%+v: got %+v %v", tc, got, err)
		}
		if got.ID == 13 && (got.RelPath != "film.mkv" || got.Container != "mkv") {
			t.Fatal("missing download fields")
		}
	}
	if n := repo.detailCalls.Load(); n != 1 {
		t.Fatalf("detail loads: %d", n)
	}
	repo.details[42].Versions[1].IsDefault = false
	a.catalog.InvalidateDetail(42)
	if got, err := a.deliveryAsset(t.Context(), allowed, 42, "", 0); err != nil || got.ID != 11 {
		t.Fatalf("invalidated fallback: %+v %v", got, err)
	}
}

func BenchmarkDeliveryAsset(b *testing.B) {
	a := Adapter{catalog: catalog.NewService(deliveryRepo())}
	access := catalog.UserAccess{AllLibraries: true}
	if _, err := a.catalog.GetDetailStatic(b.Context(), access, 42); err != nil {
		b.Fatal(err)
	}
	for _, mode := range []string{"clone", "project"} {
		b.Run(mode, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if mode == "project" {
					got, err := a.deliveryAsset(b.Context(), access, 42, "", 0)
					if err != nil || got.ID != 13 {
						b.Fatal("invalid projection")
					}
				} else {
					detail, err := a.catalog.GetDetailStatic(b.Context(), access, 42)
					if err != nil || detail.Versions[1].Assets[1].ID != 13 {
						b.Fatal("invalid detail")
					}
				}
			}
		})
	}
}
