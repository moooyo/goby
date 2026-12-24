package storage

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/platform/netguard"
)

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(data))
	return mac.Sum(nil)
}

func sigV4Escape(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	const upperHex = "0123456789ABCDEF"
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(upperHex[c>>4])
			b.WriteByte(upperHex[c&0x0F])
		}
	}
	return b.String()
}

// verifySigV4PresignedGetURL independently computes the AWS SigV4 query-string
// canonical request and signature with UNSIGNED-PAYLOAD and asserts exact parity.
func verifySigV4PresignedGetURL(
	t *testing.T,
	rawURL string,
	accessKey, secretKey, region, wantToken string,
) *url.URL {
	t.Helper()

	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse presigned URL %q: %v", rawURL, err)
	}
	q := u.Query()

	if got := q.Get("X-Amz-Algorithm"); got != "AWS4-HMAC-SHA256" {
		t.Fatalf("X-Amz-Algorithm = %q, want AWS4-HMAC-SHA256", got)
	}
	if got := q.Get("X-Amz-SignedHeaders"); got != "host" {
		t.Fatalf("X-Amz-SignedHeaders = %q, want host", got)
	}
	amzDate := q.Get("X-Amz-Date")
	if len(amzDate) != 16 || amzDate[8] != 'T' || amzDate[15] != 'Z' {
		t.Fatalf("invalid X-Amz-Date %q", amzDate)
	}
	dateStamp := amzDate[:8]
	wantCred := accessKey + "/" + dateStamp + "/" + region + "/s3/aws4_request"
	if got := q.Get("X-Amz-Credential"); got != wantCred {
		t.Fatalf("X-Amz-Credential = %q, want %q", got, wantCred)
	}
	if got := q.Get("X-Amz-Security-Token"); got != wantToken {
		t.Fatalf("X-Amz-Security-Token = %q, want %q", got, wantToken)
	}

	gotSig := q.Get("X-Amz-Signature")
	if len(gotSig) != 64 {
		t.Fatalf("X-Amz-Signature = %q (len %d), want 64 hex chars", gotSig, len(gotSig))
	}

	type kv struct{ k, v string }
	var pairs []kv
	for k, vals := range q {
		if k == "X-Amz-Signature" {
			continue
		}
		ek := sigV4Escape(k)
		for _, v := range vals {
			pairs = append(pairs, kv{k: ek, v: sigV4Escape(v)})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k != pairs[j].k {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v < pairs[j].v
	})
	var cq strings.Builder
	for i, p := range pairs {
		if i > 0 {
			cq.WriteByte('&')
		}
		cq.WriteString(p.k)
		cq.WriteByte('=')
		cq.WriteString(p.v)
	}

	canonicalURI := u.EscapedPath()
	if canonicalURI == "" {
		canonicalURI = "/"
	}
	canonicalReq := strings.Join([]string{
		http.MethodGet,
		canonicalURI,
		cq.String(),
		"host:" + u.Host + "\n",
		"host",
		"UNSIGNED-PAYLOAD",
	}, "\n")

	reqHash := sha256.Sum256([]byte(canonicalReq))
	scope := dateStamp + "/" + region + "/s3/aws4_request"
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		hex.EncodeToString(reqHash[:]),
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+secretKey), dateStamp)
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, "s3")
	kSigning := hmacSHA256(kService, "aws4_request")
	wantSig := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	if gotSig != wantSig {
		t.Fatalf("X-Amz-Signature mismatch:\ngot:  %s\nwant: %s\ncanonicalReq:\n%s", gotSig, wantSig, canonicalReq)
	}
	return u
}

func TestS3BackendPresignGetURLPathAndVirtualHostStyles(t *testing.T) {
	const (
		ak     = "AKIAIOSFODNN7EXAMPLE"
		sk     = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
		tok    = "FwoGZXIvYXdzEBYaDTestSessionToken=="
		region = "us-west-2"
	)

	t.Run("path-style custom endpoint with prefix, special chars, and session token", func(t *testing.T) {
		b, err := NewS3Backend(S3Config{
			Bucket:          "media-bucket",
			Prefix:          "movies/4k",
			Endpoint:        "http://127.0.0.1:9000",
			Region:          region,
			AccessKeyID:     ak,
			SecretAccessKey: sk,
			SessionToken:    tok,
			UsePathStyle:    true,
			NetguardOpts:    &netguard.Options{AllowLoopback: true, AllowPrivate: true},
		})
		if err != nil {
			t.Fatalf("NewS3Backend: %v", err)
		}
		defer func() { _ = b.Close() }()

		raw, err := b.PresignGetURL(context.Background(), "Sci-Fi/The Matrix (1999) + 进击.mkv", 15*time.Minute)
		if err != nil {
			t.Fatalf("PresignGetURL: %v", err)
		}

		u := verifySigV4PresignedGetURL(t, raw, ak, sk, region, tok)
		if u.Host != "127.0.0.1:9000" {
			t.Fatalf("host = %q, want 127.0.0.1:9000", u.Host)
		}
		wantPath := "/media-bucket/movies/4k/Sci-Fi/The Matrix (1999) + 进击.mkv"
		if u.Path != wantPath {
			t.Fatalf("path = %q, want %q", u.Path, wantPath)
		}
		if strings.Contains(u.EscapedPath(), " ") {
			t.Fatalf("escaped path still contains raw space: %q", u.EscapedPath())
		}
		if got := u.Query().Get("X-Amz-Expires"); got != "900" {
			t.Fatalf("X-Amz-Expires = %q, want 900", got)
		}
	})

	t.Run("virtual-hosted-style custom endpoint", func(t *testing.T) {
		b, err := NewS3Backend(S3Config{
			Bucket:           "media-bucket",
			Endpoint:         "https://s3.example.test",
			Region:           region,
			AccessKeyID:      ak,
			SecretAccessKey:  sk,
			VirtualHostStyle: true,
		})
		if err != nil {
			t.Fatalf("NewS3Backend: %v", err)
		}
		defer func() { _ = b.Close() }()

		raw, err := b.PresignGetURL(context.Background(), "shows/ep 01.mp4", 10*time.Minute)
		if err != nil {
			t.Fatalf("PresignGetURL: %v", err)
		}

		u := verifySigV4PresignedGetURL(t, raw, ak, sk, region, "")
		if u.Host != "media-bucket.s3.example.test" {
			t.Fatalf("host = %q, want media-bucket.s3.example.test", u.Host)
		}
		if u.Path != "/shows/ep 01.mp4" {
			t.Fatalf("path = %q, want /shows/ep 01.mp4", u.Path)
		}
		if got := u.Query().Get("X-Amz-Expires"); got != "600" {
			t.Fatalf("X-Amz-Expires = %q, want 600", got)
		}
	})

	t.Run("virtual-hosted-style default AWS endpoint", func(t *testing.T) {
		b, err := NewS3Backend(S3Config{
			Bucket:          "goby-archive",
			Region:          "eu-central-1",
			AccessKeyID:     ak,
			SecretAccessKey: sk,
		})
		if err != nil {
			t.Fatalf("NewS3Backend: %v", err)
		}
		defer func() { _ = b.Close() }()

		raw, err := b.PresignGetURL(context.Background(), "film.mkv", 2*time.Hour)
		if err != nil {
			t.Fatalf("PresignGetURL: %v", err)
		}

		u := verifySigV4PresignedGetURL(t, raw, ak, sk, "eu-central-1", "")
		if u.Host != "goby-archive.s3.eu-central-1.amazonaws.com" {
			t.Fatalf("host = %q, want goby-archive.s3.eu-central-1.amazonaws.com", u.Host)
		}
		if u.Path != "/film.mkv" {
			t.Fatalf("path = %q, want /film.mkv", u.Path)
		}
		if got := u.Query().Get("X-Amz-Expires"); got != "7200" {
			t.Fatalf("X-Amz-Expires = %q, want 7200", got)
		}
	})
}

func TestS3BackendPresignGetURLExpiryClampingAndErrors(t *testing.T) {
	b, err := NewS3Backend(S3Config{
		Bucket:          "clamp-bucket",
		Endpoint:        "http://127.0.0.1:9000",
		Region:          "us-east-1",
		AccessKeyID:     "AKIAEXAMPLE",
		SecretAccessKey: "SECRETEXAMPLE",
		UsePathStyle:    true,
		NetguardOpts:    &netguard.Options{AllowLoopback: true, AllowPrivate: true},
	})
	if err != nil {
		t.Fatalf("NewS3Backend: %v", err)
	}
	defer func() { _ = b.Close() }()

	cases := []struct {
		name    string
		expiry  time.Duration
		wantSec string
	}{
		{"negative clamped to 1s", -5 * time.Second, "1"},
		{"zero clamped to 1s", 0, "1"},
		{"subsecond clamped to 1s", 250 * time.Millisecond, "1"},
		{"exact min 1s", time.Second, "1"},
		{"exact max 7d", 7 * 24 * time.Hour, "604800"},
		{"above max clamped to 7d", 14 * 24 * time.Hour, "604800"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := b.PresignGetURL(context.Background(), "clip.mp4", tc.expiry)
			if err != nil {
				t.Fatalf("PresignGetURL: %v", err)
			}
			u := verifySigV4PresignedGetURL(t, raw, "AKIAEXAMPLE", "SECRETEXAMPLE", "us-east-1", "")
			if got := u.Query().Get("X-Amz-Expires"); got != tc.wantSec {
				t.Fatalf("X-Amz-Expires = %q, want %q", got, tc.wantSec)
			}
		})
	}

	if _, err := b.PresignGetURL(context.Background(), "../escape.mkv", time.Minute); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("invalid path err = %v, want ErrInvalidPath", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := b.PresignGetURL(canceledCtx, "clip.mp4", time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx err = %v, want context.Canceled", err)
	}
}

func TestS3BackendPresignGetURLHTTPGetRoundTrip(t *testing.T) {
	const (
		ak      = "AKIAROUNDTRIP"
		sk      = "SECRETROUNDTRIPKEY"
		region  = "ap-northeast-1"
		payload = "goby-presigned-s3-media-bytes-0123456789"
	)

	var seenMethod, seenPath string
	var seenQuery url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenMethod = r.Method
		seenPath = r.URL.Path
		seenQuery = r.URL.Query()
		if rng := r.Header.Get("Range"); rng == "bytes=5-13" {
			w.Header().Set("Content-Range", "bytes 5-13/40")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, payload[5:14])
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, payload)
	}))
	defer srv.Close()

	b, err := NewS3Backend(S3Config{
		Bucket:          "live-bucket",
		Prefix:          "lib",
		Endpoint:        srv.URL,
		Region:          region,
		AccessKeyID:     ak,
		SecretAccessKey: sk,
		UsePathStyle:    true,
		HTTPClient:      srv.Client(),
		NetguardOpts:    &netguard.Options{AllowLoopback: true, AllowPrivate: true},
	})
	if err != nil {
		t.Fatalf("NewS3Backend: %v", err)
	}
	defer func() { _ = b.Close() }()

	// Compile-time check against the exact presigner interface used by internal/core/media/rust_jobs.go.
	var _ interface {
		PresignGetURL(ctx context.Context, relPath string, ttl time.Duration) (string, error)
	} = b

	presignedURL, err := b.PresignGetURL(context.Background(), "movies/sample 01.mkv", 15*time.Minute)
	if err != nil {
		t.Fatalf("PresignGetURL: %v", err)
	}
	verifySigV4PresignedGetURL(t, presignedURL, ak, sk, region, "")

	resp, err := srv.Client().Get(presignedURL)
	if err != nil {
		t.Fatalf("HTTP GET presigned URL: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if string(body) != payload {
		t.Fatalf("body = %q, want %q", string(body), payload)
	}
	if seenMethod != http.MethodGet {
		t.Fatalf("server saw method %q, want GET", seenMethod)
	}
	if seenPath != "/live-bucket/lib/movies/sample 01.mkv" {
		t.Fatalf("server saw path %q, want /live-bucket/lib/movies/sample 01.mkv", seenPath)
	}
	for _, key := range []string{
		"X-Amz-Algorithm",
		"X-Amz-Credential",
		"X-Amz-Date",
		"X-Amz-Expires",
		"X-Amz-SignedHeaders",
		"X-Amz-Signature",
	} {
		if seenQuery.Get(key) == "" {
			t.Fatalf("server missing required query param %s in %v", key, seenQuery)
		}
	}

	// Range GET on the same presigned URL must succeed without altering signed headers (host-only).
	rangeReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, presignedURL, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	rangeReq.Header.Set("Range", "bytes=5-13")
	rangeResp, err := srv.Client().Do(rangeReq)
	if err != nil {
		t.Fatalf("HTTP Range GET presigned URL: %v", err)
	}
	rangeBody, err := io.ReadAll(rangeResp.Body)
	_ = rangeResp.Body.Close()
	if err != nil {
		t.Fatalf("read range body: %v", err)
	}
	if rangeResp.StatusCode != http.StatusPartialContent {
		t.Fatalf("range status = %d, want 206", rangeResp.StatusCode)
	}
	if string(rangeBody) != "presigned" {
		t.Fatalf("range body = %q, want %q", string(rangeBody), "presigned")
	}
}

func TestS3BackendPresignGetURLNetguardPolicy(t *testing.T) {
	const (
		ak     = "AKIASECURITYTEST"
		sk     = "SECRETSECURITYTESTKEY"
		region = "us-east-1"
	)

	blockedCases := []struct {
		name         string
		endpoint     string
		ngOpts       *netguard.Options
		customClient *http.Client
	}{
		{
			name:     "cloud IMDS blocked under default netguard policy",
			endpoint: "http://169.254.169.254",
		},
		{
			name:     "cloud IMDS blocked even with AllowLoopback and AllowPrivate",
			endpoint: "http://169.254.169.254:80",
			ngOpts:   &netguard.Options{AllowLoopback: true, AllowPrivate: true},
		},
		{
			name:         "cloud IMDS blocked even with custom HTTPClient",
			endpoint:     "http://169.254.169.254",
			customClient: &http.Client{},
		},
		{
			name:     "IPv4 loopback blocked under default netguard policy",
			endpoint: "http://127.0.0.1:9000",
		},
		{
			name:         "IPv4 loopback blocked even with custom HTTPClient under default netguard policy",
			endpoint:     "http://127.0.0.1:9000",
			customClient: &http.Client{},
		},
		{
			name:     "IPv6 loopback blocked under default netguard policy",
			endpoint: "http://[::1]:9000",
		},
		{
			name:     "localhost blocked under default netguard policy",
			endpoint: "http://localhost:9000",
		},
		{
			name:     "link-local IPv6 blocked under default netguard policy",
			endpoint: "http://[fe80::1]:9000",
		},
		{
			name:     "private RFC1918 blocked when AllowPrivate is false",
			endpoint: "http://10.0.0.5:9000",
			ngOpts:   &netguard.Options{AllowPrivate: false},
		},
	}

	for _, tc := range blockedCases {
		t.Run(tc.name, func(t *testing.T) {
			b, err := NewS3Backend(S3Config{
				Bucket:          "sec-bucket",
				Endpoint:        tc.endpoint,
				Region:          region,
				AccessKeyID:     ak,
				SecretAccessKey: sk,
				UsePathStyle:    true,
				HTTPClient:      tc.customClient,
				NetguardOpts:    tc.ngOpts,
			})
			if err != nil {
				t.Fatalf("NewS3Backend: %v", err)
			}
			defer func() { _ = b.Close() }()

			raw, err := b.PresignGetURL(context.Background(), "movies/clip.mkv", 5*time.Minute)
			if !errors.Is(err, netguard.ErrBlockedAddress) {
				t.Fatalf("PresignGetURL(%s) = (%q, %v), want netguard.ErrBlockedAddress", tc.endpoint, raw, err)
			}
		})
	}

	t.Run("LAN private endpoint allowed under default netguard policy", func(t *testing.T) {
		b, err := NewS3Backend(S3Config{
			Bucket:          "lan-bucket",
			Endpoint:        "http://10.0.0.5:9000",
			Region:          region,
			AccessKeyID:     ak,
			SecretAccessKey: sk,
			UsePathStyle:    true,
		})
		if err != nil {
			t.Fatalf("NewS3Backend: %v", err)
		}
		defer func() { _ = b.Close() }()

		raw, err := b.PresignGetURL(context.Background(), "movies/clip.mkv", 5*time.Minute)
		if err != nil {
			t.Fatalf("PresignGetURL(LAN): %v", err)
		}
		verifySigV4PresignedGetURL(t, raw, ak, sk, region, "")
	})

	t.Run("default transport disables env proxy to preserve netguard SSRF", func(t *testing.T) {
		t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
		b, err := NewS3Backend(S3Config{
			Bucket:          "proxy-bucket",
			Endpoint:        "http://10.0.0.5:9000",
			Region:          region,
			AccessKeyID:     ak,
			SecretAccessKey: sk,
			UsePathStyle:    true,
		})
		if err != nil {
			t.Fatalf("NewS3Backend: %v", err)
		}
		defer func() { _ = b.Close() }()

		tr, ok := b.httpClient.Transport.(*http.Transport)
		if !ok || tr.Proxy != nil {
			t.Fatalf("S3 default transport Proxy must be nil, got %T (Proxy!=nil)", b.httpClient.Transport)
		}
	})
}
