package main

import (
	"context"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/pg"
)

func TestNodeRolePlacement(t *testing.T) {
	if r := (Config{}).withDefaults().Role; r != roleAll {
		t.Fatal(r)
	}
	if err := (Config{Role: "unknown"}).withDefaults().Validate(); err == nil || !strings.Contains(err.Error(), "GOBY_NODE_ROLE") {
		t.Fatalf("invalid role: %v", err)
	}
	for _, kind := range []string{jobs.KindBlobGC, jobs.KindBuildMediaIndex, jobs.KindLibraryScan, jobs.KindSidecarImport, jobs.KindMetadataScrape, jobs.KindMetadataExport, jobs.KindMediaAnalysis, jobs.KindSubtitleExtract} {
		if roleIngest.acceptsJob(kind) == roleMaintenance.acceptsJob(kind) || !roleAll.acceptsJob(kind) || roleAPI.acceptsJob(kind) || roleDelivery.acceptsJob(kind) || roleIndex.acceptsJob(kind) {
			t.Fatal(kind)
		}
	}
	for _, role := range []nodeRole{roleAPI, roleIndex, roleDelivery, roleIngest, roleMaintenance, roleAll} {
		h := role.routes(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
		for path, want := range map[string]bool{"/healthz": true, "/api/v1/search": role.projectsSearch(), "/api/v1/libraries/3/items": role.projectsSearch(), "/media/v1/assets/1/direct": role.api() || role == roleDelivery, "/admin/v1/debug/pprof/": role.api(), "/api/v1/home": role.api(), "/emby/Items": role.api()} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
			if (rec.Code == 204) != want {
				t.Fatalf("%s %s: %d", role, path, rec.Code)
			}
		}
	}
}

// The test owns its entire temporary database. Claim work on separate nodes,
// deliver signed bytes without a local index and query a dedicated projector.
func TestPG17RolePlacement(t *testing.T) {
	dsn := requirePG17TestURL(t)
	searchBin := requireTantivyBin(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	db := resetCleanRoomDB(t, ctx, dsn)
	defer db.Close()
	root := t.TempDir()
	cas := t.TempDir()
	secret, worker := rand.Text()+rand.Text(), rand.Text()+rand.Text()
	if err := os.WriteFile(filepath.Join(root, "demo.mp4"), []byte("hello-media"), 0600); err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO libraries(id,name,kind,storage_uri) VALUES(1,'Movies','movie',$1)`, root)
	exec(`INSERT INTO catalog_items(id,library_id,kind,title,sort_title) VALUES(1,1,'movie','Northwind','northwind');
 INSERT INTO media_versions(id,item_id,is_default) VALUES(1,1,true);
 INSERT INTO media_assets(id,version_id,library_id,rel_path,file_size,mtime_ns,container,duration_ms) VALUES(1,1,1,'demo.mp4',11,1,'mp4',5000);
 INSERT INTO users(id,username,password_hash,role) VALUES(1,'viewer','unused','user')`)
	type claim struct {
		role nodeRole
		kind string
	}
	claims := make(chan claim, 8)
	start := func(role nodeRole) *Node {
		t.Helper()
		n, err := NewPGNode(ctx, Config{Role: role, NodeID: string(role), DatabaseURL: dsn, MediaRoot: root, BlobDir: cas, SearchIndexDir: t.TempDir(), SearchBin: searchBin, TicketSecret: secret, WorkerSharedSecret: worker, SegCacheMaxMB: 8, PGForegroundConns: 4, PGBackgroundConns: 5, LogLevel: "warn"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := n.Close(context.Background()); err != nil {
				t.Error(err)
			}
		})
		if (n.searchRuntime.Client != nil) != role.projectsSearch() {
			t.Fatalf("wrong search placement %s", role)
		}
		for _, kind := range []string{jobs.KindLibraryScan, jobs.KindMetadataExport} {
			n.Jobs().Register(kind, func(_ context.Context, j jobs.Job) error { claims <- claim{role, j.Kind}; return nil })
		}
		if err := n.Start(ctx); err != nil {
			t.Fatalf("start %s: %v", role, err)
		}
		return n
	}
	api := start(roleAPI)
	delivery := start(roleDelivery)
	index := start(roleIndex)
	for _, kind := range []string{jobs.KindLibraryScan, jobs.KindMetadataExport} {
		if _, ok, err := api.Jobs().Enqueue(ctx, jobs.EnqueueRequest{Kind: kind, ResourceKey: kind}); err != nil || !ok {
			t.Fatalf("enqueue: %v %v", ok, err)
		}
	}
	start(roleIngest)
	start(roleMaintenance)
	seen := map[string]bool{}
	for range 2 {
		select {
		case got := <-claims:
			if !got.role.acceptsJob(got.kind) || seen[got.kind] {
				t.Fatalf("unexpected claim %+v", got)
			}
			seen[got.kind] = true
		case <-time.After(5 * time.Second):
			t.Fatal("role did not claim work")
		}
	}
	tok, prefix, err := api.MediaPlane().MintAssetTicket(ticket.Claims{UserID: 1, SessionID: 2, PlaybackID: 3, AssetID: 1, AuthGen: 1, PolicyVersion: 1, AllowDirect: true, MediaRevision: 1}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	read := func() int {
		r := httptest.NewRequest("GET", prefix+"direct?ticket="+tok, nil)
		r.Header.Set("Range", "bytes=6-10")
		w := httptest.NewRecorder()
		delivery.Handler().ServeHTTP(w, r)
		if w.Code == 206 && w.Body.String() != "media" {
			t.Fatal("incorrect bytes")
		}
		return w.Code
	}
	if code := read(); code != 206 {
		t.Fatalf("delivery status: %d", code)
	}
	wait := func(fn func() bool) {
		t.Helper()
		until := time.Now().Add(12 * time.Second)
		for !fn() {
			if time.Now().After(until) {
				t.Fatal("projection timed out")
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	search := func(q string) bool {
		if !index.searchRuntime.Status().SearchReady {
			return false
		}
		hits, err := index.Catalog().Search(ctx, catalog.UserAccess{AllLibraries: true}, q, nil, 10)
		return err == nil && len(hits) == 1 && hits[0].ID == 1
	}
	wait(func() bool { return search("Northwind") })
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `UPDATE catalog_items SET title='Southwind',sort_title='southwind' WHERE id=1; UPDATE media_assets SET media_revision=2 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if err := pg.RecordCatalogOutboxTx(ctx, tx, pg.CatalogOutboxRecord{Op: pg.SearchOutboxUpsert, LibraryID: 1, ItemIDs: []int64{1}, AssetIDs: []int64{1}}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	wait(func() bool { return search("Southwind") })
	wait(func() bool { return read() == http.StatusForbidden })
}

func TestNodeBudgetConfig(t *testing.T) {
	env := map[string]string{"GOBY_NODE_ROLE": "delivery", "GOBY_ORIGIN_INFLIGHT_MB": "8", "GOBY_ORIGIN_REQUESTS": "3", "GOBY_REMUX_INFLIGHT_MB": "24"}
	get := func(key string) string { return env[key] }
	c, err := LoadConfig(get)
	if err != nil || c.Role != roleDelivery || c.OriginInFlightMB != 8 || c.OriginRequests != 3 || c.RemuxInFlightMB != 24 {
		t.Fatalf("media config: %v", err)
	}
	for k, v := range env {
		env[k] = "-2"
		if _, err := LoadConfig(get); err == nil {
			t.Errorf("accepted invalid %s", k)
		}
		env[k] = v
	}
}
