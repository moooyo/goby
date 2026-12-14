package main

import (
	"reflect"
	"testing"

	"github.com/moooyo/goby/internal/core/catalog"
)

func TestPG17DeliveryPointAndBatchParity(t *testing.T) {
	ctx := t.Context()
	pool := resetCleanRoomDB(t, ctx, requirePG17TestURL(t))
	defer pool.Close()
	// Asset 21 is both direct and referenced by two parts; 22 is reachable
	// through a part only. Neither path should duplicate stream facts.
	_, err := pool.Exec(ctx, `
        INSERT INTO libraries(id,name,kind,storage_uri) VALUES (1,'Demo','movie','file:///tmp/demo');
        INSERT INTO catalog_items(id,library_id,kind,canonical_key,title,sort_title)
          VALUES (2,1,'movie','movie:one','One','one'), (3,1,'movie','movie:two','Two','two');
        INSERT INTO media_versions(id,item_id) VALUES (10,2),(11,3);
        INSERT INTO media_assets(id,version_id,part_index,library_id,rel_path,file_size,mtime_ns)
          VALUES (21,10,0,1,'first.mkv',123,0),(22,NULL,1,1,'second.mkv',123,0),(23,11,0,1,'unrelated.mkv',123,0);
        INSERT INTO playable_segments(version_id,part_index,asset_id,start_ms,end_ms)
          VALUES (10,0,21,0,1000),(10,1,21,1000,2000),(10,2,22,0,1000);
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
}
