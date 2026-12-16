package catalog_test

import (
	"errors"
	"reflect"
	"testing"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/testutil"
)

func TestPG17DeliveryPointAndBatchParity(t *testing.T) {
	ctx := t.Context()
	pool := testutil.ResetCleanRoomDB(t, ctx, testutil.RequirePG17TestURL(t))
	defer pool.Close()
	// Asset 21 is both direct and referenced by two parts; 22 is reachable
	// through a part only. Neither path should duplicate stream facts.
	_, err := pool.Exec(ctx, `
        INSERT INTO libraries(id,name,kind,storage_uri) VALUES (1,'Demo','movie','file:///tmp/demo');
        INSERT INTO catalog_items(id,library_id,kind,canonical_key,title,sort_title)
          VALUES (2,1,'movie','movie:one','One','one'), (3,1,'movie','movie:two','Two','two');
        INSERT INTO media_assets(id,library_id,rel_path,file_size,mtime_ns)
          VALUES (21,1,'first.mkv',123,0),(22,1,'second.mkv',123,0),(23,1,'unrelated.mkv',123,0);
        INSERT INTO media_versions(id,item_id,duration_ms,primary_asset_id) VALUES (10,2,3000,21),(11,3,0,23);
        INSERT INTO playable_segments(version_id,part_index,asset_id,start_ms,end_ms)
          VALUES (10,0,21,0,1000),(10,1,21,1000,2000),(10,2,22,0,1000),(11,0,23,0,0);
        INSERT INTO media_streams(asset_id,stream_index,kind,codec) SELECT id,0,'video','h264' FROM media_assets;
        INSERT INTO media_attachments(asset_id,filename,blob_key) SELECT id,'font.ttf','demo' FROM media_assets;
        INSERT INTO media_markers(asset_id,kind,start_ms,end_ms) SELECT id,'chapter',id,id+1 FROM media_assets;`)
	if err != nil {
		t.Fatal(err)
	}
	repo := catalog.NewPGRepository(pool)
	single, err := repo.GetItemDetail(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	bulk, err := repo.GetItemDetails(ctx, []int64{2, 3})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(*single, bulk[2]) || len(single.Markers) != 2 || len(single.Versions) != 1 || len(single.Versions[0].Assets) != 2 {
		t.Fatalf("unexpected single/batch projection: %+v vs %+v", single, bulk[2])
	}
	for i, asset := range single.Versions[0].Assets {
		if asset.ID != int64(21+i) || len(asset.Streams) != 1 || len(asset.Attachments) != 1 {
			t.Fatalf("wrong asset facts: %+v", asset)
		}
	}

	// Add a default edition sharing an asset with another version. Its
	// explicit part order overrides physical ownership and duplicate parts.
	if _, err := pool.Exec(ctx, `
		UPDATE catalog_items SET parental_rating=15, tags=ARRAY['Restricted'] WHERE id=2;
		INSERT INTO media_assets(id,library_id,rel_path,file_size,mtime_ns,status)
		VALUES (24,1,'fourth.mp4',321,4,'missing');
		INSERT INTO media_versions(id,item_id,label,is_default,duration_ms,primary_asset_id) VALUES (12,2,'alternate',true,2000,22);
		INSERT INTO playable_segments(version_id,part_index,asset_id,start_ms,end_ms)
		VALUES (12,0,22,0,1000),(12,1,24,0,1000),(12,2,22,1000,2000);
		INSERT INTO catalog_items(id,library_id,kind,title,sort_title) VALUES(4,1,'movie','Empty','empty')`); err != nil {
		t.Fatal(err)
	}
	service := catalog.NewService(repo)
	allowed := catalog.UserAccess{AllowedLibraries: map[int64]struct{}{1: {}}}
	limit := int16(14)
	check := func() []catalog.DeliveryAsset {
		t.Helper()
		for _, access := range []catalog.UserAccess{{}, {AllLibraries: true, MaxParentalRating: &limit}, {AllLibraries: true, BlockedTags: []string{" restricted "}}} {
			err := service.VisitDeliveryAssets(ctx, access, 2, func(catalog.DeliveryAsset) bool { t.Fatal("denied item reached visitor"); return false })
			if !errors.Is(err, catalog.ErrForbidden) {
				t.Fatalf("policy: %v", err)
			}
		}
		var got []catalog.DeliveryAsset
		if err := service.VisitDeliveryAssets(ctx, allowed, 2, func(a catalog.DeliveryAsset) bool { got = append(got, a); return true }); err != nil {
			t.Fatal(err)
		}
		return got
	}
	cold := check()
	full, err := service.GetDetailStatic(ctx, allowed, 2)
	if err != nil || len(full.Versions) != 2 || len(full.Versions[1].Assets[0].Streams) != 1 || len(full.Markers) != 2 {
		t.Fatalf("upgrade: %+v %v", full, err)
	}
	hot := check()
	if !reflect.DeepEqual(cold, hot) || len(cold) != 4 || !cold[0].IsDefault || cold[0].ID != 22 || cold[1].ID != 24 || cold[2].ID != 21 || cold[3].ID != 22 {
		t.Fatalf("cold=%+v hot=%+v", cold, hot)
	}
	if err := service.VisitDeliveryAssets(ctx, allowed, 4, func(catalog.DeliveryAsset) bool { t.Fatal("empty item returned asset"); return false }); err != nil {
		t.Fatal(err)
	}
	resolver := media.NewPGAssetResolver(pool, nil)
	route, err := resolver.ResolveDirectMeta(ctx, 22)
	if err != nil || route.RelPath != "second.mkv" || route.Video != nil || len(route.Attachments) != 0 {
		t.Fatalf("unexpected route %+v: %v", route, err)
	}
	meta, err := resolver.ResolveAssetMeta(ctx, 22)
	if err != nil || meta.ItemID != 2 || meta.Video == nil || len(meta.Attachments) != 1 || resolver.Stats().CachedItems != 1 {
		t.Fatalf("asset upgrade %+v: %v", meta, err)
	}
	if _, err := resolver.ResolveDirectMeta(ctx, 24); !errors.Is(err, media.ErrAssetNotFound) {
		t.Fatalf("missing asset %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE media_assets SET media_revision=2,rel_path='updated.mkv' WHERE id=22; UPDATE catalog_items SET tags=ARRAY['New'] WHERE id=2`); err != nil {
		t.Fatal(err)
	}
	resolver.InvalidateAsset(22)
	service.InvalidateDetail(2)
	if m, err := resolver.ResolveDirectMeta(ctx, 22); err != nil || m.MediaRevision != 2 || m.RelPath != "updated.mkv" {
		t.Fatalf("stale media %+v: %v", m, err)
	}
	if err := service.VisitDeliveryAssets(ctx, catalog.UserAccess{AllLibraries: true, BlockedTags: []string{"new"}}, 2, func(catalog.DeliveryAsset) bool { t.Fatal("stale tags"); return false }); !errors.Is(err, catalog.ErrForbidden) {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE libraries SET deleted_at=now() WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	service.InvalidateLibraryDetails(1)
	resolver.InvalidateLibrary(1)
	if _, err := resolver.ResolveDirectMeta(ctx, 22); !errors.Is(err, media.ErrAssetNotFound) {
		t.Fatalf("deleted library: %v", err)
	}
	if err := service.VisitDeliveryAssets(ctx, allowed, 2, func(catalog.DeliveryAsset) bool { return false }); !errors.Is(err, catalog.ErrNotFound) {
		t.Fatalf("deleted route: %v", err)
	}
	if _, err := service.GetDetailStatic(ctx, allowed, 2); !errors.Is(err, catalog.ErrNotFound) {
		t.Fatalf("deleted detail: %v", err)
	}
}
