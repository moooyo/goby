package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/compat/emby"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/kernel/idcodec"
	"github.com/moooyo/goby/internal/platform/search"
)

// Detect grid fallback even if PostgreSQL could return the same page.
type observedGrid struct {
	*search.Client
	queries, failures atomic.Int64
}

func (g *observedGrid) QueryGrid(ctx context.Context, q search.GridQuery) ([]search.Summary, int, error) {
	g.queries.Add(1)
	items, total, err := g.Client.QueryGrid(ctx, q)
	if err != nil {
		g.failures.Add(1)
	}
	return items, total, err
}

// TestPG17GridCost resets a disposable database. It checks the exact order,
// count and independent viewer state on every page, not only HTTP status.
func TestPG17GridCost(t *testing.T) {
	if os.Getenv("GOBY_RUN_GRID_COST") != "1" {
		t.Skip("requires disposable PG17 and local Tantivy")
	}
	size, err := strconv.Atoi(os.Getenv("GOBY_GRID_SIZE"))
	if err != nil || size < 512 || size > 1_000_000 {
		t.Fatal("GOBY_GRID_SIZE must be 512..1000000")
	}
	// Permute the title ordering without changing the insertion order. The
	// inverse lets us check every ID, including windows across segment edges.
	stride := int64(1)
	shuffled := os.Getenv("GOBY_GRID_SHUFFLE") == "1"
	if shuffled {
		stride = 15485863
	}
	inverse := new(big.Int).ModInverse(big.NewInt(stride), big.NewInt(int64(size)))
	if inverse == nil {
		t.Fatal("non-invertible grid permutation")
	}
	idAt := func(offset int) int64 { return int64(offset)*inverse.Int64()%int64(size) + 1 }
	firstPage := make([]int64, 24)
	for i := range firstPage {
		firstPage[i] = idAt(i)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
	defer cancel()
	pool := resetCleanRoomDB(t, ctx, requirePG17TestURL(t))
	defer pool.Close()
	const workers = 32
	var sessions [workers]string
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := pool.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	exec(`INSERT INTO libraries(id,name,kind,storage_uri) VALUES (1,'Grid','movie','file:///tmp/grid')`)
	for lo := 1; lo <= size; lo += 20000 {
		hi := min(size, lo+19999)
		exec(`INSERT INTO users (id,username,password_hash,role) SELECT n,'viewer-'||n,'unused','user' FROM generate_series($1::int,$2::int) n`, lo, hi)
		exec(`INSERT INTO catalog_items (id,library_id,kind,title,sort_title,release_year) SELECT n,1,'movie','Movie '||n,lpad((((n-1)*$3::bigint)%$4::bigint+1)::text,8,'0'),1990+n%30 FROM generate_series($1::int,$2::int) n`, lo, hi, stride, size)
	}
	exec(`INSERT INTO library_item_counts(library_id,kind,item_count) VALUES (1,'movie',$1)`, size)
	exec(`INSERT INTO user_library_grants (user_id,library_id) SELECT id,1 FROM users WHERE id <= $1`, workers)
	front := make([]int64, 480)
	for i := range front {
		front[i] = idAt(i)
	}
	exec(`INSERT INTO user_item_state(user_id,item_id,favorite,watched,position_ms) SELECT u,i,true,false,u*1000 FROM generate_series(1,$1::int) u CROSS JOIN unnest($2::bigint[]) i WHERE (u+i)%7=0`, workers, front)
	for i := range sessions {
		sessions[i] = rand.Text()
		exec(`INSERT INTO auth_sessions(user_id,device_id,token_hash,protocol,expires_at) VALUES ($1,$2,$3,'emby',now()+interval '1 day')`, i+1, fmt.Sprint(i), sha256Bytes([]byte(sessions[i])))
	}
	exec(`ANALYZE users, catalog_items, user_item_state, user_library_grants`)
	repo := catalog.NewPGRepository(pool)
	auth := identity.NewService(identity.NewPGRepository(pool), nil)
	defer auth.Close()
	dir := t.TempDir()
	candidate := requireTantivyBin(t)
	reference := os.Getenv("GOBY_GRID_REFERENCE_BIN")
	arms := []string{reference, candidate, candidate, reference, reference, candidate}
	if reference == "" {
		reference = candidate
		arms = []string{candidate}
	}
	start := func(bin string) *search.Client {
		c := search.NewClient(search.Config{BinPath: bin, IndexDir: dir, WriterHeapMB: 64, ReadThreads: 4})
		if err := c.Start(ctx); err != nil {
			t.Fatal(err)
		}
		return c
	}
	func() {
		c := start(reference)
		defer c.Close(context.Background())
		syncer := catalog.NewSearchSyncer(repo, c, nil, catalog.SearchSyncerConfig{BatchSize: 2000})
		end := benchCPUPhase(t, "build")
		now := time.Now()
		n, err := syncer.FullRebuild(ctx)
		end()
		if err != nil || n != size {
			t.Fatalf("index: %d/%d: %v", n, size, err)
		}
		t.Logf("GRID indexed=%d users=%d build=%s", n, size, time.Since(now))
	}()
	for i, bin := range arms {
		label := fmt.Sprintf("%d-%d", size, i)
		t.Run(label, func(t *testing.T) {
			c := start(bin)
			defer c.Close(context.Background())
			q := search.GridQuery{Access: search.AccessFilter{AllowedLibraryIDs: []int64{1}}, LibraryIDs: []int64{1}, Kinds: []string{"movie"}, SortBy: "sort_title", Limit: 24}
			phases := []string{"adjacent", "deep", "varied"}
			if shuffled {
				phases = []string{"varied", "deep", "adjacent"}
			}
			for _, phase := range phases {
				if size < 10000 && phase == "deep" {
					continue
				}
				attempts := 24
				if size >= 500000 {
					attempts = 12
				}
				end := benchCPUPhase(t, label+"-"+phase)
				now := time.Now()
				for j := range attempts {
					switch phase {
					case "adjacent":
						q.Offset = (j % 20) * 24
					case "deep":
						q.Offset = size/2 + j*24
					case "varied":
						q.Offset = (j * 15485863) % (size - 24)
					}
					page, total, err := c.QueryGrid(ctx, q)
					if err != nil || total != size || len(page) != 24 {
						t.Fatalf("%s offset=%d total=%d count=%d: %v", phase, q.Offset, total, len(page), err)
					}
					for k, it := range page {
						if it.ID != idAt(q.Offset+k) {
							t.Fatalf("%s offset=%d item %d: %d", phase, q.Offset, k, it.ID)
						}
					}
				}
				end()
				t.Logf("GRID phase=%s-%s n=%d wall_ms=%d", label, phase, attempts, time.Since(now).Milliseconds())
				if data, err := os.ReadFile("/sys/fs/cgroup/memory.stat"); err == nil {
					for line := range strings.SplitSeq(string(data), "\n") {
						if strings.HasPrefix(line, "anon ") {
							t.Logf("GRID_MEMORY phase=%s-%s %s", label, phase, line)
							break
						}
					}
				}
			}
			// Cold process for the HTTP phase: the raw grid cases above must
			// not seed the measured route's page or deep rank caches.
			if err := c.Close(ctx); err != nil {
				t.Fatal(err)
			}
			observed := &observedGrid{Client: start(bin)}
			defer observed.Close(context.Background())
			observed.SetReady(true)
			svc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), repo)
			svc.SetSearchEngine(observed)
			adapter := emby.NewAdapter(emby.Config{Identity: auth, Catalog: svc})
			defer adapter.Close()
			handler := adapter.Handler()
			check := func(w, offset int) error {
				path := fmt.Sprintf("/emby/Users/%s/Items?Recursive=true&IncludeItemTypes=Movie&SortBy=SortName&SortOrder=Ascending&StartIndex=%d&Limit=24", idcodec.EncodeHex32(int64(w+1)), offset)
				req := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
				req.Header.Set("X-Emby-Token", sessions[w])
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				var result struct {
					TotalRecordCount int
					Items            []struct {
						ID       string
						UserData struct {
							IsFavorite            bool
							PlaybackPositionTicks int64
						}
					}
				}
				if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &result) != nil || len(result.Items) != 24 || result.TotalRecordCount != size {
					return fmt.Errorf("status=%d count=%d total=%d", rec.Code, len(result.Items), result.TotalRecordCount)
				}
				for j, it := range result.Items {
					id := int(idAt(offset + j))
					fav := (w+1+id)%7 == 0
					var ticks int64
					if fav {
						ticks = int64(w+1) * 10_000_000
					}
					if it.ID != idcodec.EncodeHex32(int64(id)) || it.UserData.IsFavorite != fav || it.UserData.PlaybackPositionTicks != ticks {
						return fmt.Errorf("wrong item or viewer state: viewer=%d id=%d", w+1, id)
					}
				}
				return nil
			}
			for w := range workers {
				if err := check(w, 0); err != nil {
					t.Fatal(err)
				}
			}
			attempts := 32
			if size >= 100000 {
				attempts = 8
			}
			lats := make([]int64, workers*attempts)
			var wg sync.WaitGroup
			end := benchCPUPhase(t, label+"-http")
			now := time.Now()
			for w := range workers {
				wg.Go(func() {
					for j := range attempts {
						t0 := time.Now()
						if err := check(w, ((w+j)%20)*24); err != nil {
							t.Error(err)
							return
						}
						lats[w*attempts+j] = time.Since(t0).Microseconds()
					}
				})
			}
			wg.Wait()
			elapsed := time.Since(now)
			end()
			if observed.queries.Load() != int64(len(lats)+workers) || observed.failures.Load() != 0 {
				t.Fatalf("unexpected search routing: queries=%d failures=%d", observed.queries.Load(), observed.failures.Load())
			}
			slices.Sort(lats)
			t.Logf("GRID phase=%s-http n=%d wall_ms=%d rps=%.1f p99_us=%d", label, len(lats), elapsed.Milliseconds(), float64(len(lats))/elapsed.Seconds(), lats[len(lats)*99/100])
			// Warm pages must not freeze PostgreSQL changes or mask a recent
			// per-viewer progress overlay. These checks run outside timing.
			for w := range workers {
				uid := int64(w + 1)
				exec(`UPDATE user_item_state SET position_ms=position_ms+1 WHERE user_id=$1 AND item_id = ANY($2::bigint[])`, uid, firstPage)
				loaded, total, err := svc.BrowseLibrary(ctx, catalog.UserAccess{AllLibraries: true, UserID: uid}, 1, catalog.KindMovie, catalog.SortBySortTitle, false, 0, 24)
				if err != nil || total != size || len(loaded) != 24 {
					t.Fatalf("refresh: %d %v", total, err)
				}
				for j, item := range loaded {
					var want int64
					if (uid+item.ID)%7 == 0 {
						want = uid*1000 + 1
					}
					if item.ID != firstPage[j] || item.UserState.PositionMS != want {
						t.Fatal("stale or cross-user PostgreSQL overlay")
					}
				}
				exec(`UPDATE user_item_state SET position_ms=position_ms-1 WHERE user_id=$1 AND item_id = ANY($2::bigint[])`, uid, firstPage)
				svc.ApplyProgressDelta(uid, firstPage[0], uid*5000, 10000)
			}
			for w := range workers {
				uid := int64(w + 1)
				loaded, _, err := svc.BrowseLibrary(ctx, catalog.UserAccess{AllLibraries: true, UserID: uid}, 1, catalog.KindMovie, catalog.SortBySortTitle, false, 0, 24)
				if err != nil || len(loaded) != 24 || loaded[0].ID != firstPage[0] || loaded[0].UserState.PositionMS != uid*5000 {
					t.Fatalf("progress overlay for viewer %d: %v", uid, err)
				}
			}
		})
		if t.Failed() {
			return
		}
	}
}
