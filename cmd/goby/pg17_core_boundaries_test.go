package main

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/kernel/metacodec"
)

func TestPG17CoreBoundaries(t *testing.T) {
	ctx := t.Context()
	db := resetCleanRoomDB(t, ctx, requirePG17TestURL(t))
	defer db.Close()
	exec := func(t *testing.T, sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("export takeover", func(t *testing.T) {
		q := jobs.NewPGQueue(db)
		kind := jobs.KindMetadataExport
		id, ok, err := q.Enqueue(ctx, jobs.EnqueueRequest{Kind: kind, ResourceKey: "export", Payload: map[string]int{"library_id": 1}, MaxAttempts: 3})
		if err != nil || !ok {
			t.Fatal(err)
		}
		claim := func(owner string) *jobs.Job {
			t.Helper()
			j, err := q.ClaimNext(ctx, owner, []string{kind}, time.Minute)
			if err != nil || j == nil || j.ID != id {
				t.Fatalf("claim: %+v %v", j, err)
			}
			return j
		}
		old := claim("first")
		exec(t, `UPDATE jobs SET lease_until=now()-interval '1 second' WHERE id=$1`, id)
		if err := q.ExtendLease(ctx, id, old.LeaseOwner, time.Minute); !errors.Is(err, jobs.ErrLeaseLost) {
			t.Fatalf("expired renewal: %v", err)
		}
		if err := q.Complete(ctx, id, old.LeaseOwner); !errors.Is(err, jobs.ErrLeaseLost) {
			t.Fatalf("expired completion: %v", err)
		}
		if err := q.Release(ctx, id, old.LeaseOwner); !errors.Is(err, jobs.ErrLeaseLost) {
			t.Fatalf("expired release: %v", err)
		}
		if err := q.Fail(ctx, id, old.LeaseOwner, "expired", 0); !errors.Is(err, jobs.ErrLeaseLost) {
			t.Fatalf("expired failure: %v", err)
		}
		stale := func() {
			t.Helper()
			if err := q.CompleteWithResult(ctx, id, old.LeaseOwner, json.RawMessage(`{"blob_key":"old"}`)); !errors.Is(err, jobs.ErrLeaseLost) {
				t.Fatalf("stale result: %v", err)
			}
		}
		stale()
		if n, err := q.ReclaimExpired(ctx); err != nil || n != 1 {
			t.Fatalf("reclaim: %d %v", n, err)
		}
		fresh := claim("second")
		if string(fresh.Payload) != string(old.Payload) {
			t.Fatal("attempt replaced input before completion")
		}
		stale()
		if err := q.CompleteWithResult(ctx, id, fresh.LeaseOwner, json.RawMessage(`{"blob_key":"new"}`)); err != nil {
			t.Fatal(err)
		}
		stale()
		var done bool
		if err := db.QueryRow(ctx, `SELECT state='done' AND lease_owner='' AND lease_until IS NULL AND payload->>'blob_key'='new' FROM jobs WHERE id=$1`, id).Scan(&done); err != nil || !done {
			t.Fatalf("terminal result: %v %v", done, err)
		}
	})
	exec(t, `INSERT INTO libraries(id,name,kind,storage_uri) VALUES(1,'Test','movie','file:///tmp/demo');
		INSERT INTO users(id,username,password_hash,role) VALUES(1,'one','unused','user'),(2,'two','unused','user');
		INSERT INTO catalog_items(id,library_id,kind,title,sort_title,parental_rating) VALUES(1,1,'movie','Title','title',15);
		INSERT INTO catalog_metadata(item_id,overview,tags,external_ids) VALUES(1,'Description',ARRAY['blocked'],'{"provider":"demo"}');
		INSERT INTO media_versions(id,item_id,is_default) VALUES(1,1,true);
		INSERT INTO media_assets(id,version_id,library_id,rel_path,file_size,mtime_ns,duration_ms) VALUES(1,1,1,'first.mp4',123,1,5000),(2,NULL,1,'next.mp4',123,1,6000);
		INSERT INTO playable_segments(version_id,part_index,asset_id,start_ms,end_ms) VALUES(1,0,1,0,5000),(1,1,2,0,6000);
		INSERT INTO media_streams(asset_id,stream_index,kind,codec) SELECT id,0,'video','h264' FROM media_assets;
		INSERT INTO media_attachments(asset_id,filename,blob_key) VALUES(2,'face.ttf','test');
		INSERT INTO media_markers(asset_id,kind,start_ms,end_ms) VALUES(2,'chapter',200,300);
		INSERT INTO user_item_state(user_id,item_id,position_ms) VALUES(1,1,5500),(2,1,2200)`)
	svc := catalog.NewService(nil, catalog.NewPGRepository(db))
	user := catalog.UserAccess{AllLibraries: true, UserID: 1}
	deny := catalog.UserAccess{AllLibraries: true, BlockedTags: []string{"BLOCKED"}}
	if err := svc.CheckItemAccess(ctx, deny, 1); !errors.Is(err, catalog.ErrForbidden) {
		t.Fatalf("cold route policy: %v", err)
	}
	if err := svc.CheckItemAccess(ctx, user, 1); err != nil {
		t.Fatal(err)
	}
	checkParts := func(d *catalog.ItemDetail, err error) {
		t.Helper()
		if err != nil || d == nil || len(d.Tags) != 1 || d.Tags[0] != "blocked" || len(d.Versions) != 1 || len(d.Versions[0].Assets) != 2 || len(d.Versions[0].Segments) != 2 || d.DurationMS != 11000 {
			t.Fatalf("multipart: %+v %v", d, err)
		}
		if streams := d.Versions[0].Assets[1].Streams; len(streams) != 1 || streams[0].Codec != "h264" {
			t.Fatalf("part streams: %+v", streams)
		}
	}
	sources, err := svc.PlaybackSources(ctx, user, 1)
	checkParts(sources, err)
	if len(sources.Markers) > 0 || len(sources.Versions[0].Assets[1].Attachments) > 0 || sources.Overview != "" {
		t.Fatalf("source projection: %+v %v", sources, err)
	}
	sources.Versions[0].Assets[1].Streams[0].Codec = "mutated"
	sources.Tags[0] = "mutated"
	if _, err := svc.PlaybackSources(ctx, deny, 1); !errors.Is(err, catalog.ErrForbidden) {
		t.Fatalf("cached access: %v", err)
	}
	presentation, err := svc.Presentation(ctx, user, 1, true)
	checkParts(presentation, err)
	if presentation.UserState.PositionMS != 5500 || len(presentation.Markers) != 1 || len(presentation.Versions[0].Assets[1].Attachments) != 1 || presentation.Overview != "" {
		t.Fatalf("presentation: %+v %v", presentation, err)
	}
	user.UserID = 2
	other, err := svc.Presentation(ctx, user, 1, true)
	if err != nil || other.UserState.PositionMS != 2200 {
		t.Fatalf("viewer overlay: %+v %v", other, err)
	}
	full, err := svc.GetDetailStatic(ctx, user, 1)
	if err != nil || full.Overview != "Description" || full.ExternalIDs["provider"] != "demo" || full.UserState.PositionMS != 0 || !reflect.DeepEqual(full.Versions, presentation.Versions) || !reflect.DeepEqual(full.Markers, presentation.Markers) {
		t.Fatalf("full hydration: %+v %v", full, err)
	}
	warm, err := svc.PlaybackSources(ctx, user, 1)
	checkParts(warm, err)
	if warm.Overview != "" || len(warm.Markers) != 0 || len(warm.Versions[0].Assets[1].Attachments) != 0 {
		t.Fatalf("warm projection: %+v %v", warm, err)
	}

	t.Run("shared entity rename", func(t *testing.T) {
		exec(t, `INSERT INTO libraries(id,name,kind,storage_uri) VALUES(2,'Second','movie','file:///tmp/second');
		INSERT INTO catalog_items(id,library_id,kind,title,sort_title) VALUES(2,2,'movie','Second','second'),(3,1,'movie','Third','third')`)
		r := metadata.NewPGRepository(db)
		setName := func(id int64, name string) {
			t.Helper()
			_, err := r.Update(ctx, id, func(existing metadata.StoredMetadata, _ bool) (metacodec.CanonicalMetadata, []string, error) {
				doc := existing.Canonical
				doc.Entities = []metacodec.EntityRef{{Kind: metacodec.EntityPerson, Name: name, Role: "Director"}}
				return doc, existing.LockedFields, nil
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		setName(2, "example")
		setName(3, "example")
		var before int64
		if err := db.QueryRow(ctx, `SELECT max(seq) FROM search_outbox`).Scan(&before); err != nil {
			t.Fatal(err)
		}
		setName(1, "Example")
		var scoped bool
		if err := db.QueryRow(ctx, `SELECT count(*)=2 AND bool_or(library_id=1 AND item_ids=ARRAY[1,3]::bigint[]) AND bool_or(library_id=2 AND item_ids=ARRAY[2]::bigint[]) FROM search_outbox WHERE op=1 AND seq>$1`, before).Scan(&scoped); err != nil || !scoped {
			t.Fatalf("rename scopes: %v %v", scoped, err)
		}
	})
}
