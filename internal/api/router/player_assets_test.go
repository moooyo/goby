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
	if err := os.MkdirAll(filepath.Join(dir, "player", "wasm"), 0700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"/index.html": "text/html", "/wasm/goby_audio.wasm": "application/wasm", "/wasm/goby_audio.mjs": "text/javascript", "/goby-range-sw.js": "text/javascript"}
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
}
