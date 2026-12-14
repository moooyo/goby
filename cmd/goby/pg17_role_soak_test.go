package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/pg"
)

// TestPG17RoleSoak owns and resets a private disposable database. Exercise
// committed catalog changes and two independently running delivery nodes,
// including a controlled node departure and refill. Never use real media.
func TestPG17RoleSoak(t *testing.T) {
	raw := os.Getenv("GOBY_ROLE_SOAK")
	if raw == "" {
		t.Skip("set GOBY_ROLE_SOAK to a duration, e.g. 30s or 24h")
	}
	duration, err := time.ParseDuration(raw)
	if err != nil || duration < 5*time.Second || duration > 72*time.Hour {
		t.Fatal("GOBY_ROLE_SOAK must be 5s..72h")
	}
	dsn := requirePG17TestURL(t)
	ctx, cancel := context.WithTimeout(t.Context(), duration+2*time.Minute)
	defer cancel()
	db := resetCleanRoomDB(t, ctx, dsn)
	defer db.Close()
	viewers := 64
	if raw := os.Getenv("GOBY_ROLE_VIEWERS"); raw != "" {
		viewers, err = strconv.Atoi(raw)
		if err != nil || viewers < 2 || viewers > 1024 {
			t.Fatal("GOBY_ROLE_VIEWERS must be 2..1024")
		}
	}
	const block = 64 << 10
	const size = int64(1<<40) + 313
	root := t.TempDir()
	cas := t.TempDir()
	file, err := os.Create(filepath.Join(root, "sparse.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := file.Truncate(size); err != nil {
		t.Fatal(err)
	}
	expected := make([][]byte, viewers)
	offsets := make([]int64, viewers)
	for i := range viewers {
		off := size - block - int64(i)*((1<<40)/int64(viewers))
		offsets[i] = off
		data := bytes.Repeat([]byte{byte(i + 1)}, block)
		binary.BigEndian.PutUint64(data, uint64(off))
		expected[i] = data
		if _, err := file.WriteAt(data, off); err != nil {
			t.Fatal(err)
		}
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO libraries(id,name,kind,storage_uri) VALUES(1,'Sparse','movie',$1)`, root)
	exec(`INSERT INTO catalog_items(id,library_id,kind,title,sort_title) VALUES(1,1,'movie','initial','initial');
 INSERT INTO media_versions(id,item_id,is_default) VALUES(1,1,true)`)
	exec(`INSERT INTO users(id,username,password_hash,role) SELECT i,'soak-'||i,'unused','user' FROM generate_series(1,$1::int)i`, viewers)
	exec(`INSERT INTO user_library_grants(user_id,library_id) SELECT id,1 FROM users`)
	exec(`INSERT INTO media_assets(id,version_id,library_id,rel_path,file_size,mtime_ns,container,duration_ms) VALUES(1,1,1,'sparse.mp4',$1,1,'mp4',5000)`, size)
	secret, worker := rand.Text()+rand.Text(), rand.Text()+rand.Text()
	type replica struct {
		n      *Node
		server *httptest.Server
	}
	start := func(name string, role nodeRole) replica {
		t.Helper()
		n, err := NewPGNode(ctx, Config{NodeID: name, Role: role, DatabaseURL: dsn, SearchBin: requireTantivyBin(t), SearchIndexDir: t.TempDir(), BlobDir: cas, MediaRoot: root, TicketSecret: secret, WorkerSharedSecret: worker, PGForegroundConns: 6, PGBackgroundConns: 5, SegCacheMaxMB: 8, LogLevel: "warn"})
		if err != nil {
			t.Fatal(err)
		}
		if err := n.Start(ctx); err != nil {
			n.Close(context.Background())
			t.Fatal(err)
		}
		return replica{n, httptest.NewServer(n.Handler())}
	}
	closeNode := func(r replica) {
		if r.n == nil {
			return
		}
		r.server.Close()
		end, done := context.WithTimeout(context.Background(), 15*time.Second)
		defer done()
		if err := r.n.Close(end); err != nil {
			t.Error(err)
		}
	}
	api := start("api", roleAPI)
	defer closeNode(api)
	nodes := [2]replica{}
	defer func() {
		for _, r := range nodes {
			closeNode(r)
		}
	}()
	nodes[0] = start("edge-a", roleDelivery)
	nodes[1] = start("edge-b", roleDelivery)
	urls := make([]string, viewers)
	var renew time.Time
	client := &http.Client{Transport: &http.Transport{MaxIdleConns: 2 * viewers, MaxIdleConnsPerHost: viewers}, Timeout: 10 * time.Second}
	defer client.CloseIdleConnections()
	buffers := make([][]byte, viewers)
	for i := range buffers {
		buffers[i] = make([]byte, block+1)
	}
	begin := time.Now()
	until := begin.Add(duration)
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	var rounds, changes, departures int
	var lastChange, lastSample time.Time
	for time.Now().Before(until) {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-tick.C:
		}
		if time.Now().After(renew) {
			for i := range viewers {
				id := int64(i + 1)
				tok, prefix, err := api.n.MediaPlane().MintAssetTicket(ticket.Claims{UserID: id, SessionID: id, PlaybackID: id, AssetID: 1, AuthGen: 1, PolicyVersion: 1, AllowDirect: true, MediaRevision: 1}, time.Minute)
				if err != nil {
					t.Fatal(err)
				}
				urls[i] = prefix + "direct?ticket=" + tok
			}
			renew = time.Now().Add(30 * time.Second)
		}
		if rounds == 10 || rounds > 0 && rounds%9000 == 0 && time.Until(until) > 3*time.Second {
			closeNode(nodes[1])
			nodes[1] = replica{}
			departures++
		}
		if nodes[1].n == nil && (rounds == 20 || rounds > 9000 && rounds%9000 == 10) {
			nodes[1] = start("edge-b", roleDelivery)
		}
		if time.Since(lastChange) >= time.Second {
			changes++
			title := fmt.Sprintf("Title%08d", changes)
			tx, err := db.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			_, err = tx.Exec(ctx, `UPDATE catalog_items SET title=$1,sort_title=$1 WHERE id=1`, title)
			if err == nil {
				err = pg.RecordSearchOutboxTx(ctx, tx, pg.SearchOutboxUpsert, 1, []int64{1})
			}
			if err != nil {
				tx.Rollback(ctx)
				t.Fatal(err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			lastChange = time.Now()
		}
		var wg sync.WaitGroup
		for i := range viewers {
			wg.Go(func() {
				r := nodes[i%2]
				if r.n == nil {
					r = nodes[0]
				}
				j := (rounds*19 + i) % viewers
				if err := checkHTTPRange(ctx, client, r.server.URL+urls[i], "", expected[j], buffers[i], int(offsets[j]), int(size)); err != nil {
					t.Errorf("range %d: %v", i, err)
				}
			})
		}
		wg.Wait()
		if t.Failed() {
			t.FailNow()
		}
		rounds++
		if time.Since(lastSample) >= time.Minute {
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			lastSample = time.Now()
			t.Logf("SOAK rounds=%d heap_bytes=%d goroutines=%d", rounds, m.HeapAlloc, runtime.NumGoroutine())
		}
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		q := fmt.Sprintf("Title%08d", changes)
		hits, err := api.n.Catalog().Search(ctx, catalog.UserAccess{AllLibraries: true}, q, nil, 10)
		if err == nil && len(hits) == 1 && hits[0].Title == q {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("last catalog update not visible: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if departures == 0 || nodes[1].n == nil {
		t.Fatal("node restart not exercised")
	}
	t.Logf("SOAK elapsed=%s viewers=%d ranges=%d changes=%d restarts=%d", time.Since(begin), viewers, rounds*viewers, changes, departures)
}
