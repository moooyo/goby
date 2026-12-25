//go:build ignore

// Fixed-work loopback client for an isolated server seeded by media-plane-fixtures.py.
// Run in a separate cgroup sharing the server network namespace. Never log tokens.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type embySession struct {
	token    string
	userID   string
	deviceID string
}

var (
	baseURL string
	client  http.Client
)

func embyOrigin() string {
	return strings.TrimRight(baseURL, "/") + "/emby/"
}

func request(sess embySession, path string, body []byte) *http.Request {
	method := http.MethodGet
	if body != nil {
		method = http.MethodPost
	}
	req, err := http.NewRequest(method, embyOrigin()+path, bytes.NewReader(body))
	if err != nil {
		panic("invalid path")
	}
	devID := sess.deviceID
	if devID == "" {
		devID = "test1"
	}
	req.Header.Set("X-Emby-Authorization", fmt.Sprintf(`MediaBrowser Client="LocalTest", Device="Bench", DeviceId=%q, Version="1.0"`, devID))
	if sess.token != "" {
		req.Header.Set("X-Emby-Token", sess.token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

func readJSON(req *http.Request, out any) {
	resp, err := client.Do(req)
	if err != nil {
		panic("setup HTTP failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(out) != nil {
		panic(fmt.Sprintf("setup %s status=%d", req.URL.Path, resp.StatusCode))
	}
}

func embyLogin(username, password, deviceID string) embySession {
	auth, _ := json.Marshal(map[string]string{"Username": username, "Pw": password})
	var login struct {
		AccessToken string `json:"AccessToken"`
		User        struct {
			ID string `json:"Id"`
		} `json:"User"`
	}
	readJSON(request(embySession{deviceID: deviceID}, "Users/AuthenticateByName", auth), &login)
	if login.AccessToken == "" || login.User.ID == "" {
		panic("missing test login")
	}
	return embySession{
		token:    login.AccessToken,
		userID:   login.User.ID,
		deviceID: deviceID,
	}
}

func provisionExtraUsers(adminUser, password string, totalUsers int) []string {
	usernames := make([]string, 0, totalUsers)
	usernames = append(usernames, adminUser)
	if totalUsers <= 1 {
		return usernames
	}

	root := strings.TrimRight(baseURL, "/")
	loginBody, _ := json.Marshal(map[string]any{
		"username":    adminUser,
		"password":    password,
		"client_name": "media-plane-driver",
		"device_id":   "media-plane-admin",
	})
	loginReq, err := http.NewRequest(http.MethodPost, root+"/api/v1/auth/login", bytes.NewReader(loginBody))
	if err != nil {
		panic("invalid login URL")
	}
	loginReq.Header.Set("Content-Type", "application/json")
	var adminLogin struct {
		AccessToken string `json:"access_token"`
	}
	readJSON(loginReq, &adminLogin)
	if adminLogin.AccessToken == "" {
		panic("missing native admin login token")
	}

	libsReq, err := http.NewRequest(http.MethodGet, root+"/admin/v1/libraries", nil)
	if err != nil {
		panic("invalid libraries URL")
	}
	libsReq.Header.Set("Authorization", "Bearer "+adminLogin.AccessToken)
	var libsResp struct {
		Libraries []struct {
			ID int64 `json:"id"`
		} `json:"libraries"`
	}
	readJSON(libsReq, &libsResp)
	libIDs := make([]int64, 0, len(libsResp.Libraries))
	for _, lib := range libsResp.Libraries {
		libIDs = append(libIDs, lib.ID)
	}
	if len(libIDs) == 0 {
		panic("no libraries available to grant benchmark viewers")
	}

	for i := 1; i < totalUsers; i++ {
		name := fmt.Sprintf("bench-u%d", i)
		payload, _ := json.Marshal(map[string]any{
			"username":          name,
			"password":          password,
			"role":              "user",
			"allow_transcode":   true,
			"allowed_libraries": libIDs,
		})
		req, err := http.NewRequest(http.MethodPost, root+"/admin/v1/users", bytes.NewReader(payload))
		if err != nil {
			panic("invalid create-user URL")
		}
		req.Header.Set("Authorization", "Bearer "+adminLogin.AccessToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			panic("create benchmark user HTTP failed")
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusConflict {
			panic(fmt.Sprintf("create benchmark user %s status=%d (use an admin account or pass -users=1 with -viewers <= GOBY_MAX_DOWNLOADS_PER_USER)", name, resp.StatusCode))
		}
		usernames = append(usernames, name)
	}
	return usernames
}

func cpu() int64 {
	var total int64
	for _, name := range strings.Fields(os.Getenv("SERVER_CPU_STATS")) {
		b, err := os.ReadFile(name)
		if err != nil {
			panic(err)
		}
		if !bytes.HasPrefix(b, []byte("usage_usec ")) {
			panic("missing cgroup usage_usec")
		}
		n, err := strconv.ParseInt(strings.Fields(string(b))[1], 10, 64)
		if err != nil {
			panic(err)
		}
		total += n
	}
	return total
}

func main() {
	flag.StringVar(&baseURL, "base-url", "http://127.0.0.1:8096", "Goby server base URL")
	adminUser := flag.String("admin-user", "tester", "primary Emby/admin username")
	viewers := flag.Int("viewers", 32, "total concurrent viewer goroutines")
	users := flag.Int("users", 0, "distinct Emby user accounts (0 = auto ceil(viewers/max-per-user))")
	maxPerUser := flag.Int("max-per-user", 4, "max concurrent viewers per user (matches default GOBY_MAX_DOWNLOADS_PER_USER=4)")
	flag.Parse()

	if flag.NArg() != 1 || os.Getenv("SERVER_CPU_STATS") == "" || os.Getenv("TEMP_PASS") == "" {
		panic("requires <sample.mp4>, TEMP_PASS and SERVER_CPU_STATS")
	}
	if *viewers < 1 || *maxPerUser < 1 {
		panic("viewers and max-per-user must be >= 1")
	}
	userCount := *users
	if userCount <= 0 {
		userCount = (*viewers + *maxPerUser - 1) / *maxPerUser
	}
	if userCount > *viewers {
		userCount = *viewers
	}

	client = http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			MaxIdleConnsPerHost: max(*viewers, 32),
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	sample, err := os.ReadFile(flag.Arg(0))
	if err != nil || len(sample) < 4<<20 {
		panic("expected synthetic 1080p fixture")
	}

	pass := os.Getenv("TEMP_PASS")
	usernames := provisionExtraUsers(*adminUser, pass, userCount)
	sessions := make([]embySession, len(usernames))
	for i, name := range usernames {
		sessions[i] = embyLogin(name, pass, fmt.Sprintf("bench-dev-%d", i+1))
	}

	primaryGrid := "Users/" + sessions[0].userID + "/Items?Recursive=true&IncludeItemTypes=Movie&SortBy=SortName&SortOrder=Ascending"
	var list struct {
		Items            []struct{ ID string }
		TotalRecordCount int
	}
	readJSON(request(sessions[0], primaryGrid+"&Limit=512", nil), &list)
	if len(list.Items) != 512 || list.TotalRecordCount != 512 {
		panic(fmt.Sprintf("expected 512 movies, got %d/%d", len(list.Items), list.TotalRecordCount))
	}

	var failed atomic.Bool
	for _, phase := range []string{"grid", "range", "jump", "mixed"} {
		for round := 0; round <= 3; round++ {
			attempts := 64
			if phase == "grid" {
				attempts = 32
			}
			if round == 0 {
				attempts = 4
			}
			var errs, delivered atomic.Int64
			lats := make([]int64, (*viewers)*attempts)
			var wg sync.WaitGroup
			startCPU := cpu()
			start := time.Now()
			for w := range *viewers {
				sess := sessions[w%len(sessions)]
				userGrid := "Users/" + sess.userID + "/Items?Recursive=true&IncludeItemTypes=Movie&SortBy=SortName&SortOrder=Ascending"
				wg.Go(func() {
					for i := range attempts {
						pos := w*attempts + i
						idx := (w + i*(*viewers)) % len(list.Items)
						id := list.Items[idx].ID
						var req *http.Request
						var offset, length int
						if phase == "grid" {
							req = request(sess, userGrid+"&Limit=24&StartIndex="+strconv.Itoa((w*24+i*24)%480), nil)
						} else {
							length = 1 << 20
							offset = (i % 4) * length
							if phase == "jump" || (phase == "mixed" && w >= 8) {
								length = 64 << 10
								offset = (i*15485863 + w*104729) % (len(sample) - length)
							} else {
								id = list.Items[w%len(list.Items)].ID
							}
							req = request(sess, "Videos/"+id+"/stream.mp4?Static=true", nil)
							req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+length-1))
						}
						t0 := time.Now()
						resp, err := client.Do(req)
						if err != nil {
							errs.Add(1)
							continue
						}
						b, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
						resp.Body.Close()
						lats[pos] = time.Since(t0).Microseconds()
						ok := err == nil
						if phase == "grid" {
							var page struct{ Items []json.RawMessage }
							ok = ok && resp.StatusCode == http.StatusOK && json.Unmarshal(b, &page) == nil && len(page.Items) == 24
						} else {
							ok = ok && resp.StatusCode == http.StatusPartialContent && resp.Header.Get("Content-Range") == fmt.Sprintf("bytes %d-%d/%d", offset, offset+length-1, len(sample)) && bytes.Equal(b, sample[offset:offset+length])
						}
						if !ok {
							if errs.Add(1) == 1 {
								fmt.Printf("unexpected status=%d bytes=%d\n", resp.StatusCode, len(b))
							}
							continue
						}
						delivered.Add(int64(len(b)))
					}
				})
			}
			wg.Wait()
			elapsed := time.Since(start)
			used := cpu() - startCPU
			if errs.Load() != 0 {
				failed.Store(true)
			}
			if round == 0 && failed.Load() {
				panic("warm-up failed")
			}
			if round == 0 {
				continue
			}
			if phase == "mixed" {
				bystanders := min(8, *viewers)
				p := slices.Clone(lats[:bystanders*attempts])
				slices.Sort(p)
				fmt.Printf("bystander_p99_ms=%.3f ", float64(p[len(p)*99/100])/1e3)
			}
			slices.Sort(lats)
			fmt.Printf("phase=%s round=%d users=%d viewers=%d n=%d errors=%d rps=%.1f p99_ms=%.3f cpu_s=%.4f bytes=%d\n",
				phase, round, len(sessions), *viewers, len(lats), errs.Load(),
				float64(len(lats))/elapsed.Seconds(), float64(lats[len(lats)*99/100])/1e3,
				float64(used)/1e6, delivered.Load())
		}
	}
	if failed.Load() {
		os.Exit(1)
	}
}
