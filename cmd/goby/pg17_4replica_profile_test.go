package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/kernel/idcodec"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/storage"
)

// TestPG17FourReplicaAndScanBottleneckProfile measures:
//  1. 1-node vs 4-replica homogeneous SKIP LOCKED concurrent cold scan across
//     4 independent libraries (10,000 local synthetic MP4 files) + top PG17 SQL
//     hotspots via pg_stat_statements.
//  2. 1-replica vs 2-replica vs 4-replica horizontal scaling under 200 concurrent
//     clients across Emby Home+Grid, pure-Go CMAF delivery, and continuous seek.
func TestPG17FourReplicaAndScanBottleneckProfile(t *testing.T) {
	if os.Getenv("GOBY_RUN_4REPLICA_PROFILE") != "1" {
		t.Skip("set GOBY_RUN_4REPLICA_PROFILE=1 and GOBY_PG17_TEST_URL to run 4-replica & scan bottleneck profile")
	}
	dbURL := requirePG17TestURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()

	// Prepare 4 independent local ext4 libraries x 2,500 files = 10,000 files once.
	scanRoot := t.TempDir()
	sampleMP4 := buildSyntheticMP4(t)
	libDirs := make([]string, 4)
	for l := 0; l < 4; l++ {
		libDirs[l] = filepath.Join(scanRoot, fmt.Sprintf("Lib%d", l+1))
		for i := 0; i < 2500; i++ {
			dir := filepath.Join(libDirs[l], fmt.Sprintf("Film L%d-%04d (2025)", l+1, i))
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			fn := filepath.Join(dir, fmt.Sprintf("Film L%d-%04d (2025).mp4", l+1, i))
			if err := os.WriteFile(fn, sampleMP4, 0o644); err != nil {
				t.Fatalf("write: %v", err)
			}
		}
	}

	// =========================================================================
	// Part A1: Single-Node Cold Scan of 4 Libraries (10,000 files) + SQL Profile
	// =========================================================================
	pool1 := resetCleanRoomDB(t, ctx, dbURL)
	enablePGStatStatements(t, ctx, pool1)
	libIDs1 := seedFourLibraries(t, ctx, pool1, libDirs)

	nodeSingle, err := NewPGNode(ctx, Config{
		NodeID:             "scan-single",
		ListenAddr:         "127.0.0.1:0",
		EnableEmby:         true,
		DatabaseURL:        dbURL,
		TicketSecret:       strings.Repeat("a", 32),
		WorkerSharedSecret: strings.Repeat("b", 32),
		MediaRoot:          scanRoot,
		BlobDir:            t.TempDir(),
		SegCacheMaxMB:      128,
	})
	if err != nil {
		t.Fatalf("NewPGNode single: %v", err)
	}
	targets := make([]ingest.LibraryTarget, 4)
	backends := make([]storage.Backend, 4)
	for i := 0; i < 4; i++ {
		be, err := storage.NewPOSIXBackend(libDirs[i])
		if err != nil {
			t.Fatalf("posix %d: %v", i, err)
		}
		backends[i] = be
		targets[i] = ingest.LibraryTarget{LibraryID: libIDs1[i], Kind: "movie", Backend: be}
	}

	resetPGStatStatements(ctx, pool1)
	tStartSingle := time.Now()
	for _, tgt := range targets {
		if _, err := nodeSingle.scanner.ScanLibrary(ctx, tgt); err != nil {
			t.Fatalf("single ScanLibrary %d: %v", tgt.LibraryID, err)
		}
	}
	singleScanWall := time.Since(tStartSingle)
	fmt.Printf("SCAN_1NODE_SEQ files=10000 libs=4 wall=%.3fs files_per_s=%.1f\n",
		singleScanWall.Seconds(), 10000.0/singleScanWall.Seconds())
	printTopPGStatements(ctx, pool1, "SCAN_1NODE_TOP_SQL", 8)

	for _, be := range backends {
		_ = be.Close()
	}
	_ = nodeSingle.Close(context.Background())
	pool1.Close()

	// =========================================================================
	// Part A2: 4 Homogeneous Replicas Competing via PG SKIP LOCKED (10,000 files)
	// =========================================================================
	pool4 := resetCleanRoomDB(t, ctx, dbURL)
	defer pool4.Close()
	enablePGStatStatements(t, ctx, pool4)
	libIDs4 := seedFourLibraries(t, ctx, pool4, libDirs)

	nodes := make([]*Node, 4)
	for i := 0; i < 4; i++ {
		n, err := NewPGNode(ctx, Config{
			NodeID:             fmt.Sprintf("ha-node-%d", i+1),
			ListenAddr:         "127.0.0.1:0",
			EnableEmby:         true,
			DatabaseURL:        dbURL,
			TicketSecret:       strings.Repeat("a", 32),
			WorkerSharedSecret: strings.Repeat("b", 32),
			MediaRoot:          scanRoot,
			BlobDir:            t.TempDir(),
			SegCacheMaxMB:      128,
		})
		if err != nil {
			t.Fatalf("NewPGNode %d: %v", i+1, err)
		}
		nodes[i] = n
		defer func(nd *Node) { _ = nd.Close(context.Background()) }(n)
		if pb, ok := n.eventBus.(*bus.PGBus); ok {
			w0, err := pb.CurrentWatermark(ctx)
			if err != nil {
				t.Fatalf("CurrentWatermark %d: %v", i+1, err)
			}
			if err := pb.StartFrom(ctx, w0); err != nil {
				t.Fatalf("StartFrom %d: %v", i+1, err)
			}
		}
		n.jobsRunner.Start(ctx)
		defer n.jobsRunner.Stop()
		n.playstate.Start(ctx)
		defer n.playstate.Stop()
	}

	resetPGStatStatements(ctx, pool4)
	tStart4 := time.Now()
	for _, lid := range libIDs4 {
		if _, _, err := nodes[0].jobsRunner.Enqueue(ctx, jobs.EnqueueRequest{
			Kind:        jobs.KindLibraryScan,
			ResourceKey: fmt.Sprintf("library:%d", lid),
			Priority:    50,
			Payload:     map[string]any{"library_id": lid, "force": true},
		}); err != nil {
			t.Fatalf("enqueue lib %d: %v", lid, err)
		}
	}

	// Wait until all 4 library_scan jobs complete across the 4 homogeneous replicas.
	deadline := time.Now().Add(3 * time.Minute)
	for time.Now().Before(deadline) {
		var doneCount int
		_ = pool4.QueryRow(ctx, `SELECT count(*) FROM jobs WHERE kind = 'library_scan' AND state = 'done'`).Scan(&doneCount)
		if doneCount == 4 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	fourNodeScanWall := time.Since(tStart4)

	var totalAssets int
	_ = pool4.QueryRow(ctx, `SELECT count(*) FROM media_assets WHERE status = 'active'`).Scan(&totalAssets)
	fmt.Printf("SCAN_4NODE_CONCURRENT files=%d libs=4 wall=%.3fs files_per_s=%.1f speedup_vs_1node=%.2fx\n",
		totalAssets, fourNodeScanWall.Seconds(), float64(totalAssets)/fourNodeScanWall.Seconds(),
		singleScanWall.Seconds()/fourNodeScanWall.Seconds())
	printTopPGStatements(ctx, pool4, "SCAN_4NODE_TOP_SQL", 8)

	// =========================================================================
	// Part B: 1 vs 2 vs 4 Homogeneous Replicas Horizontal HTTP Scaling (200 Workers)
	// =========================================================================
	// Expand catalog to 50,000 items + 2,000 users + 100,000 user_item_state rows.
	if _, err := pool4.Exec(ctx, `
		INSERT INTO catalog_items (library_id, kind, title, sort_title, release_year, community_rating)
		SELECT $1, 'movie',
		       'Scale Movie ' || g || CASE WHEN g % 4 = 0 THEN ' 星际' ELSE ' Horizon' END,
		       'scale movie ' || lpad(g::text, 6, '0'),
		       2000 + (g % 25), 7.5
		FROM generate_series(1, 40000) g`, libIDs4[0]); err != nil {
		t.Fatalf("seed 50k: %v", err)
	}
	if _, err := pool4.Exec(ctx, `
		INSERT INTO library_item_counts (library_id, kind, item_count)
		VALUES ($1, 'movie', 40000)
		ON CONFLICT (library_id, kind) DO UPDATE SET item_count = library_item_counts.item_count + EXCLUDED.item_count`, libIDs4[0]); err != nil {
		t.Fatalf("seed 50k library_item_counts: %v", err)
	}
	if _, err := pool4.Exec(ctx, `
		INSERT INTO users (username, password_hash, role, allow_transcode)
		SELECT 'u_' || g, '$2a$10$aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', 'user', true
		FROM generate_series(1, 2000) g`); err != nil {
		t.Fatalf("seed 2k users: %v", err)
	}
	if _, err := pool4.Exec(ctx, `
		INSERT INTO user_library_grants (user_id, library_id)
		SELECT u.id, l.id FROM users u CROSS JOIN libraries l ON CONFLICT DO NOTHING`); err != nil {
		t.Fatalf("seed grants: %v", err)
	}
	if _, err := pool4.Exec(ctx, `
		INSERT INTO user_item_state (user_id, item_id, watched, position_ms, play_count, favorite, last_played_at)
		SELECT u.id, i.id,
		       (row_number() OVER (PARTITION BY u.id ORDER BY i.id) > 8),
		       CASE WHEN row_number() OVER (PARTITION BY u.id ORDER BY i.id) <= 8 THEN 90000 ELSE 0 END,
		       1, false, now()
		FROM (SELECT id FROM users ORDER BY id LIMIT 200) u
		CROSS JOIN (SELECT id FROM catalog_items ORDER BY id LIMIT 500) i
		ON CONFLICT DO NOTHING`); err != nil {
		t.Fatalf("seed playstate: %v", err)
	}

	var userIDs []int64
	urows, _ := pool4.Query(ctx, "SELECT id FROM users ORDER BY id LIMIT 200")
	for urows.Next() {
		var id int64
		_ = urows.Scan(&id)
		userIDs = append(userIDs, id)
	}
	urows.Close()

	tokens := make([]string, len(userIDs))
	hexUsers := make([]string, len(userIDs))
	for i, uid := range userIDs {
		tok := fmt.Sprintf("scale4-tok-%04d", i)
		if _, err := pool4.Exec(ctx, `
			INSERT INTO auth_sessions (user_id, client_name, device_id, token_hash, protocol, expires_at)
			VALUES ($1, 'ScaleClient', $2, $3, 'emby', now() + interval '1 day')`,
			uid, fmt.Sprintf("d-%d", i), sha256Bytes([]byte(tok))); err != nil {
			t.Fatalf("seed session: %v", err)
		}
		tokens[i] = tok
		hexUsers[i] = idcodec.EncodeHex32(uid)
	}

	// Refresh CQRS across all 4 homogeneous replicas and expose HTTP endpoints.
	srvs := make([]*httptest.Server, 4)
	for i, n := range nodes {
		if err := n.catalog.RefreshAll(ctx); err != nil {
			t.Fatalf("RefreshAll node %d: %v", i+1, err)
		}
		srvs[i] = httptest.NewServer(n.Handler())
		defer srvs[i].Close()
	}

	var playItemID int64
	_ = pool4.QueryRow(ctx, `SELECT v.item_id FROM media_assets a JOIN media_versions v ON v.id=a.version_id ORDER BY a.id LIMIT 1`).Scan(&playItemID)
	pb := pgTestPostJSON(t, srvs[0].URL+"/api/v1/playback/sessions", tokens[0], map[string]any{
		"item_id": playItemID,
		"capability": map[string]any{
			"containers": []string{"mp4"}, "video_codecs": []string{"h264", "hevc", "av1"},
			"audio_codecs": []string{"aac", "opus"}, "prefer_cmaf_hls": true,
		},
	})
	playAssetID := int64(pb["asset_id"].(float64))
	tokStr := pb["ticket"].(string)
	seg0Path := fmt.Sprintf("/media/v1/assets/%d/remux/video/seg/0.m4s?ticket=%s", playAssetID, tokStr)
	// Warm seg0 on all 4 replicas once.
	for i := 0; i < 4; i++ {
		_ = mustGetOK(t, srvs[i].URL+seg0Path)
	}
	playHexItem := idcodec.EncodeHex32(playItemID)

	for _, replicaCount := range []int{1, 2, 4} {
		urls := make([]string, replicaCount)
		for i := 0; i < replicaCount; i++ {
			urls[i] = srvs[i].URL
		}

		homeRPS, homeP50, homeP99 := runHTTPBench(t, 200, 4*time.Second, func(wID, seq int) *http.Request {
			base := urls[(wID+seq)%replicaCount]
			uIdx := (wID + seq) % len(tokens)
			var p string
			switch seq % 4 {
			case 0:
				p = "/emby/Users/" + hexUsers[uIdx] + "/Items/Resume?Limit=12"
			case 1:
				p = "/emby/Users/" + hexUsers[uIdx] + "/Items/Latest?Limit=16"
			case 2:
				p = "/emby/Users/" + hexUsers[uIdx] + "/Items?ParentId=" + idcodec.EncodeHex32(libIDs4[0]) + "&SortBy=SortName&Limit=24"
			default:
				p = "/api/v1/home?limit=16"
			}
			req, _ := http.NewRequest(http.MethodGet, base+p, nil)
			req.Header.Set("X-Emby-Token", tokens[uIdx])
			req.Header.Set("Authorization", "Bearer "+tokens[uIdx])
			return req
		})

		cmafRPS, cmafP50, cmafP99 := runHTTPBench(t, 200, 4*time.Second, func(wID, seq int) *http.Request {
			base := urls[(wID+seq)%replicaCount]
			req, _ := http.NewRequest(http.MethodGet, base+seg0Path, nil)
			return req
		})

		var seekErrs atomic.Int64
		seekRPS, seekP50, seekP99 := runHTTPBenchWithErrs(t, 200, 4*time.Second, &seekErrs, func(wID, seq int) *http.Request {
			base := urls[(wID+seq)%replicaCount]
			if seq%2 == 0 {
				uIdx := wID % len(tokens)
				body, _ := json.Marshal(map[string]any{
					"ItemId":        playHexItem,
					"PositionTicks": int64((1 + rand.IntN(40)) * 10_000_000),
					"PlaySessionId": fmt.Sprintf("s4-%d", wID),
				})
				req, _ := http.NewRequest(http.MethodPost, base+"/emby/Sessions/Playing/Progress", bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Emby-Token", tokens[uIdx])
				return req
			}
			req, _ := http.NewRequest(http.MethodGet, base+seg0Path, nil)
			return req
		})

		fmt.Printf("SCALE_REPLICAS=%d workers=200 home_rps=%.1f(p50=%.2fms,p99=%.2fms) cmaf_rps=%.1f(p50=%.2fms,p99=%.2fms) seek_rps=%.1f(p50=%.2fms,p99=%.2fms,err=%d)\n",
			replicaCount, homeRPS, homeP50, homeP99, cmafRPS, cmafP50, cmafP99, seekRPS, seekP50, seekP99, seekErrs.Load())
	}

	var wg sync.WaitGroup
	for _, n := range nodes {
		wg.Add(1)
		go func(nd *Node) {
			defer wg.Done()
			_ = nd.playstate.Flush(ctx)
		}(n)
	}
	wg.Wait()
}

func seedFourLibraries(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libDirs []string) []int64 {
	t.Helper()
	ids := make([]int64, len(libDirs))
	for i, dir := range libDirs {
		if err := pool.QueryRow(ctx, `
			INSERT INTO libraries (name, kind, storage_uri)
			VALUES ($1, 'movie', $2)
			RETURNING id`, fmt.Sprintf("Movies-%d", i+1), dir).Scan(&ids[i]); err != nil {
			t.Fatalf("seed lib %d: %v", i+1, err)
		}
	}
	return ids
}

func enablePGStatStatements(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	_, _ = pool.Exec(ctx, "CREATE EXTENSION IF NOT EXISTS pg_stat_statements")
}

func resetPGStatStatements(ctx context.Context, pool *pgxpool.Pool) {
	_, _ = pool.Exec(ctx, "SELECT pg_stat_statements_reset()")
}

func printTopPGStatements(ctx context.Context, pool *pgxpool.Pool, tag string, limit int) {
	rows, err := pool.Query(ctx, `
		SELECT calls, round(total_exec_time::numeric, 1)::float8, round(mean_exec_time::numeric, 3)::float8,
		       left(regexp_replace(query, '\s+', ' ', 'g'), 110)
		FROM pg_stat_statements
		WHERE query NOT LIKE '%pg_stat_statements%'
		ORDER BY total_exec_time DESC
		LIMIT $1`, limit)
	if err != nil {
		fmt.Printf("%s unavailable: %v\n", tag, err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var calls int64
		var totalMS, meanMS float64
		var q string
		if err := rows.Scan(&calls, &totalMS, &meanMS, &q); err == nil {
			fmt.Printf("%s calls=%d total_ms=%.1f mean_ms=%.3f sql=%q\n", tag, calls, totalMS, meanMS, q)
		}
	}
}
