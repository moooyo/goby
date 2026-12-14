package main

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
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

	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/kernel/idcodec"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/storage"
)

// TestPG17DirectScaling resets a disposable cluster. Each viewer reads a
// distinct local MP4. A trailing ISO BMFF free box identifies the file so
// the first range also verifies routing, not just the returned byte count.
func TestPG17DirectScaling(t *testing.T) {
	if os.Getenv("GOBY_RUN_DIRECT_SCALING") != "1" {
		t.Skip("requires a disposable PG17 and generated MP4")
	}
	n, err := strconv.Atoi(os.Getenv("GOBY_DIRECT_VIEWERS"))
	if err != nil || n < 32 || n > 4096 || n%32 != 0 {
		t.Fatal("expected 32..4096 viewers in multiples of 32")
	}
	block := 64 << 10
	seed, err := os.ReadFile(os.Getenv("GOBY_DIRECT_MP4"))
	if err != nil || len(seed) < 4*block || len(seed) > 2<<20 || string(seed[4:8]) != "ftyp" {
		t.Fatal("provide a generated MP4 of 256 KiB to 2 MiB")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	dsn := requirePG17TestURL(t)
	db := resetCleanRoomDB(t, ctx, dsn)
	defer db.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	hotRanges := 4
	if os.Getenv("GOBY_DIRECT_STEADY") == "1" {
		hotRanges = 32
	}
	// A paced arm issues fixed-size requests per viewer, with
	// staggered starts and absolute deadlines. Count late responses rather
	// than hiding queueing by sleeping a fixed time after each response.
	var period time.Duration
	paced := os.Getenv("GOBY_DIRECT_HZ") != ""
	if paced {
		hz, err := strconv.Atoi(os.Getenv("GOBY_DIRECT_HZ"))
		if err != nil || hz < 1 || hz > 32 {
			t.Fatal("GOBY_DIRECT_HZ must be 1..32")
		}
		if os.Getenv("GOBY_DIRECT_LARGE_RANGE") == "1" {
			block = 256 << 10
			if len(seed) < 2*block || hz > 8 {
				t.Fatal("256 KiB ranges require at least 512 KiB of media and at most 8 Hz")
			}
		}
		period = time.Second / time.Duration(hz)
		hotRanges = 10 * hz
	}
	countSQL := os.Getenv("GOBY_DIRECT_SQL_STATS") == "1"
	if countSQL {
		exec(`CREATE EXTENSION IF NOT EXISTS pg_stat_statements`)
	}
	root := t.TempDir()
	exec(`INSERT INTO libraries(id,name,kind,storage_uri) VALUES (1,'Test','movie',$1)`, root)
	exec(`INSERT INTO users(id,username,password_hash,role,allow_transcode) SELECT i,'viewer-'||i,'unused','user',false FROM generate_series(1,$1::int)i`, n)
	exec(`INSERT INTO user_library_grants(user_id,library_id) SELECT id,1 FROM users`)
	exec(`INSERT INTO catalog_items(id,library_id,kind,title,sort_title) SELECT id,1,'movie','Film '||id,'film-'||id FROM users`)
	exec(`INSERT INTO catalog_metadata(item_id,tags,overview) SELECT id,ARRAY['sample'],repeat('synopsis ',100) FROM users`)
	exec(`INSERT INTO media_versions(id,item_id,is_default) SELECT id,id,true FROM users`)
	exec(`INSERT INTO media_assets(id,version_id,library_id,rel_path,file_size,mtime_ns,container,duration_ms)
		SELECT id,id,1,id||'.mp4',$1,1,'mp4',5000 FROM users`, len(seed)+16)
	exec(`INSERT INTO media_streams(asset_id,stream_index,kind,codec)
		SELECT id,j,CASE WHEN j=0 THEN 'video' WHEN j=1 THEN 'audio' ELSE 'subtitle' END,
		CASE WHEN j=0 THEN 'mpeg4' WHEN j=1 THEN 'aac' ELSE 'ass' END FROM users CROSS JOIN generate_series(0,13)j`)
	exec(`INSERT INTO media_attachments(asset_id,filename,blob_key) SELECT id,'face-'||j||'.ttf','fixture' FROM users CROSS JOIN generate_series(1,4)j`)
	exec(`INSERT INTO media_markers(asset_id,kind,start_ms,end_ms) SELECT id,'chapter',j*100,j*100+99 FROM users CROSS JOIN generate_series(0,19)j`)
	fixture := append(seed, 0, 0, 0, 16, 'f', 'r', 'e', 'e', 0, 0, 0, 0, 0, 0, 0, 0)
	tokens := make([]string, n)
	for i := range n {
		binary.BigEndian.PutUint64(fixture[len(seed)+8:], uint64(i+1))
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("%d.mp4", i+1)), fixture, 0600); err != nil {
			t.Fatal(err)
		}
		tokens[i] = rand.Text()
		exec(`INSERT INTO auth_sessions(id,user_id,device_id,token_hash,protocol,expires_at) VALUES ($1,$1,$2,$3,'emby',now()+interval '1 day')`, i+1, strconv.Itoa(i), sha256Bytes([]byte(tokens[i])))
	}
	exec(`ANALYZE users,auth_sessions,catalog_items,catalog_metadata,media_versions,media_assets,media_streams,media_attachments,media_markers`)
	protocols := []string{"emby", "native", "negotiated"}
	var scan *ingest.LibraryTarget
	if os.Getenv("GOBY_DIRECT_SCAN") == "1" {
		if !paced {
			t.Fatal("scan overlap requires GOBY_DIRECT_HZ")
		}
		protocols = []string{"native"}
		dir := filepath.Join(root, "incoming")
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO libraries(id,name,kind,storage_uri) VALUES(2,'Incoming','movie',$1)`, dir)
		exec(`SELECT setval(pg_get_serial_sequence('catalog_items','id'), $1),
		 setval(pg_get_serial_sequence('media_versions','id'), $1),
		 setval(pg_get_serial_sequence('media_assets','id'), $1)`, n)
		// Distinct synthetic prefixes for discovery only. Phase 2 is queued,
		// not executed by this benchmark; no claim about probe throughput.
		prefix := slices.Clone(seed[:64<<10])
		for i := range 4096 {
			binary.BigEndian.PutUint64(prefix[len(prefix)-8:], uint64(i+1))
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("Incoming %06d (2025).mp4", i)), prefix, 0600); err != nil {
				t.Fatal(err)
			}
		}
		be, err := storage.NewPOSIXBackend(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer be.Close()
		scan = &ingest.LibraryTarget{LibraryID: 2, Kind: "movie", Backend: be}
	}
	for _, protocol := range protocols {
		t.Run(protocol, func(t *testing.T) {
			node, err := NewPGNode(ctx, Config{NodeID: "test", DatabaseURL: dsn, EnableEmby: true, MediaRoot: root, LogLevel: "warn", BlobDir: t.TempDir(), SearchIndexDir: t.TempDir(), TicketSecret: rand.Text() + rand.Text(), WorkerSharedSecret: rand.Text() + rand.Text(), SegCacheMaxMB: 16})
			if err != nil {
				t.Fatal(err)
			}
			defer node.Close(context.Background())
			srv := httptest.NewServer(node.Handler())
			defer srv.Close()
			workers := min(n, 128)
			if paced || os.Getenv("GOBY_DIRECT_BURST") == "1" {
				workers = n
			}
			client := srv.Client()
			client.Timeout = 20 * time.Second
			client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			tr := client.Transport.(*http.Transport)
			tr.MaxIdleConnsPerHost, tr.MaxIdleConns = workers, workers
			defer tr.CloseIdleConnections()
			urls := make([]string, n)
			plays := make([]string, n)
			for i := range n {
				id := int64(i + 1)
				p, err := node.Identity().ResolveToken(ctx, tokens[i])
				if err != nil || p.User.ID != id {
					t.Fatalf("viewer %d: %v", id, err)
				}
				if protocol == "negotiated" {
					continue
				}
				if protocol == "emby" {
					urls[i] = srv.URL + "/emby/Videos/" + idcodec.EncodeHex32(id) + "/stream?Static=true"
					continue
				}
				tok, prefix, err := node.MediaPlane().MintAssetTicket(ticket.Claims{UserID: id, SessionID: p.SessionID, AssetID: id, MediaRevision: 1, PolicyVersion: p.User.PolicyVersion, AuthGen: p.User.AuthGen, AllowDirect: true}, time.Hour)
				if err != nil {
					t.Fatal(err)
				}
				urls[i] = srv.URL + prefix + "direct?" + ticket.QueryParam + "=" + tok
			}
			expected := make([][]byte, workers)
			for i := range expected {
				expected[i] = slices.Clone(fixture[len(fixture)-block:])
			}
			for _, phase := range []string{"cold", "hot"} {
				label := protocol + "_" + phase
				visits := 1
				if phase == "hot" {
					visits = hotRanges
				}
				lats := make([]int64, n*visits)
				if countSQL {
					exec(`SELECT pg_stat_statements_reset()`)
				}
				var wg, ready sync.WaitGroup
				ready.Add(workers)
				gate := make(chan struct{})
				var start time.Time
				for w := range workers {
					wg.Go(func() {
						buf := make([]byte, block+1)
						tail := expected[w]
						ready.Done()
						<-gate
						for i := w; i < n; i += workers {
							binary.BigEndian.PutUint64(tail[block-8:], uint64(i+1))
							for j := range visits {
								off := len(fixture) - block
								want := tail
								if j > 0 {
									off = (i*173 + j*74699) % (len(seed) - block)
									want = seed[off : off+block]
								}
								var tok string
								if protocol == "emby" {
									tok = tokens[i]
								}
								var target time.Time
								if paced && phase == "hot" {
									target = start.Add(period*time.Duration(j) + period*time.Duration(i)/time.Duration(n))
									if delay := time.Until(target); delay > 0 {
										time.Sleep(delay)
									}
								}
								t0 := time.Now()
								if !target.IsZero() {
									t0 = target
								}
								if protocol == "negotiated" && phase == "cold" {
									var err error
									urls[i], plays[i], err = directPlan(ctx, client, srv.URL, tokens[i], int64(i+1))
									if err != nil {
										t.Errorf("viewer %d: %v", i+1, err)
										return
									}
								}
								if err := checkHTTPRange(ctx, client, urls[i], tok, want, buf, off, len(fixture)); err != nil {
									t.Errorf("%s id=%d: range failed: %v", label, i+1, err)
									return
								}
								lats[i*visits+j] = time.Since(t0).Microseconds()
							}
						}
					})
				}
				if scan != nil && phase == "hot" {
					wg.Go(func() {
						<-gate
						for pass := range 2 {
							started := time.Now()
							stats, err := node.scanner.ScanLibrary(ctx, *scan)
							t.Logf("SCAN pass=%d upserts=%d unchanged=%d errors=%d wall_us=%d", pass, stats.Upserted, stats.UnchangedSkipped, stats.Errors, time.Since(started).Microseconds())
							if err != nil || stats.Errors != 0 || stats.MarkedMissing != 0 || (pass == 0 && stats.Upserted != 4096) || (pass == 1 && stats.UnchangedSkipped != 4096) {
								t.Errorf("scan pass %d: %v", pass, err)
								return
							}
						}
					})
				}
				ready.Wait()
				end := benchCPUPhase(t, label)
				start = time.Now()
				close(gate)
				wg.Wait()
				wall := time.Since(start)
				end()
				if t.Failed() {
					t.FailNow()
				}
				slices.Sort(lats)
				if paced && phase == "hot" {
					late := 0
					for _, us := range lats {
						if us > period.Microseconds() {
							late++
						}
					}
					t.Logf("PACED viewers=%d bytes=%d late=%d total=%d period_us=%d block=%d", n, int64(len(lats))*int64(block), late, len(lats), period.Microseconds(), block)
				}
				var selects, trackReads int64
				if countSQL {
					if err := db.QueryRow(ctx, `SELECT coalesce(sum(calls),0)::bigint,coalesce(sum(calls) FILTER(WHERE query ~* 'media_streams|media_attachments|media_markers'),0)::bigint FROM pg_stat_statements WHERE dbid=(SELECT oid FROM pg_database WHERE datname=current_database()) AND query !~ 'pg_stat_statements' AND query ~* '^\s*(SELECT|WITH)'`).Scan(&selects, &trackReads); err != nil {
						t.Fatal(err)
					}
				}
				t.Logf("DIRECT phase=%s viewers=%d workers=%d ranges=%d wall_us=%d p99_us=%d detail_bytes=%d selects=%d rich_queries=%d", label, n, workers, len(lats), wall.Microseconds(), lats[len(lats)*99/100], node.Catalog().Stats().DetailCacheBytes, selects, trackReads)
			}
			if protocol == "negotiated" {
				var leases int
				if err := db.QueryRow(ctx, `SELECT count(DISTINCT user_id) FROM playback_active_leases WHERE user_id=item_id AND asset_id=item_id`).Scan(&leases); err != nil || leases != n {
					t.Fatalf("independent leases: %d/%d %v", leases, n, err)
				}
				for i, id := range plays {
					pgTestPostEmby(t, srv.URL+"/emby/Sessions/Playing/Stopped", tokens[i], map[string]any{"ItemId": idcodec.EncodeHex32(int64(i + 1)), "PlaySessionId": id, "PositionTicks": 0})
				}
				if err := db.QueryRow(ctx, `SELECT count(*) FROM playback_active_leases`).Scan(&leases); err != nil || leases != 0 {
					t.Fatalf("leaks: %d %v", leases, err)
				}
			}
		})
	}
}

// Exercise actual source selection and session admission before fetching
// the returned signed URL. The fixture's extra stream rows model catalog cost.
func directPlan(ctx context.Context, client *http.Client, origin, token string, id int64) (string, string, error) {
	const profile = `{"DeviceProfile":{"DirectPlayProfiles":[{"Type":"Video","Container":"mp4","VideoCodec":"mpeg4","AudioCodec":"aac"}]}}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+"/emby/Items/"+idcodec.EncodeHex32(id)+"/PlaybackInfo", strings.NewReader(profile))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("X-Emby-Token", token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	var playback struct {
		PlaySessionID string
		MediaSources  []struct {
			DirectStreamURL    string
			SupportsDirectPlay bool
		}
	}
	if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(&playback) != nil || len(playback.MediaSources) != 1 || playback.PlaySessionID == "" {
		return "", "", fmt.Errorf("playback status %d, sources %d", resp.StatusCode, len(playback.MediaSources))
	}
	source := playback.MediaSources[0]
	if !source.SupportsDirectPlay || !strings.HasPrefix(source.DirectStreamURL, fmt.Sprintf("/media/v1/assets/%d/direct?", id)) {
		return "", "", fmt.Errorf("expected direct asset %d", id)
	}
	return origin + source.DirectStreamURL, playback.PlaySessionID, nil
}
