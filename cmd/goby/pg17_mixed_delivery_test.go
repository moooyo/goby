package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/kernel/idcodec"
	"github.com/moooyo/goby/internal/platform/search"
)

// Only run against an isolated cluster: the public schema is reset. Use a
// locally generated MPEG-4/AAC fixture, never a production media directory.
func TestPG17MixedDelivery(t *testing.T) {
	if os.Getenv("GOBY_RUN_MIXED_DELIVERY") != "1" {
		t.Skip("requires disposable PG17, local MP4 and Tantivy")
	}
	size, err := strconv.Atoi(os.Getenv("GOBY_MIXED_ITEMS"))
	if err != nil || size < 10000 || size > 1000000 {
		t.Fatal("expected 10000..1000000 catalog items")
	}
	const viewers, rounds, block = 128, 6, 64 << 10
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Minute)
	defer cancel()
	bin := requireTantivyBin(t)
	media, err := os.ReadFile(os.Getenv("GOBY_MIXED_MP4"))
	if err != nil || len(media) < 64*block || string(media[4:8]) != "ftyp" {
		t.Fatalf("expected a generated MP4 of at least 4 MiB: %v", err)
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "movie.mp4"), media, 0600); err != nil {
		t.Fatal(err)
	}
	dsn := requirePG17TestURL(t)
	db := resetCleanRoomDB(t, ctx, dsn)
	defer db.Close()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO libraries(id,name,kind,storage_uri) VALUES(1,'Test','movie',$1)`, root)
	for low := 1; low <= size; low += 20000 {
		exec(`INSERT INTO catalog_items(id,library_id,kind,title,sort_title)
			SELECT i,1,'movie','Movie '||i,lpad(i::text,8,'0') FROM generate_series($1::int,$2::int) i`, low, min(size, low+19999))
	}
	exec(`INSERT INTO library_item_counts(library_id,kind,item_count) VALUES(1,'movie',$1)`, size)
	exec(`INSERT INTO media_versions(id,item_id,is_default) VALUES(1,1,true)`)
	exec(`INSERT INTO media_assets(id,version_id,library_id,rel_path,file_size,mtime_ns,container,duration_ms,probe_source)
		VALUES(1,1,1,'movie.mp4',$1,1,'mp4',96000,'rust')`, len(media))
	exec(`INSERT INTO media_streams(asset_id,stream_index,kind,codec,width,height,channels) VALUES
		(1,0,'video','mpeg4',640,360,0),(1,1,'audio','aac',0,0,1)`)
	exec(`INSERT INTO users(id,username,password_hash,role,max_active_sessions,allow_transcode)
		SELECT i,'viewer-'||i,'unused','user',1,false FROM generate_series(1,$1::int)i`, viewers)
	exec(`INSERT INTO user_library_grants(user_id,library_id) SELECT id,1 FROM users`)
	var tokens, plays [viewers]string
	for i := range viewers {
		tokens[i] = rand.Text()
		exec(`INSERT INTO auth_sessions(user_id,device_id,token_hash,protocol,expires_at)
			VALUES($1,$2,$3,'emby',now()+interval '1 day')`, i+1, strconv.Itoa(i), sha256Bytes([]byte(tokens[i])))
	}
	exec(`ANALYZE catalog_items,users,media_assets,media_versions,media_streams`)
	node, err := NewPGNode(ctx, Config{NodeID: "test", DatabaseURL: dsn, EnableEmby: true, MediaRoot: root, LogLevel: "warn",
		BlobDir: t.TempDir(), SearchIndexDir: t.TempDir(), TicketSecret: rand.Text() + rand.Text(), WorkerSharedSecret: rand.Text() + rand.Text(), SegCacheMaxMB: 64})
	if err != nil {
		t.Fatal(err)
	}
	defer node.Close(context.Background())
	srv := httptest.NewServer(node.Handler())
	defer srv.Close()
	client := srv.Client()
	client.Timeout = 15 * time.Second
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	tr := client.Transport.(*http.Transport)
	tr.MaxIdleConnsPerHost, tr.MaxIdleConns = viewers, viewers
	defer tr.CloseIdleConnections()
	item := idcodec.EncodeHex32(1)
	seen := make(map[string]bool)
	for i := range viewers {
		info := pgTestPostEmby(t, srv.URL+"/emby/Items/"+item+"/PlaybackInfo", tokens[i], map[string]any{
			"DeviceProfile": map[string]any{"DirectPlayProfiles": []map[string]string{{"Type": "Video", "Container": "mp4", "VideoCodec": "mpeg4", "AudioCodec": "aac"}}}})
		id, _ := info["PlaySessionId"].(string)
		if id == "" || seen[id] {
			t.Fatalf("missing or duplicate playback for viewer %d", i)
		}
		plays[i], seen[id] = id, true
		pgTestPostEmby(t, srv.URL+"/emby/Sessions/Playing/Progress", tokens[i], map[string]any{"ItemId": item, "PlaySessionId": id, "PositionTicks": (1000 + i) * 10000})
	}
	if err := node.playstate.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	check := func(query string, want int) {
		t.Helper()
		var n int
		if err := db.QueryRow(ctx, query).Scan(&n); err != nil || n != want {
			t.Fatalf("%s: %d/%d %v", query, n, want, err)
		}
	}
	check(`SELECT count(*) FROM playback_active_leases p JOIN user_item_state u ON u.resume_owner_playback_id=p.playback_id AND p.user_id=u.user_id WHERE u.position_ms=999+u.user_id`, viewers)
	c := search.NewClient(search.Config{BinPath: bin, IndexDir: t.TempDir(), WriterHeapMB: 64, ReadThreads: 4})
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	observer := &mixedProjectionStore{PGRepository: catalog.NewPGRepository(node.pools.Background)}
	syncer := catalog.NewSearchSyncer(observer, c, nil, catalog.SearchSyncerConfig{BatchSize: 1000})
	access := search.AccessFilter{AllowedLibraryIDs: []int64{1}}
	page := func(offset, epoch int) error {
		items, total, err := c.QueryGrid(ctx, search.GridQuery{Access: access, Kinds: []string{"movie"}, SortBy: "sort_title", Offset: offset, Limit: 24})
		if err != nil || total != size || len(items) != 24 {
			return fmt.Errorf("offset %d count=%d total=%d: %v", offset, len(items), total, err)
		}
		for i, it := range items {
			rank := offset + i + 1
			want := rank
			if rank >= 2 && rank < 2+epoch*32 {
				want = size + rank - 1
			}
			if it.ID != int64(want) || it.SortTitle != fmt.Sprintf("%08d", rank) {
				return fmt.Errorf("epoch=%d rank=%d got=%d want=%d", epoch, rank, it.ID, want)
			}
		}
		return nil
	}
	// Half of the viewers read sequentially, half repeatedly jump to unrelated offsets.
	run := func(label string) {
		mixed := label == "mutations"
		t.Helper()
		var lat [2][]int64
		var projection, grid time.Duration
		const requests = 8
		for i := range lat {
			lat[i] = make([]int64, viewers/2*rounds*requests)
		}
		end := benchCPUPhase(t, label)
		begin := time.Now()
		var rebuild sync.WaitGroup
		if label == "rebuild" {
			// Spread the same six bursts over the rebuild, without stopping
			// the writer while the clients finish a burst.
			observer.wave = make(chan struct{}, rounds)
			observer.size, observer.rounds = size, rounds
			rebuild.Go(func() {
				defer close(observer.wave)
				if n, err := syncer.FullRebuild(ctx); err != nil || n != size {
					t.Errorf("rebuild %d: %v", n, err)
				}
			})
			defer rebuild.Wait()
		}
		for epoch := 1; epoch <= rounds; epoch++ {
			if label == "rebuild" {
				if _, ok := <-observer.wave; !ok {
					t.Fatal("missing rebuild wave")
				}
			}
			if mixed {
				// Repeated notifications for hot items span several outbox pages.
				// The final entry also exceeds the document batch size by itself.
				lo := 2 + (epoch-1)*32
				exec(`WITH removed AS (DELETE FROM catalog_items WHERE id BETWEEN $1::int AND $1::int+31 RETURNING id),
					added AS (INSERT INTO catalog_items(id,library_id,kind,title,sort_title)
					 SELECT $2::int+id-1,1,'movie','Replacement '||id,lpad(id::text,8,'0') FROM removed RETURNING id),
					edited AS (UPDATE catalog_items SET title=$3||' '||id WHERE id BETWEEN 501 AND 2548 RETURNING id)
					INSERT INTO search_outbox(op,library_id,item_ids)
					SELECT 1,1,ARRAY[501+i%128]::bigint[] FROM generate_series(1,6000)i
					UNION ALL SELECT 2,1,array_agg(id ORDER BY id) FROM removed
					UNION ALL SELECT 1,1,array_agg(id ORDER BY id) FROM added
					UNION ALL SELECT 1,1,array_agg(id ORDER BY id) FROM edited`, lo, size, fmt.Sprintf("Refresh%d", epoch))
			}
			var wg sync.WaitGroup
			barrier := make(chan struct{})
			for w := range viewers {
				wg.Go(func() {
					buf := make([]byte, block+1)
					<-barrier
					for j := range requests {
						seq := (epoch-1)*requests + j
						off := seq * block
						if w%2 == 1 {
							off = (w*15485863 + seq*7193933) % (len(media) - block)
						}
						start := time.Now()
						err := mixedHTTPRange(ctx, client, srv.URL+"/emby/Videos/"+item+"/stream?Static=true&PlaySessionId="+plays[w], tokens[w], media, buf, off)
						if err != nil {
							t.Errorf("viewer %d: %v", w, err)
							return
						}
						lat[w%2][seq*viewers/2+w/2] = time.Since(start).Microseconds()
					}
				})
			}
			if mixed {
				wg.Go(func() {
					<-barrier
					start := time.Now()
					n, err := syncer.CatchUp(ctx)
					projection += time.Since(start)
					if err != nil || n != 6003 {
						t.Errorf("epoch %d: projected %d: %v", epoch, n, err)
					}
				})
				wg.Go(func() {
					<-barrier
					// Stable middle ranks remain valid on either side of the commit.
					if err := page(size/2, epoch); err != nil {
						t.Error(err)
					}
				})
			}
			close(barrier)
			wg.Wait()
			if t.Failed() {
				t.FailNow()
			}
			if mixed {
				start := time.Now()
				for _, off := range []int{0, 1 + (epoch-1)*32, 9 + (epoch-1)*32, size / 2, size - 24} {
					if err := page(off, epoch); err != nil {
						t.Fatal(err)
					}
				}
				for _, e := range []int{epoch - 1, epoch} {
					q := fmt.Sprintf("refresh%d", e)
					hits, err := c.Search(ctx, search.SearchQuery{Q: q, Access: access, Limit: 24})
					if err != nil || (e == epoch && len(hits) != 24) || (e != epoch && len(hits) != 0) {
						t.Fatalf("search %s hits=%d: %v", q, len(hits), err)
					}
					for _, hit := range hits {
						if !strings.HasPrefix(strings.ToLower(hit.Title), q+" ") {
							t.Fatalf("stale title %s", hit.Title)
						}
					}
				}
				grid += time.Since(start)
			}
		}
		rebuild.Wait()
		if t.Failed() {
			t.FailNow()
		}
		elapsed := time.Since(begin)
		end()
		for _, a := range lat {
			slices.Sort(a)
		}
		idx := len(lat[0]) * 99 / 100
		t.Logf("MIXED phase=%s viewers=%d requests=%d wall_ms=%d sequential_p99_us=%d jump_p99_us=%d catchup_ms=%d grid_search_ms=%d projected_ids=%d max_batch=%d", label, viewers, len(lat[0])*2, elapsed.Milliseconds(), lat[0][idx], lat[1][idx], projection.Milliseconds(), grid.Milliseconds(), observer.ids, observer.maxBatch)
	}
	run("delivery")
	run("warm")
	run("rebuild")
	if err := page(0, 0); err != nil {
		t.Fatal(err)
	}
	run("mutations")
	for i := range viewers {
		pgTestPostEmby(t, srv.URL+"/emby/Sessions/Playing/Stopped", tokens[i], map[string]any{"ItemId": item, "PlaySessionId": plays[i], "PositionTicks": (4000 + i) * 10000})
	}
	check(`SELECT count(*) FROM playback_active_leases`, 0)
	check(`SELECT count(*) FROM playback_terminal_receipts`, viewers)
	check(`SELECT count(*) FROM user_item_state WHERE position_ms=3999+user_id AND NOT watched`, viewers)
}

type mixedProjectionStore struct {
	*catalog.PGRepository
	ids, maxBatch      int
	wave               chan struct{}
	size, rounds, sent int
}

func (s *mixedProjectionStore) FetchSearchDocsPage(ctx context.Context, library, after int64, limit int) ([]search.Document, int64, error) {
	docs, last, err := s.PGRepository.FetchSearchDocsPage(ctx, library, after, limit)
	if err == nil && len(docs) > 0 && s.sent < s.rounds && int(last)*s.rounds > s.size*s.sent {
		s.wave <- struct{}{}
		s.sent++
	}
	return docs, last, err
}

func (s *mixedProjectionStore) FetchSearchDocsByItemIDs(ctx context.Context, ids []int64) ([]search.Document, []int64, error) {
	s.ids += len(ids)
	s.maxBatch = max(s.maxBatch, len(ids))
	return s.PGRepository.FetchSearchDocsByItemIDs(ctx, ids)
}

func mixedHTTPRange(ctx context.Context, client *http.Client, url, token string, media, buf []byte, off int) error {
	return checkHTTPRange(ctx, client, url, token, media[off:off+len(buf)-1], buf, off, len(media))
}

func checkHTTPRange(ctx context.Context, client *http.Client, url, token string, expected, buf []byte, off, size int) error {
	end := off + len(expected)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("X-Emby-Token", token)
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, end-1))
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("range transport failed (%T)", err)
	}
	defer resp.Body.Close()
	want := fmt.Sprintf("bytes %d-%d/%d", off, end-1, size)
	if resp.StatusCode != 206 || resp.Header.Get("Content-Range") != want {
		return fmt.Errorf("range %s: status=%d header=%q", want, resp.StatusCode, resp.Header.Get("Content-Range"))
	}
	n, err := io.ReadFull(resp.Body, buf)
	if err != io.ErrUnexpectedEOF || n != end-off || !bytes.Equal(buf[:n], expected) {
		return fmt.Errorf("range %s: bad body length=%d err=%v", want, n, err)
	}
	return nil
}
