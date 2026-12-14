//go:build ignore

// Fixed-work loopback client for an isolated server seeded by media-plane-fixtures.py.
// Run in a separate cgroup sharing the server network namespace. Never log tokens.
package main

import (
	"bytes"
	"encoding/json"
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

const origin = "http://127.0.0.1:8096/emby/"
const viewers = 32

var client = http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: viewers}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
var token string

func request(path string, body []byte) *http.Request {
	method := "GET"
	if body != nil {
		method = "POST"
	}
	req, err := http.NewRequest(method, origin+path, bytes.NewReader(body))
	if err != nil {
		panic("invalid path")
	}
	req.Header.Set("X-Emby-Authorization", `MediaBrowser Client="LocalTest", Device="Bench", DeviceId="test1", Version="1.0"`)
	if token != "" {
		req.Header.Set("X-Emby-Token", token)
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
	if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(out) != nil {
		panic(fmt.Sprintf("setup %s status=%d", req.URL.Path, resp.StatusCode))
	}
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
	if len(os.Args) != 2 || os.Getenv("SERVER_CPU_STATS") == "" || os.Getenv("TEMP_PASS") == "" {
		panic("requires sample.mp4, TEMP_PASS and SERVER_CPU_STATS")
	}
	sample, err := os.ReadFile(os.Args[1])
	if err != nil || len(sample) < 4<<20 {
		panic("expected synthetic 1080p fixture")
	}
	auth, _ := json.Marshal(map[string]string{"Username": "tester", "Pw": os.Getenv("TEMP_PASS")})
	var login struct {
		AccessToken string
		User        struct{ ID string }
	}
	readJSON(request("Users/AuthenticateByName", auth), &login)
	token = login.AccessToken
	if token == "" || login.User.ID == "" {
		panic("missing test login")
	}
	grid := "Users/" + login.User.ID + "/Items?Recursive=true&IncludeItemTypes=Movie&SortBy=SortName&SortOrder=Ascending"
	var list struct {
		Items            []struct{ ID string }
		TotalRecordCount int
	}
	readJSON(request(grid+"&Limit=512", nil), &list)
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
			lats := make([]int64, viewers*attempts)
			var wg sync.WaitGroup
			startCPU := cpu()
			start := time.Now()
			for w := range viewers {
				wg.Go(func() {
					for i := range attempts {
						pos := w*attempts + i
						idx := (w + i*viewers) % len(list.Items)
						id := list.Items[idx].ID
						var req *http.Request
						var offset, length int
						if phase == "grid" {
							req = request(grid+"&Limit=24&StartIndex="+strconv.Itoa((w*24+i*24)%480), nil)
						} else {
							length = 1 << 20
							offset = (i % 4) * length
							if phase == "jump" || (phase == "mixed" && w >= 8) {
								length = 64 << 10
								offset = (i*15485863 + w*104729) % (len(sample) - length)
							} else {
								id = list.Items[w].ID
							}
							req = request("Videos/"+id+"/stream.mp4?Static=true", nil)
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
							ok = ok && resp.StatusCode == 200 && json.Unmarshal(b, &page) == nil && len(page.Items) == 24
						} else {
							ok = ok && resp.StatusCode == 206 && resp.Header.Get("Content-Range") == fmt.Sprintf("bytes %d-%d/%d", offset, offset+length-1, len(sample)) && bytes.Equal(b, sample[offset:offset+length])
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
				p := lats[:8*attempts]
				slices.Sort(p)
				fmt.Printf("bystander_p99_ms=%.3f ", float64(p[len(p)*99/100])/1e3)
			}
			slices.Sort(lats)
			fmt.Printf("phase=%s round=%d n=%d errors=%d rps=%.1f p99_ms=%.3f cpu_s=%.4f bytes=%d\n", phase, round, len(lats), errs.Load(), float64(len(lats))/elapsed.Seconds(), float64(lats[len(lats)*99/100])/1e3, float64(used)/1e6, delivered.Load())
		}
	}
	if failed.Load() {
		os.Exit(1)
	}
}
