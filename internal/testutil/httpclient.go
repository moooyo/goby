package testutil

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"
)

// NewNoRedirectClient returns an *http.Client that fails if any redirect is attempted.
func NewNoRedirectClient() *http.Client {
	return &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(req *http.Request, _ []*http.Request) error {
			return fmt.Errorf("unexpected HTTP redirect to %s", req.URL.String())
		},
	}
}

// MustNewReq constructs an *http.Request and panics on invalid inputs.
func MustNewReq(method, rawURL string) *http.Request {
	req, err := http.NewRequest(method, rawURL, nil)
	if err != nil {
		panic(err)
	}
	return req
}

// MustDoReq executes an HTTP request with optional Bearer token and JSON body.
func MustDoReq(t testing.TB, client *http.Client, method, rawURL, bearerToken string, body any) *http.Response {
	t.Helper()
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal %s %s body: %v", method, rawURL, err)
		}
		r = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, rawURL, r)
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, rawURL, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+bearerToken)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, rawURL, err)
	}
	return resp
}

// DoJSON executes a JSON request, asserts wantStatus, and optionally decodes the response into out.
func DoJSON(t testing.TB, client *http.Client, method, rawURL, bearerToken string, body any, wantStatus int, out any) {
	t.Helper()
	resp := MustDoReq(t, client, method, rawURL, bearerToken, body)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != wantStatus {
		t.Fatalf("%s %s: expected status %d, got %d (body: %s)", method, rawURL, wantStatus, resp.StatusCode, string(raw))
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatalf("%s %s: decode response: %v (body: %s)", method, rawURL, err, string(raw))
		}
	}
}

// FetchBytes executes an unauthenticated GET request, asserts wantStatus, and returns the body bytes.
func FetchBytes(t testing.TB, client *http.Client, rawURL string, wantStatus int) []byte {
	t.Helper()
	resp := MustDoReq(t, client, http.MethodGet, rawURL, "", nil)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != wantStatus {
		t.Fatalf("GET %s: expected status %d, got %d (body: %s)", rawURL, wantStatus, resp.StatusCode, string(raw))
	}
	return raw
}

// AssertStatus fails t if resp.StatusCode != want, printing the response body.
func AssertStatus(t testing.TB, resp *http.Response, want int) {
	t.Helper()
	if resp.StatusCode != want {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected status %d, got %d (body: %s)", want, resp.StatusCode, string(body))
	}
}

// EmbyPost executes an X-Emby-Token JSON POST request and asserts wantStatus.
func EmbyPost(t testing.TB, client *http.Client, rawURL, token string, body any, wantStatus int) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal emby body: %v", err)
	}
	req, _ := http.NewRequest(http.MethodPost, rawURL, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Emby-Token", token)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", rawURL, err)
	}
	defer resp.Body.Close()
	AssertStatus(t, resp, wantStatus)
}

// EmbyGetJSON executes an X-Emby-Token GET request, asserts 200 OK, and decodes JSON into out.
func EmbyGetJSON(t testing.TB, client *http.Client, rawURL, token string, out any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, rawURL, nil)
	req.Header.Set("X-Emby-Token", token)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", rawURL, err)
	}
	defer resp.Body.Close()
	AssertStatus(t, resp, http.StatusOK)
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		t.Fatalf("decode %s: %v", rawURL, err)
	}
}

// WaitUntil polls cond every 15ms until it returns true or timeout elapses.
func WaitUntil(t testing.TB, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("condition not satisfied within %s", timeout)
}
