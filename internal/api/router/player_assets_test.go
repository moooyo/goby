package router

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/webui"
)

func TestPlaybackWorkersReachUIWithCompatibilityAdapterEnabled(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "player", "assets"), 0700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"/index.html":          "text/html",
		"/favicon.svg":         "image/svg+xml",
		"/assets/player.js":    "text/javascript",
		"/assets/sub.wasm":     "application/wasm",
	}
	for path := range files {
		if err := os.WriteFile(filepath.Join(dir, "player", path), []byte(path), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ui, ok := webui.NewHandler(webui.Config{Enabled: true, Dir: dir})
	if !ok {
		t.Fatal("missing test UI")
	}
	h := BuildPrimaryHandler(PrimaryRoutes{UI: ui, Emby: http.NotFoundHandler()})
	for path, mime := range files {
		for _, method := range []string{"GET", "HEAD"} {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(method, path, nil))
			if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), mime) || (method == "GET" && w.Body.String() != path) {
				t.Fatalf("%s %s: %d %v", method, path, w.Code, w.Header())
			}
		}
	}
	if isExplicitWebUIPath("/wasm/goby_audio.mjs") || isExplicitWebUIPath("/wasm/goby_audio.wasm") {
		t.Fatal("stale /wasm/goby_audio.* paths must not be listed in isExplicitWebUIPath")
	}
}

func TestBuildPrimaryHandlerCleansPathBeforePrefixMatching(t *testing.T) {
	hit := ""
	mk := func(name string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hit = name
			w.WriteHeader(http.StatusOK)
		})
	}
	h := BuildPrimaryHandler(PrimaryRoutes{
		Admin: mk("admin"),
		APIV1: mk("apiv1"),
		Media: mk("media"),
		Emby:  mk("emby"),
		UI:    mk("ui"),
	})

	cases := []struct {
		path string
		want string
	}{
		{"//api/v1/auth/me", "apiv1"},
		{"/./api/v1/home", "apiv1"},
		{"//admin/v1/users", "admin"},
		{"//healthz", "admin"},
		{"//media/v1/assets/1/direct", "media"},
		{"//admin/", "ui"},
		{"//assets/player.js", "ui"},
	}
	for _, tc := range cases {
		hit = ""
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if hit != tc.want {
			t.Errorf("GET %q routed to %q, want %q", tc.path, hit, tc.want)
		}
	}
}
