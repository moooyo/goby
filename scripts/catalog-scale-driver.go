//go:build ignore

// Zero-dependency multi-goroutine HTTP benchmark driver for Goby's large-catalog
// (default 50,000 items x 100 users x 100,000 playstate rows) scale benchmark.
//
// Invoked by scripts/run-catalog-scale-bench.sh in two modes:
//   - --mode=provision: provisions N benchmark users and writes native + Emby tokens JSON.
//   - --mode=bench:     verifies responses and runs W1-W5 + substring workloads across
//     both Goby Native (/api/v1/*) and Emby-compat (/Users/*) endpoints.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

type userCred struct {
	ID          int64  `json:"id"`
	Username    string `json:"username"`
	NativeToken string `json:"native_token"`
	EmbyUserID  string `json:"emby_user_id"`
	EmbyToken   string `json:"emby_token"`
}

type benchResult struct {
	Workload string  `json:"workload"`
	RPS      float64 `json:"rps"`
	OK       int64   `json:"ok"`
	Errors   int64   `json:"errors"`
	P50MS    float64 `json:"p50_ms"`
	P95MS    float64 `json:"p95_ms"`
	P99MS    float64 `json:"p99_ms"`
}

type report struct {
	Items       int           `json:"items"`
	Users       int           `json:"users"`
	Concurrency int           `json:"concurrency"`
	DurationSec int           `json:"duration_sec"`
	Results     []benchResult `json:"results"`
}

func main() {
	mode := flag.String("mode", "bench", "provision or bench")
	baseURL := flag.String("base-url", "http://127.0.0.1:18196", "Goby base URL")
	adminUser := flag.String("admin-user", "admin", "bootstrap admin username")
	adminPass := flag.String("admin-pass", "admin-bench-pass", "bootstrap admin password")
	userCount := flag.Int("users", 100, "number of benchmark users to provision")
	itemCount := flag.Int("items", 50000, "total catalog items seeded")
	libraryID := flag.Int64("library-id", 1, "target library ID")
	firstItemID := flag.Int64("first-item-id", 1, "first seeded catalog item ID for W5 writes")
	tokensPath := flag.String("tokens", "", "path to read/write provisioned user tokens JSON")
	concurrency := flag.Int("concurrency", 32, "concurrent worker goroutines")
	durationSec := flag.Int("duration", 8, "duration in seconds per primary workload")
	jsonOut := flag.String("json-out", "", "optional path to write JSON benchmark report")
	flag.Parse()

	if *tokensPath == "" {
		fatalf("--tokens path is required")
	}

	client := &http.Client{
		Transport: &http.Transport{
			MaxIdleConns:        512,
			MaxIdleConnsPerHost: 512,
			MaxConnsPerHost:     512,
			IdleConnTimeout:     60 * time.Second,
		},
		Timeout: 15 * time.Second,
	}

	switch *mode {
	case "provision":
		if err := runProvision(client, *baseURL, *adminUser, *adminPass, *userCount, *libraryID, *tokensPath); err != nil {
			fatalf("provision failed: %v", err)
		}
	case "bench":
		if err := runBenchSuite(client, *baseURL, *tokensPath, *itemCount, *libraryID, *firstItemID, *concurrency, *durationSec, *jsonOut); err != nil {
			fatalf("benchmark failed: %v", err)
		}
	default:
		fatalf("unknown --mode %q (expected provision or bench)", *mode)
	}
}

func runProvision(client *http.Client, base, adminUser, adminPass string, userCount int, libraryID int64, tokensPath string) error {
	loginBody, _ := json.Marshal(map[string]any{
		"username":    adminUser,
		"password":    adminPass,
		"client_name": "scale-bench",
		"device_id":   "scale-admin",
	})
	resp, err := client.Post(base+"/api/v1/auth/login", "application/json", bytes.NewReader(loginBody))
	if err != nil {
		return fmt.Errorf("admin login: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("admin login status=%d body=%s", resp.StatusCode, string(b))
	}
	var adminLogin struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&adminLogin); err != nil {
		return fmt.Errorf("decode admin login: %w", err)
	}

	users := make([]userCred, 0, userCount)
	for i := 1; i <= userCount; i++ {
		username := fmt.Sprintf("u%d", i)
		password := fmt.Sprintf("pass-%d-scale-bench", i)

		createPayload, _ := json.Marshal(map[string]any{
			"username":          username,
			"password":          password,
			"role":              "user",
			"allow_transcode":   true,
			"allowed_libraries": []int64{libraryID},
		})
		crReq, _ := http.NewRequest(http.MethodPost, base+"/admin/v1/users", bytes.NewReader(createPayload))
		crReq.Header.Set("Authorization", "Bearer "+adminLogin.AccessToken)
		crReq.Header.Set("Content-Type", "application/json")
		crResp, err := client.Do(crReq)
		if err != nil {
			return fmt.Errorf("create user %s: %w", username, err)
		}
		crBody, _ := io.ReadAll(crResp.Body)
		crResp.Body.Close()
		if crResp.StatusCode != http.StatusOK && crResp.StatusCode != http.StatusCreated {
			return fmt.Errorf("create user %s status=%d body=%s", username, crResp.StatusCode, string(crBody))
		}

		// Native login
		natPayload, _ := json.Marshal(map[string]any{
			"username":    username,
			"password":    password,
			"client_name": "scale-bench",
			"device_id":   fmt.Sprintf("nat-dev-%d", i),
		})
		natResp, err := client.Post(base+"/api/v1/auth/login", "application/json", bytes.NewReader(natPayload))
		if err != nil {
			return fmt.Errorf("native login %s: %w", username, err)
		}
		var natData struct {
			AccessToken string `json:"access_token"`
			User        struct {
				ID int64 `json:"id"`
			} `json:"user"`
		}
		if err := json.NewDecoder(natResp.Body).Decode(&natData); err != nil {
			natResp.Body.Close()
			return fmt.Errorf("decode native login %s: %w", username, err)
		}
		natResp.Body.Close()

		// Emby-compat login
		embyPayload, _ := json.Marshal(map[string]any{
			"Username": username,
			"Pw":       password,
		})
		embyReq, _ := http.NewRequest(http.MethodPost, base+"/Users/AuthenticateByName", bytes.NewReader(embyPayload))
		embyReq.Header.Set("Content-Type", "application/json")
		embyReq.Header.Set("X-Emby-Authorization", fmt.Sprintf(`MediaBrowser Client="ScaleBench", Device="Linux", DeviceId="emby-dev-%d", Version="1.0"`, i))
		embyResp, err := client.Do(embyReq)
		if err != nil {
			return fmt.Errorf("emby login %s: %w", username, err)
		}
		var embyData struct {
			AccessToken string `json:"AccessToken"`
			User        struct {
				ID string `json:"Id"`
			} `json:"User"`
		}
		if err := json.NewDecoder(embyResp.Body).Decode(&embyData); err != nil {
			embyResp.Body.Close()
			return fmt.Errorf("decode emby login %s: %w", username, err)
		}
		embyResp.Body.Close()

		users = append(users, userCred{
			ID:          natData.User.ID,
			Username:    username,
			NativeToken: natData.AccessToken,
			EmbyUserID:  embyData.User.ID,
			EmbyToken:   embyData.AccessToken,
		})
	}

	out, err := json.Marshal(users)
	if err != nil {
		return err
	}
	return os.WriteFile(tokensPath, out, 0o600)
}

func runBenchSuite(
	client *http.Client,
	base, tokensPath string,
	itemCount int,
	libraryID, firstItemID int64,
	concurrency, durationSec int,
	jsonOut string,
) error {
	raw, err := os.ReadFile(tokensPath)
	if err != nil {
		return fmt.Errorf("read tokens: %w", err)
	}
	var users []userCred
	if err := json.Unmarshal(raw, &users); err != nil {
		return fmt.Errorf("decode tokens: %w", err)
	}
	if len(users) == 0 {
		return fmt.Errorf("no users in %s", tokensPath)
	}

	deepOffset := itemCount / 2
	libStr := strconv.FormatInt(libraryID, 10)
	cjkPrefix := url.QueryEscape("星际")
	cjkSubstr := url.QueryEscape("漫游")
	u0 := users[0]

	// Sanity-check responses before benchmarking so broken endpoints fail fast.
	fmt.Println("=== Sanity Checks ===")
	checks := []struct {
		name string
		url  string
		hdrK string
		hdrV string
		key  string
	}{
		{"NAT_HOME", base + "/api/v1/home", "Authorization", "Bearer " + u0.NativeToken, "resume"},
		{"EMBY_RESUME", base + "/Users/" + u0.EmbyUserID + "/Items/Resume?Limit=20", "X-Emby-Token", u0.EmbyToken, "Items"},
		{"NAT_DEEP_GRID", fmt.Sprintf("%s/api/v1/libraries/%s/items?limit=50&offset=%d", base, libStr, deepOffset), "Authorization", "Bearer " + u0.NativeToken, "items"},
		{"EMBY_DEEP_GRID", fmt.Sprintf("%s/Users/%s/Items?ParentId=%s&Recursive=true&IncludeItemTypes=Movie&SortBy=SortName&StartIndex=%d&Limit=50", base, u0.EmbyUserID, libStr, deepOffset), "X-Emby-Token", u0.EmbyToken, "Items"},
		{"NAT_CJK_PREFIX", base + "/api/v1/search?q=" + cjkPrefix + "&limit=30", "Authorization", "Bearer " + u0.NativeToken, "items"},
		{"EMBY_CJK_PREFIX", base + "/Users/" + u0.EmbyUserID + "/Items?SearchTerm=" + cjkPrefix + "&Recursive=true&Limit=30", "X-Emby-Token", u0.EmbyToken, "Items"},
		{"NAT_EN_PREFIX", base + "/api/v1/search?q=Cosmos&limit=30", "Authorization", "Bearer " + u0.NativeToken, "items"},
		{"EMBY_EN_PREFIX", base + "/Users/" + u0.EmbyUserID + "/Items?SearchTerm=Cosmos&Recursive=true&Limit=30", "X-Emby-Token", u0.EmbyToken, "Items"},
		{"NAT_CJK_SUBSTR", base + "/api/v1/search?q=" + cjkSubstr + "&limit=30", "Authorization", "Bearer " + u0.NativeToken, "items"},
		{"NAT_EN_SUBSTR", base + "/api/v1/search?q=Odyssey&limit=30", "Authorization", "Bearer " + u0.NativeToken, "items"},
	}
	for _, c := range checks {
		n, ms, err := verifyJSONArray(client, c.url, c.hdrK, c.hdrV, c.key)
		if err != nil {
			return fmt.Errorf("sanity check %s failed: %w", c.name, err)
		}
		if n == 0 {
			return fmt.Errorf("sanity check %s returned 0 items", c.name)
		}
		fmt.Printf("  PASS %-16s count=%-3d latency=%.2fms\n", c.name, n, ms)
	}

	dur := time.Duration(durationSec) * time.Second
	subDur := max(dur/2, 3*time.Second)

	fmt.Printf("=== Benchmarks (%d items x %d users, %d concurrent workers, %ds/workload) ===\n",
		itemCount, len(users), concurrency, durationSec)

	var results []benchResult
	run := func(name string, d time.Duration, makeReq func(u userCred, seq int) (*http.Request, error)) {
		res := executeWorkload(client, users, name, concurrency, d, makeReq)
		results = append(results, res)
		fmt.Printf("%-32s rps=%7.1f  ok=%-6d err=%-3d p50=%5.1fms  p95=%5.1fms  p99=%5.1fms\n",
			res.Workload, res.RPS, res.OK, res.Errors, res.P50MS, res.P95MS, res.P99MS)
	}

	// W1: Home (Resume + Latest)
	run("GOBY_NAT_W1_HOME", dur, func(u userCred, _ int) (*http.Request, error) {
		req, err := http.NewRequest(http.MethodGet, base+"/api/v1/home", nil)
		if err == nil {
			req.Header.Set("Authorization", "Bearer "+u.NativeToken)
		}
		return req, err
	})
	run("GOBY_EMBY_W1_HOME_RESUME", dur, func(u userCred, _ int) (*http.Request, error) {
		req, err := http.NewRequest(http.MethodGet, base+"/Users/"+u.EmbyUserID+"/Items/Resume?Limit=20", nil)
		if err == nil {
			req.Header.Set("X-Emby-Token", u.EmbyToken)
		}
		return req, err
	})

	// W2: Deep Grid Pagination (offset = items/2)
	run("GOBY_NAT_W2_DEEP_GRID", dur, func(u userCred, _ int) (*http.Request, error) {
		req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/api/v1/libraries/%s/items?limit=50&offset=%d", base, libStr, deepOffset), nil)
		if err == nil {
			req.Header.Set("Authorization", "Bearer "+u.NativeToken)
		}
		return req, err
	})
	run("GOBY_EMBY_W2_DEEP_GRID", dur, func(u userCred, _ int) (*http.Request, error) {
		req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/Users/%s/Items?ParentId=%s&Recursive=true&IncludeItemTypes=Movie&SortBy=SortName&StartIndex=%d&Limit=50", base, u.EmbyUserID, libStr, deepOffset), nil)
		if err == nil {
			req.Header.Set("X-Emby-Token", u.EmbyToken)
		}
		return req, err
	})

	// W3: CJK Prefix Search ("星际")
	run("GOBY_NAT_W3_SEARCH_CJK", dur, func(u userCred, _ int) (*http.Request, error) {
		req, err := http.NewRequest(http.MethodGet, base+"/api/v1/search?q="+cjkPrefix+"&limit=30", nil)
		if err == nil {
			req.Header.Set("Authorization", "Bearer "+u.NativeToken)
		}
		return req, err
	})
	run("GOBY_EMBY_W3_SEARCH_CJK", dur, func(u userCred, _ int) (*http.Request, error) {
		req, err := http.NewRequest(http.MethodGet, base+"/Users/"+u.EmbyUserID+"/Items?SearchTerm="+cjkPrefix+"&Recursive=true&Limit=30", nil)
		if err == nil {
			req.Header.Set("X-Emby-Token", u.EmbyToken)
		}
		return req, err
	})

	// W4: English Prefix Search ("Cosmos")
	run("GOBY_NAT_W4_SEARCH_EN", dur, func(u userCred, _ int) (*http.Request, error) {
		req, err := http.NewRequest(http.MethodGet, base+"/api/v1/search?q=Cosmos&limit=30", nil)
		if err == nil {
			req.Header.Set("Authorization", "Bearer "+u.NativeToken)
		}
		return req, err
	})
	run("GOBY_EMBY_W4_SEARCH_EN", dur, func(u userCred, _ int) (*http.Request, error) {
		req, err := http.NewRequest(http.MethodGet, base+"/Users/"+u.EmbyUserID+"/Items?SearchTerm=Cosmos&Recursive=true&Limit=30", nil)
		if err == nil {
			req.Header.Set("X-Emby-Token", u.EmbyToken)
		}
		return req, err
	})

	// W5: Mixed 70% Read / 30% Playstate Write. Negotiate once per user
	// outside the timed region. Each user has one independent ordered stream.
	type benchSession struct {
		ItemID     int64  `json:"item_id"`
		PlaybackID string `json:"playback_id"`
		Intent     int64  `json:"intent_revision"`
		Plan       int64  `json:"plan_revision"`
		seq        atomic.Int64
	}
	sessions := make(map[int64]*benchSession, len(users))
	for i, u := range users {
		itemID := firstItemID + int64(i%min(itemCount, 1000))
		body := fmt.Sprintf(`{"item_id":%d,"client":{"containers":["mp4"],"video_codecs":["h264"],"audio_codecs":["aac"]}}`, itemID)
		req, err := http.NewRequest(http.MethodPost, base+"/api/v1/playback/sessions", bytes.NewBufferString(body))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+u.NativeToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		var session benchSession
		err = json.NewDecoder(resp.Body).Decode(&session)
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 || session.PlaybackID == "" || session.ItemID != itemID {
			return fmt.Errorf("W5 admission failed: status %d, decode %v", resp.StatusCode, err)
		}
		sessions[u.ID] = &session
	}
	run("GOBY_NAT_W5_MIXED_RW", dur, func(u userCred, seq int) (*http.Request, error) {
		slot := seq % 10
		if slot < 3 {
			s := sessions[u.ID]
			body := fmt.Sprintf(`{"item_id":%d,"playback_id":%q,"intent_revision":%d,"plan_revision":%d,"event_seq":%d,"presented":true,"position_ms":%d}`, s.ItemID, s.PlaybackID, s.Intent, s.Plan, s.seq.Add(1), 60000+int64(seq%500)*1000)
			req, err := http.NewRequest(http.MethodPost, base+"/api/v1/playback/progress", bytes.NewBufferString(body))
			if err == nil {
				req.Header.Set("Authorization", "Bearer "+u.NativeToken)
				req.Header.Set("Content-Type", "application/json")
			}
			return req, err
		}
		var target string
		switch slot {
		case 3, 4:
			target = base + "/api/v1/home"
		case 5, 6:
			target = fmt.Sprintf("%s/api/v1/libraries/%s/items?limit=50&offset=%d", base, libStr, deepOffset)
		default:
			target = base + "/api/v1/search?q=Cosmos&limit=30"
		}
		req, err := http.NewRequest(http.MethodGet, target, nil)
		if err == nil {
			req.Header.Set("Authorization", "Bearer "+u.NativeToken)
		}
		return req, err
	})
	run("GOBY_EMBY_W5_MIXED_RW", dur, func(u userCred, seq int) (*http.Request, error) {
		slot := seq % 10
		if slot < 3 {
			itemID := sessions[u.ID].ItemID
			ticks := (60000 + int64(seq%500)*1000) * 10000
			body := fmt.Sprintf(`{"ItemId":"%d","PositionTicks":%d}`, itemID, ticks)
			req, err := http.NewRequest(http.MethodPost, base+"/Sessions/Playing/Progress", bytes.NewBufferString(body))
			if err == nil {
				req.Header.Set("X-Emby-Token", u.EmbyToken)
				req.Header.Set("Content-Type", "application/json")
			}
			return req, err
		}
		var target string
		switch slot {
		case 3, 4:
			target = base + "/Users/" + u.EmbyUserID + "/Items/Resume?Limit=20"
		case 5, 6:
			target = fmt.Sprintf("%s/Users/%s/Items?ParentId=%s&Recursive=true&IncludeItemTypes=Movie&SortBy=SortName&StartIndex=%d&Limit=50", base, u.EmbyUserID, libStr, deepOffset)
		default:
			target = base + "/Users/" + u.EmbyUserID + "/Items?SearchTerm=Cosmos&Recursive=true&Limit=30"
		}
		req, err := http.NewRequest(http.MethodGet, target, nil)
		if err == nil {
			req.Header.Set("X-Emby-Token", u.EmbyToken)
		}
		return req, err
	})

	// Substring fallback checks (non-prefix CJK bigram + English trigram)
	run("GOBY_NAT_SUBSTR_CJK", subDur, func(u userCred, _ int) (*http.Request, error) {
		req, err := http.NewRequest(http.MethodGet, base+"/api/v1/search?q="+cjkSubstr+"&limit=30", nil)
		if err == nil {
			req.Header.Set("Authorization", "Bearer "+u.NativeToken)
		}
		return req, err
	})
	run("GOBY_NAT_SUBSTR_EN", subDur, func(u userCred, _ int) (*http.Request, error) {
		req, err := http.NewRequest(http.MethodGet, base+"/api/v1/search?q=Odyssey&limit=30", nil)
		if err == nil {
			req.Header.Set("Authorization", "Bearer "+u.NativeToken)
		}
		return req, err
	})

	if jsonOut != "" {
		rep := report{
			Items:       itemCount,
			Users:       len(users),
			Concurrency: concurrency,
			DurationSec: durationSec,
			Results:     results,
		}
		data, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(jsonOut, data, 0o644); err != nil {
			return err
		}
	}

	for _, r := range results {
		if r.Errors > 0 {
			return fmt.Errorf("workload %s had %d errors", r.Workload, r.Errors)
		}
	}
	return nil
}

func verifyJSONArray(client *http.Client, targetURL, hdrK, hdrV, arrayKey string) (int, float64, error) {
	req, err := http.NewRequest(http.MethodGet, targetURL, nil)
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set(hdrK, hdrV)
	t0 := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, 0, err
	}
	ms := float64(time.Since(t0).Microseconds()) / 1000.0
	if resp.StatusCode != http.StatusOK {
		return 0, ms, fmt.Errorf("status=%d body=%s", resp.StatusCode, string(body))
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return 0, ms, err
	}
	arr, ok := obj[arrayKey].([]any)
	if !ok {
		return 0, ms, fmt.Errorf("missing JSON array key %q", arrayKey)
	}
	return len(arr), ms, nil
}

func executeWorkload(
	client *http.Client,
	users []userCred,
	label string,
	concurrency int,
	dur time.Duration,
	makeReq func(u userCred, seq int) (*http.Request, error),
) benchResult {
	// Warmup prepared plans and HTTP keep-alive pool.
	for i := 0; i < concurrency*2; i++ {
		req, err := makeReq(users[i%len(users)], i)
		if err != nil {
			continue
		}
		resp, err := client.Do(req)
		if err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}

	var okCnt, errCnt atomic.Int64
	latCh := make([][]float64, concurrency)
	start := time.Now()
	deadline := start.Add(dur)

	var wg sync.WaitGroup
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func(wi int) {
			defer wg.Done()
			local := make([]float64, 0, 2048)
			seq := wi
			for time.Now().Before(deadline) {
				u := users[seq%len(users)]
				seq++
				t0 := time.Now()
				req, err := makeReq(u, seq)
				if err != nil {
					errCnt.Add(1)
					continue
				}
				resp, err := client.Do(req)
				if err != nil {
					errCnt.Add(1)
					continue
				}
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				dt := float64(time.Since(t0).Microseconds()) / 1000.0
				if resp.StatusCode >= 200 && resp.StatusCode < 300 {
					okCnt.Add(1)
					local = append(local, dt)
				} else {
					errCnt.Add(1)
				}
			}
			latCh[wi] = local
		}(w)
	}
	wg.Wait()
	elapsed := time.Since(start).Seconds()

	var all []float64
	for _, s := range latCh {
		all = append(all, s...)
	}
	sort.Float64s(all)
	pct := func(p float64) float64 {
		if len(all) == 0 {
			return 0
		}
		idx := int(float64(len(all)) * p)
		if idx >= len(all) {
			idx = len(all) - 1
		}
		return all[idx]
	}

	return benchResult{
		Workload: label,
		RPS:      float64(okCnt.Load()) / elapsed,
		OK:       okCnt.Load(),
		Errors:   errCnt.Load(),
		P50MS:    pct(0.50),
		P95MS:    pct(0.95),
		P99MS:    pct(0.99),
	}
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "catalog-scale-driver: "+format+"\n", args...)
	os.Exit(1)
}
