package providerext

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode:    status,
		Header:        http.Header{"Content-Type": []string{"application/json"}},
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
	}
}

const bangumiManifestJSON = `{
  "version": "goby.provider.v1",
  "id": "bangumi-v0",
  "name": "Bangumi",
  "kind": "metadata",
  "allowed_hosts": ["api.bgm.tv", "lain.bgm.tv"],
  "rate_limit_per_second": 2.0,
  "secrets": ["access_token"],
  "search": {
    "method": "GET",
    "host": "api.bgm.tv",
    "path_template": "/search/subject/{{query}}",
    "query_templates": {
      "type": "2",
      "responseGroup": "large",
      "year": "{{year}}"
    },
    "header_templates": {
      "Authorization": "Bearer {{secret:access_token}}",
      "User-Agent": "goby/providerext"
    },
    "results_path": "list",
    "mapping": {
      "external_id": "id",
      "title": "name_cn",
      "original_title": "name",
      "overview": "summary",
      "year": "air_date",
      "rating": "rating.score",
      "poster_url": "images.large",
      "backdrop_url": "images.common"
    }
  },
  "detail": {
    "method": "GET",
    "host": "api.bgm.tv",
    "path_template": "/v0/subjects/{{external_id}}",
    "header_templates": {
      "Authorization": "Bearer {{secret:access_token}}",
      "Accept-Language": "{{lang}}"
    },
    "mapping": {
      "external_id": "id",
      "title": "name_cn",
      "original_title": "name",
      "overview": "summary",
      "year": "date",
      "rating": "rating.score",
      "genres": "meta_tags[*]",
      "tags": "tags[*].name",
      "poster_url": "images.large",
      "backdrop_url": "images.medium"
    }
  }
}`

const tvdbManifestJSON = `{
  "version": "goby.provider.v1",
  "id": "thetvdb-v4",
  "name": "TheTVDB v4",
  "kind": "metadata",
  "allowed_hosts": ["api4.thetvdb.com", "artworks.thetvdb.com"],
  "rate_limit_per_second": 5.0,
  "secrets": ["api_token"],
  "search": {
    "method": "GET",
    "host": "api4.thetvdb.com",
    "path_template": "/v4/search",
    "query_templates": {
      "query": "{{query}}",
      "year": "{{year}}",
      "language": "{{lang}}"
    },
    "header_templates": {
      "Authorization": "Bearer {{secret:api_token}}"
    },
    "results_path": "data",
    "mapping": {
      "external_id": "tvdb_id",
      "title": "name",
      "overview": "overview",
      "year": "year",
      "poster_url": "image_url"
    }
  },
  "detail": {
    "method": "GET",
    "host": "api4.thetvdb.com",
    "path_template": "/v4/series/{{external_id}}/extended",
    "header_templates": {
      "Authorization": "Bearer {{secret:api_token}}"
    },
    "results_path": "data",
    "mapping": {
      "external_id": "id",
      "title": "name",
      "original_title": "originalName",
      "overview": "overview",
      "year": "firstAired",
      "rating": "score",
      "genres": "genres[*].name",
      "tags": "tags[*].name",
      "poster_url": "image",
      "backdrop_url": "artworks[0].image"
    }
  }
}`

func TestParseManifestValid(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		id   string
		kind ProviderKind
	}{
		{name: "bangumi", raw: bangumiManifestJSON, id: "bangumi-v0", kind: KindMetadata},
		{name: "tvdb", raw: tvdbManifestJSON, id: "thetvdb-v4", kind: KindMetadata},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, err := ParseManifest([]byte(tc.raw))
			if err != nil {
				t.Fatalf("ParseManifest(%s) unexpected error: %v", tc.name, err)
			}
			if m.Version != ManifestVersion || m.ID != tc.id || m.Kind != tc.kind {
				t.Fatalf("parsed manifest mismatch: %+v", m)
			}
		})
	}
}

func TestParseManifestRejections(t *testing.T) {
	baseManifest := func() Manifest {
		m, err := ParseManifest([]byte(bangumiManifestJSON))
		if err != nil {
			t.Fatalf("parse base manifest: %v", err)
		}
		return m
	}

	t.Run("unknown JSON field", func(t *testing.T) {
		raw := `{"version":"goby.provider.v1","id":"test","name":"Test","kind":"metadata","allowed_hosts":["api.bgm.tv"],"rate_limit_per_second":1,"unknown_key":true}`
		_, err := ParseManifest([]byte(raw))
		assertValidationError(t, err)
	})

	t.Run("trailing JSON data", func(t *testing.T) {
		_, err := ParseManifest([]byte(bangumiManifestJSON + ` {"extra":1}`))
		assertValidationError(t, err)
	})

	t.Run("exceeds MaxManifestBytes", func(t *testing.T) {
		oversized := bytes.Repeat([]byte(" "), MaxManifestBytes+1)
		_, err := ParseManifest(oversized)
		assertValidationError(t, err)
	})

	t.Run("empty payload", func(t *testing.T) {
		_, err := ParseManifest(nil)
		assertValidationError(t, err)
	})

	badHosts := []string{
		"*.bgm.tv",
		"127.0.0.1",
		"1.1.1.1",
		"0177.0.0.1",
		"::1",
		"[::1]",
		"localhost",
		"api.localhost",
		"meta.local",
		"service.internal",
		"nas.home.arpa",
		"intranet",
		"api.bgm.tv:443",
		"https://api.bgm.tv",
		"API.BGM.TV",
		"api.bgm.tv/v0",
		".api.bgm.tv",
		"api.bgm.tv.",
		"-api.bgm.tv",
	}
	for _, host := range badHosts {
		t.Run("bad_host_"+host, func(t *testing.T) {
			m := baseManifest()
			m.AllowedHosts = []string{host}
			m.Search.Host = host
			m.Detail.Host = host
			assertValidationError(t, m.Validate())
		})
	}

	t.Run("too many allowed hosts", func(t *testing.T) {
		m := baseManifest()
		m.AllowedHosts = []string{"a.example.com", "b.example.com", "c.example.com", "d.example.com", "e.example.com"}
		assertValidationError(t, m.Validate())
	})

	badIDs := []string{"", "Bangumi", "bad_id", "-leading", "trailing-", "double--hyphen", strings.Repeat("a", MaxIDLength+1)}
	for _, id := range badIDs {
		t.Run("bad_id_"+id, func(t *testing.T) {
			m := baseManifest()
			m.ID = id
			assertValidationError(t, m.Validate())
		})
	}

	for _, method := range []string{"POST", "PUT", "DELETE", "PATCH", "HEAD", "get", ""} {
		t.Run("bad_method_"+method, func(t *testing.T) {
			m := baseManifest()
			m.Search.Method = method
			assertValidationError(t, m.Validate())
		})
	}

	for _, hdr := range []string{"Host", "host", "Cookie", "COOKIE", "Content-Length", "Transfer-Encoding", "Proxy-Authorization", "Connection"} {
		t.Run("forbidden_header_"+hdr, func(t *testing.T) {
			m := baseManifest()
			m.Search.HeaderTemplates[hdr] = "evil"
			assertValidationError(t, m.Validate())
		})
	}

	t.Run("CRLF injection in header template", func(t *testing.T) {
		m := baseManifest()
		m.Search.HeaderTemplates["X-Test"] = "ok\r\nX-Injected: 1"
		assertValidationError(t, m.Validate())
	})

	t.Run("CRLF injection in query template", func(t *testing.T) {
		m := baseManifest()
		m.Search.QueryTemplates["q"] = "{{query}}\nfoo"
		assertValidationError(t, m.Validate())
	})

	t.Run("undeclared secret in header template", func(t *testing.T) {
		m := baseManifest()
		m.Search.HeaderTemplates["X-API-Key"] = "{{secret:undeclared_key}}"
		assertValidationError(t, m.Validate())
	})

	t.Run("unknown placeholder in query template", func(t *testing.T) {
		m := baseManifest()
		m.Search.QueryTemplates["q"] = "{{env_var}}"
		assertValidationError(t, m.Validate())
	})

	t.Run("endpoint host not in allowed_hosts", func(t *testing.T) {
		m := baseManifest()
		m.Search.Host = "evil.example.com"
		assertValidationError(t, m.Validate())
	})

	t.Run("path template traversal", func(t *testing.T) {
		m := baseManifest()
		m.Search.PathTemplate = "/v0/../admin"
		assertValidationError(t, m.Validate())
	})

	for _, rate := range []float64{-1, 0, 0.09, 10.01, math.NaN(), math.Inf(1)} {
		t.Run(fmt.Sprintf("bad_rate_%v", rate), func(t *testing.T) {
			m := baseManifest()
			m.RateLimitPerSecond = rate
			assertValidationError(t, m.Validate())
		})
	}

	t.Run("too many secrets", func(t *testing.T) {
		m := baseManifest()
		m.Secrets = []string{"a", "b", "c", "d", "e"}
		assertValidationError(t, m.Validate())
	})

	t.Run("too many query templates", func(t *testing.T) {
		m := baseManifest()
		m.Search.QueryTemplates = make(map[string]string, MaxQueryParams+1)
		for i := range MaxQueryParams + 1 {
			m.Search.QueryTemplates[fmt.Sprintf("k%d", i)] = "v"
		}
		assertValidationError(t, m.Validate())
	})

	t.Run("too many header templates", func(t *testing.T) {
		m := baseManifest()
		m.Search.HeaderTemplates = make(map[string]string, MaxHeaderTemplates+1)
		for i := range MaxHeaderTemplates + 1 {
			m.Search.HeaderTemplates[fmt.Sprintf("X-Hdr-%d", i)] = "v"
		}
		assertValidationError(t, m.Validate())
	})

	t.Run("mapping JSON path exceeds depth limit", func(t *testing.T) {
		m := baseManifest()
		m.Search.Mapping.Title = strings.Repeat("a.", MaxJSONPathDepth) + "b"
		assertValidationError(t, m.Validate())
	})

	t.Run("mapping JSON path exceeds length limit", func(t *testing.T) {
		m := baseManifest()
		m.Search.Mapping.Title = strings.Repeat("a", MaxJSONPathLength+1)
		assertValidationError(t, m.Validate())
	})

	t.Run("neither search nor detail configured", func(t *testing.T) {
		m := baseManifest()
		m.Search = nil
		m.Detail = nil
		assertValidationError(t, m.Validate())
	})
}

func assertValidationError(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected validation error, got nil")
	}
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("expected *ValidationError, got %T: %v", err, err)
	}
	if !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("expected errors.Is(err, ErrInvalidManifest), got %v", err)
	}
}

func TestTemplateExpansionSafety(t *testing.T) {
	vars := map[string]string{
		"query":       "Steins;Gate / Zero?a=1#frag",
		"year":        "2011",
		"external_id": "10380/../../admin",
		"lang":        "zh-CN",
	}
	secrets := map[string]string{
		"token": "s3cr3t-value",
	}

	gotPath, err := ExpandPathTemplate("/v0/search/{{query}}/item/{{external_id}}", vars, secrets)
	if err != nil {
		t.Fatalf("ExpandPathTemplate unexpected error: %v", err)
	}
	wantPath := "/v0/search/Steins%3BGate%20%2F%20Zero%3Fa=1%23frag/item/10380%2F..%2F..%2Fadmin"
	if gotPath != wantPath {
		t.Fatalf("ExpandPathTemplate = %q, want %q", gotPath, wantPath)
	}

	gotVal, err := ExpandValueTemplate("Bearer {{secret:token}} ({{lang}}/{{year}})", vars, secrets)
	if err != nil {
		t.Fatalf("ExpandValueTemplate unexpected error: %v", err)
	}
	if gotVal != "Bearer s3cr3t-value (zh-CN/2011)" {
		t.Fatalf("ExpandValueTemplate = %q", gotVal)
	}

	// Reject dot-dot traversal literal in path expansion.
	if _, err := ExpandPathTemplate("/v0/subjects/{{external_id}}", map[string]string{"external_id": ".."}, nil); !errors.Is(err, ErrInvalidTemplate) {
		t.Fatalf("expected ErrInvalidTemplate for '..' path value, got %v", err)
	}
	if _, err := ExpandPathTemplate("/v0/subjects/.{{external_id}}", map[string]string{"external_id": "."}, nil); !errors.Is(err, ErrInvalidTemplate) {
		t.Fatalf("expected ErrInvalidTemplate for synthesized '..' segment, got %v", err)
	}

	// Reject CRLF injection in template, vars, and secrets.
	if _, err := ExpandValueTemplate("Bearer {{secret:token}}\r\nX-Evil: 1", vars, secrets); !errors.Is(err, ErrInvalidTemplate) {
		t.Fatalf("expected ErrInvalidTemplate for CRLF in template, got %v", err)
	}
	if _, err := ExpandValueTemplate("{{lang}}", map[string]string{"lang": "en\r\nEvil: 1"}, nil); !errors.Is(err, ErrInvalidTemplate) {
		t.Fatalf("expected ErrInvalidTemplate for CRLF in var, got %v", err)
	}
	if _, err := ExpandValueTemplate("Bearer {{secret:token}}", nil, map[string]string{"token": "abc\ndef"}); !errors.Is(err, ErrInvalidTemplate) {
		t.Fatalf("expected ErrInvalidTemplate for LF in secret, got %v", err)
	}

	// Reject unknown placeholders and malformed braces.
	for _, bad := range []string{"{{unknown}}", "{{unclosed", "stray}}", "{{}}", "{{secret:}}"} {
		if _, err := ExpandValueTemplate(bad, vars, secrets); !errors.Is(err, ErrInvalidTemplate) {
			t.Errorf("template %q: expected ErrInvalidTemplate, got %v", bad, err)
		}
	}

	// Reject missing / undeclared secret.
	if _, err := ExpandValueTemplate("Bearer {{secret:missing}}", vars, secrets); !errors.Is(err, ErrUndeclaredSecret) {
		t.Fatalf("expected ErrUndeclaredSecret, got %v", err)
	}
}

func TestJSONPathExtractionAndLimits(t *testing.T) {
	raw := `{
		"data": {
			"id": 9717,
			"name": "Cowboy Bebop",
			"rating": {"score": 9.1},
			"year": "1998",
			"items": [
				{"id": "first", "url": "https://lain.bgm.tv/pic/1.jpg"},
				{"id": "second", "url": "https://lain.bgm.tv/pic/2.jpg"}
			],
			"tags": [
				{"name": "Sci-Fi"},
				{"name": "Space"},
				{"name": "Bounty"}
			],
			"matrix": [[10, 20], [30, 40]]
		}
	}`
	var doc any
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}

	if got := ExtractString(doc, "data.name"); got != "Cowboy Bebop" {
		t.Fatalf("ExtractString(data.name) = %q", got)
	}
	if got := ExtractString(doc, "data.id"); got != "9717" {
		t.Fatalf("ExtractString(data.id) = %q", got)
	}
	if got := ExtractString(doc, "data.items[0].id"); got != "first" {
		t.Fatalf("ExtractString(data.items[0].id) = %q", got)
	}
	if got := ExtractString(doc, "data.items[1].url"); got != "https://lain.bgm.tv/pic/2.jpg" {
		t.Fatalf("ExtractString(data.items[1].url) = %q", got)
	}
	if got, ok := ExtractInt(doc, "data.id"); !ok || got != 9717 {
		t.Fatalf("ExtractInt(data.id) = %d, %v", got, ok)
	}
	if got, ok := ExtractInt(doc, "data.year"); !ok || got != 1998 {
		t.Fatalf("ExtractInt(data.year) = %d, %v", got, ok)
	}
	if got, ok := ExtractInt(doc, "data.matrix[1][0]"); !ok || got != 30 {
		t.Fatalf("ExtractInt(data.matrix[1][0]) = %d, %v", got, ok)
	}
	if got, ok := ExtractFloat(doc, "data.rating.score"); !ok || got != 9.1 {
		t.Fatalf("ExtractFloat(data.rating.score) = %v, %v", got, ok)
	}
	tags := ExtractStringSlice(doc, "data.tags[*].name")
	if len(tags) != 3 || tags[0] != "Sci-Fi" || tags[1] != "Space" || tags[2] != "Bounty" {
		t.Fatalf("ExtractStringSlice(data.tags[*].name) = %v", tags)
	}
	arr := ExtractArray(doc, "data.items")
	if len(arr) != 2 {
		t.Fatalf("ExtractArray(data.items) len = %d", len(arr))
	}

	// Verify strict depth limit (16 passes, 17 fails).
	deep16 := any("leaf16")
	deep17 := any("leaf17")
	for range MaxJSONPathDepth {
		deep16 = map[string]any{"a": deep16}
	}
	for range MaxJSONPathDepth + 1 {
		deep17 = map[string]any{"a": deep17}
	}
	path16 := strings.TrimSuffix(strings.Repeat("a.", MaxJSONPathDepth), ".")
	path17 := path16 + ".a"
	if got := ExtractString(deep16, path16); got != "leaf16" {
		t.Fatalf("depth 16 path failed: got %q", got)
	}
	if got := ExtractString(deep17, path17); got != "" {
		t.Fatalf("depth 17 path should be rejected, got %q", got)
	}
	if err := ValidateJSONPath(path17); err == nil {
		t.Fatal("ValidateJSONPath accepted depth 17 path")
	}

	// Verify strict item cap (<= 64).
	many := make([]any, 100)
	for i := range many {
		many[i] = map[string]any{"name": fmt.Sprintf("tag-%d", i)}
	}
	manyDoc := map[string]any{"tags": many}
	if got := ExtractArray(manyDoc, "tags"); len(got) != MaxJSONPathItems {
		t.Fatalf("ExtractArray cap = %d, want %d", len(got), MaxJSONPathItems)
	}
	if got := ExtractStringSlice(manyDoc, "tags[*].name"); len(got) != MaxJSONPathItems {
		t.Fatalf("ExtractStringSlice cap = %d, want %d", len(got), MaxJSONPathItems)
	}
	if got := ExtractArray(many, ""); len(got) != MaxJSONPathItems {
		t.Fatalf("ExtractArray root cap = %d, want %d", len(got), MaxJSONPathItems)
	}

	// Reject malformed dot-before-bracket syntax.
	if err := ValidateJSONPath("items.[0].name"); err == nil {
		t.Fatal("ValidateJSONPath accepted items.[0].name")
	}
}

func TestHardenedTransportSSRFProtection(t *testing.T) {
	allowed := map[string]struct{}{"api.bgm.tv": {}}

	t.Run("rejects whole DNS answer if any IP is non-public", func(t *testing.T) {
		for _, forbidden := range []string{"10.0.0.1", "127.0.0.1", "169.254.169.254", "::ffff:127.0.0.1", "64:ff9b::a00:1", "2001:db8::1"} {
			t.Run(forbidden, func(t *testing.T) {
				tr := newHardenedTransport(allowed, func(_ context.Context, network, host string) ([]netip.Addr, error) {
					if network != "ip" || host != "api.bgm.tv" {
						t.Errorf("lookup = %s %s", network, host)
					}
					return []netip.Addr{netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr(forbidden)}, nil
				}, func(context.Context, string, string) (net.Conn, error) {
					t.Error("non-public DNS answer reached dialer")
					return nil, errors.New("unexpected dial")
				})
				if tr.Proxy != nil {
					t.Fatal("transport Proxy must be nil")
				}
				if tr.TLSClientConfig == nil || tr.TLSClientConfig.MinVersion != tls.VersionTLS12 {
					t.Fatal("transport must enforce TLS 1.2+")
				}
				conn, err := tr.DialContext(context.Background(), "tcp", "api.bgm.tv:443")
				if conn != nil || !errors.Is(err, ErrUnavailable) {
					t.Fatalf("conn = %v, err = %v", conn, err)
				}
			})
		}
	})

	t.Run("rejects unapproved host and non-443 port before DNS", func(t *testing.T) {
		tr := newHardenedTransport(allowed, func(context.Context, string, string) ([]netip.Addr, error) {
			t.Error("unapproved host reached DNS lookup")
			return nil, errors.New("unexpected lookup")
		}, func(context.Context, string, string) (net.Conn, error) {
			t.Error("unapproved host reached dialer")
			return nil, errors.New("unexpected dial")
		})
		for _, addr := range []string{"evil.example.com:443", "api.bgm.tv:80", "api.bgm.tv:8443", "1.1.1.1:443", "api.bgm.tv"} {
			if conn, err := tr.DialContext(context.Background(), "tcp", addr); conn != nil || !errors.Is(err, ErrUnavailable) {
				t.Fatalf("addr = %s, conn = %v, err = %v", addr, conn, err)
			}
		}
	})

	t.Run("dials validated public literal IP via literaldial", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()
		var dialed string
		tr := newHardenedTransport(allowed, func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil
		}, func(_ context.Context, _ string, address string) (net.Conn, error) {
			dialed = address
			return c1, nil
		})
		conn, err := tr.DialContext(context.Background(), "tcp", "api.bgm.tv:443")
		if err != nil || conn != c1 || dialed != "1.1.1.1:443" {
			t.Fatalf("conn = %v, err = %v, dialed = %q", conn, err, dialed)
		}
	})
}

func TestRedirectPolicy(t *testing.T) {
	allowed := map[string]struct{}{
		"api.bgm.tv":  {},
		"lain.bgm.tv": {},
	}
	client := newHardenedHTTPClient(nil, func(h string) bool {
		_, ok := allowed[strings.ToLower(h)]
		return ok
	})
	orig, err := http.NewRequest(http.MethodGet, "https://api.bgm.tv/v0/subjects/1", nil)
	if err != nil {
		t.Fatal(err)
	}

	// Reject cross-host redirect even if destination is in AllowedHosts, plus HTTP downgrade and non-443 port.
	for _, raw := range []string{
		"https://lain.bgm.tv/v0/subjects/1",
		"https://evil.example.com/v0/subjects/1",
		"http://api.bgm.tv/v0/subjects/1",
		"https://api.bgm.tv:8443/v0/subjects/1",
	} {
		next, err := http.NewRequest(http.MethodGet, raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := client.CheckRedirect(next, []*http.Request{orig}); !errors.Is(err, ErrUnavailable) {
			t.Errorf("redirect %q: expected ErrUnavailable, got %v", raw, err)
		}
	}

	// Allow 1st and 2nd same-host redirects; reject 3rd.
	sameHost, _ := http.NewRequest(http.MethodGet, "https://api.bgm.tv/v0/subjects/1/canonical", nil)
	if err := client.CheckRedirect(sameHost, []*http.Request{orig}); err != nil {
		t.Fatalf("1st same-host redirect rejected: %v", err)
	}
	if err := client.CheckRedirect(sameHost, []*http.Request{orig, sameHost}); err != nil {
		t.Fatalf("2nd same-host redirect rejected: %v", err)
	}
	if err := client.CheckRedirect(sameHost, []*http.Request{orig, sameHost, sameHost}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("3rd same-host redirect should be rejected, got %v", err)
	}
}

func TestEngineSearchAndFetchDetailEndToEnd(t *testing.T) {
	m, err := ParseManifest([]byte(bangumiManifestJSON))
	if err != nil {
		t.Fatalf("ParseManifest: %v", err)
	}

	var seenRequests []*http.Request
	mockRT := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		seenRequests = append(seenRequests, req)
		switch {
		case strings.HasPrefix(req.URL.EscapedPath(), "/search/subject/"):
			return jsonResponse(http.StatusOK, `{
				"list": [
					{
						"id": 9717,
						"name": "カウボーイビバップ",
						"name_cn": "星际牛仔",
						"summary": "Space bounty hunters.",
						"air_date": "1998-04-03",
						"rating": {"score": 9.1},
						"images": {
							"large": "https://lain.bgm.tv/pic/cover/l/9717.jpg",
							"common": "https://evil.example.com/steal.jpg"
						}
					},
					{
						"id": 9718,
						"name": "Unsafe Assets",
						"name_cn": "Unsafe Assets",
						"images": {
							"large": "http://lain.bgm.tv/pic/cover/l/9718.jpg",
							"common": "https://lain.bgm.tv:8443/pic/cover/c/9718.jpg"
						}
					}
				]
			}`), nil
		case req.URL.EscapedPath() == "/v0/subjects/9717":
			return jsonResponse(http.StatusOK, `{
				"id": 9717,
				"name": "カウボーイビバップ",
				"name_cn": "星际牛仔",
				"summary": "Detailed overview.",
				"date": "1998-04-03",
				"rating": {"score": 9.2},
				"meta_tags": ["TV", "Sci-Fi"],
				"tags": [{"name": "Watanabe"}, {"name": "Jazz"}],
				"images": {
					"large": "https://lain.bgm.tv/pic/cover/l/9717.jpg",
					"medium": "https://lain.bgm.tv/pic/cover/m/9717.jpg"
				}
			}`), nil
		default:
			return jsonResponse(http.StatusNotFound, `{}`), nil
		}
	})

	// Pass an undeclared extra secret to verify only declared secrets are retained.
	eng, err := newEngineWithOptions(m, map[string]string{
		"access_token": "bgm-secret-123",
		"extra_unused": "should-be-ignored",
	}, engineOptions{
		transport: mockRT,
		slots:     make(chan struct{}, maxConcurrent),
	})
	if err != nil {
		t.Fatalf("newEngineWithOptions: %v", err)
	}
	if _, ok := eng.secrets["extra_unused"]; ok {
		t.Fatal("undeclared secret was retained in engine")
	}

	synctest.Test(t, func(t *testing.T) {
		// Re-initialize engine inside synctest so virtual clock applies to rate limiter.
		eng, err = newEngineWithOptions(m, map[string]string{"access_token": "bgm-secret-123"}, engineOptions{
			transport: mockRT,
			slots:     make(chan struct{}, maxConcurrent),
		})
		if err != nil {
			t.Fatalf("newEngineWithOptions: %v", err)
		}

		results, err := eng.Search(context.Background(), SearchRequest{
			Query: "Cowboy Bebop / 1998",
			Year:  1998,
		})
		if err != nil {
			t.Fatalf("Search unexpected error: %v", err)
		}
		if len(results) != 2 {
			t.Fatalf("Search results len = %d, want 2", len(results))
		}

		// Verify secret header injection and escaped path + query params.
		req0 := seenRequests[0]
		if got := req0.Header.Get("Authorization"); got != "Bearer bgm-secret-123" {
			t.Fatalf("Authorization header = %q", got)
		}
		if got := req0.URL.EscapedPath(); got != "/search/subject/Cowboy%20Bebop%20%2F%201998" {
			t.Fatalf("escaped path = %q", got)
		}
		if got := req0.URL.Query().Get("year"); got != "1998" {
			t.Fatalf("query year = %q", got)
		}

		// Verify record 0 fields and poster/backdrop allowlist filtering.
		r0 := results[0]
		if r0.ProviderID != "bangumi-v0" || r0.ExternalID != "9717" || r0.Title != "星际牛仔" || r0.OriginalTitle != "カウボーイビバップ" || r0.Year != 1998 || r0.Rating != 9.1 {
			t.Fatalf("record 0 mismatch: %+v", r0)
		}
		if r0.PosterURL != "https://lain.bgm.tv/pic/cover/l/9717.jpg" {
			t.Fatalf("allowlisted PosterURL dropped: %q", r0.PosterURL)
		}
		if r0.BackdropURL != "" {
			t.Fatalf("non-allowlisted BackdropURL should be dropped, got %q", r0.BackdropURL)
		}

		// Verify record 1 drops HTTP and non-443 port URLs.
		r1 := results[1]
		if r1.PosterURL != "" || r1.BackdropURL != "" {
			t.Fatalf("unsafe asset URLs should be dropped, got poster=%q backdrop=%q", r1.PosterURL, r1.BackdropURL)
		}

		// FetchDetail (rate-limited at 2 req/s, so synctest advances 500ms seamlessly).
		detail, err := eng.FetchDetail(context.Background(), DetailRequest{
			ExternalID: "9717",
			Language:   "zh-CN",
		})
		if err != nil {
			t.Fatalf("FetchDetail unexpected error: %v", err)
		}
		if detail.ExternalID != "9717" || detail.Rating != 9.2 || detail.BackdropURL != "https://lain.bgm.tv/pic/cover/m/9717.jpg" {
			t.Fatalf("detail mismatch: %+v", detail)
		}
		if len(detail.Genres) != 2 || detail.Genres[0] != "TV" || len(detail.Tags) != 2 || detail.Tags[1] != "Jazz" {
			t.Fatalf("detail genres/tags mismatch: genres=%v tags=%v", detail.Genres, detail.Tags)
		}
		req1 := seenRequests[1]
		if got := req1.Header.Get("Accept-Language"); got != "zh-CN" {
			t.Fatalf("Accept-Language = %q", got)
		}
	})
}

func TestEngineResponseSizeCap(t *testing.T) {
	m, err := ParseManifest([]byte(tvdbManifestJSON))
	if err != nil {
		t.Fatalf("ParseManifest: %v", err)
	}

	t.Run("rejects ContentLength over 4 MiB", func(t *testing.T) {
		eng, err := newEngineWithOptions(m, map[string]string{"api_token": "tok"}, engineOptions{
			transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        http.Header{"Content-Type": []string{"application/json"}},
					Body:          io.NopCloser(strings.NewReader(`{"data":[]}`)),
					ContentLength: MaxResponseBytes + 1,
				}, nil
			}),
			slots: make(chan struct{}, maxConcurrent),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eng.Search(context.Background(), SearchRequest{Query: "test"}); !errors.Is(err, ErrResponseTooLarge) {
			t.Fatalf("expected ErrResponseTooLarge, got %v", err)
		}
	})

	t.Run("rejects streamed body over 4 MiB with unknown ContentLength", func(t *testing.T) {
		oversized := `{"data":[{"tvdb_id":"1","name":"` + strings.Repeat("x", MaxResponseBytes) + `"}]}`
		eng, err := newEngineWithOptions(m, map[string]string{"api_token": "tok"}, engineOptions{
			transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        http.Header{"Content-Type": []string{"application/json"}},
					Body:          io.NopCloser(strings.NewReader(oversized)),
					ContentLength: -1,
				}, nil
			}),
			slots: make(chan struct{}, maxConcurrent),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eng.Search(context.Background(), SearchRequest{Query: "test"}); !errors.Is(err, ErrResponseTooLarge) {
			t.Fatalf("expected ErrResponseTooLarge, got %v", err)
		}
	})
}

func TestEngineRateLimiterPacingAndCancellation(t *testing.T) {
	m, err := ParseManifest([]byte(bangumiManifestJSON))
	if err != nil {
		t.Fatalf("ParseManifest: %v", err)
	}
	m.RateLimitPerSecond = 2.0 // 500ms between consecutive requests

	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		eng, err := newEngineWithOptions(m, map[string]string{"access_token": "tok"}, engineOptions{
			transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				return jsonResponse(http.StatusOK, `{"list":[]}`), nil
			}),
			slots: make(chan struct{}, maxConcurrent),
		})
		if err != nil {
			t.Fatal(err)
		}

		start := time.Now()
		for i := range 3 {
			if _, err := eng.Search(context.Background(), SearchRequest{Query: "anime"}); err != nil {
				t.Fatalf("call %d failed: %v", i, err)
			}
		}
		elapsed := time.Since(start)
		if elapsed != time.Second {
			t.Fatalf("3 calls at 2 req/s took %v, want %v", elapsed, time.Second)
		}
		if calls.Load() != 3 {
			t.Fatalf("calls = %d, want 3", calls.Load())
		}

		// Context canceled while waiting in rate limiter must fail promptly without calling transport.
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		cancelStart := time.Now()
		_, err = eng.Search(ctx, SearchRequest{Query: "canceled"})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded, got %v", err)
		}
		if time.Since(cancelStart) != 100*time.Millisecond {
			t.Fatalf("canceled wait took %v, want 100ms", time.Since(cancelStart))
		}
		if calls.Load() != 3 {
			t.Fatalf("canceled request reached transport: calls = %d", calls.Load())
		}
	})
}

func TestEngineConcurrencyBoundAndRaceSafety(t *testing.T) {
	m, err := ParseManifest([]byte(tvdbManifestJSON))
	if err != nil {
		t.Fatalf("ParseManifest: %v", err)
	}
	m.RateLimitPerSecond = 10.0

	synctest.Test(t, func(t *testing.T) {
		slots := make(chan struct{}, 2)
		var active, maxObserved atomic.Int32
		release := make(chan struct{})

		eng, err := newEngineWithOptions(m, map[string]string{"api_token": "tok"}, engineOptions{
			transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				cur := active.Add(1)
				for {
					prev := maxObserved.Load()
					if cur <= prev || maxObserved.CompareAndSwap(prev, cur) {
						break
					}
				}
				defer active.Add(-1)
				select {
				case <-release:
					return jsonResponse(http.StatusOK, `{"data":[{"tvdb_id":"1","name":"Show"}]}`), nil
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			}),
			slots: slots,
		})
		if err != nil {
			t.Fatal(err)
		}

		// Fill both concurrency slots.
		var wg sync.WaitGroup
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := eng.Search(context.Background(), SearchRequest{Query: "show"}); err != nil {
					t.Errorf("concurrent Search error: %v", err)
				}
			}()
		}

		// Wait until both slots are occupied (2nd call passes rate limiter after 100ms).
		time.Sleep(150 * time.Millisecond)
		synctest.Wait()
		if active.Load() != 2 {
			t.Fatalf("active = %d, want 2", active.Load())
		}

		// A 3rd request whose context expires while waiting for a slot returns DeadlineExceeded.
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		_, err = eng.Search(ctx, SearchRequest{Query: "blocked"})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded waiting for slot, got %v", err)
		}

		close(release)
		wg.Wait()
		if maxObserved.Load() > 2 {
			t.Fatalf("maxObserved concurrency = %d, want <= 2", maxObserved.Load())
		}
	})
}

func TestEngineHTTPStatusMappingAndInputValidation(t *testing.T) {
	m, err := ParseManifest([]byte(tvdbManifestJSON))
	if err != nil {
		t.Fatalf("ParseManifest: %v", err)
	}

	for _, tc := range []struct {
		status int
		want   error
	}{
		{http.StatusNotFound, ErrNotFound},
		{http.StatusUnauthorized, ErrUnauthorized},
		{http.StatusForbidden, ErrUnauthorized},
		{http.StatusTooManyRequests, ErrRateLimited},
		{http.StatusBadGateway, ErrUnavailable},
	} {
		t.Run(fmt.Sprintf("status_%d", tc.status), func(t *testing.T) {
			eng, err := newEngineWithOptions(m, map[string]string{"api_token": "tok"}, engineOptions{
				transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					return jsonResponse(tc.status, `{}`), nil
				}),
				slots: make(chan struct{}, maxConcurrent),
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = eng.FetchDetail(context.Background(), DetailRequest{ExternalID: "123"})
			if !errors.Is(err, tc.want) {
				t.Fatalf("status %d: got %v, want %v", tc.status, err, tc.want)
			}
		})
	}

	eng, err := NewEngine(m, map[string]string{"api_token": "tok"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Search(context.Background(), SearchRequest{Query: "   "}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("blank query: got %v, want ErrInvalidInput", err)
	}
	if _, err := eng.FetchDetail(context.Background(), DetailRequest{ExternalID: ""}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("empty external_id: got %v, want ErrInvalidInput", err)
	}
	if _, err := eng.Search(context.Background(), SearchRequest{Query: "ok", Language: "en\r\n"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("CRLF lang: got %v, want ErrInvalidInput", err)
	}
}
