package webui

import (
	"bytes"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"strings"
	"time"
)

const (
	defaultDiskUIDir = "/usr/share/goby/ui"

	cacheImmutable = "public, max-age=31536000, immutable"
	cacheNoCache   = "no-cache"

	contentSecurityPolicy = "default-src 'self'; img-src 'self' data: blob:; media-src 'self' blob:; connect-src 'self' ws: wss:; style-src 'self' 'unsafe-inline'; script-src 'self' 'wasm-unsafe-eval'; worker-src 'self' blob:; frame-ancestors 'none'"
)

// Config controls embedded/static Web UI serving for the Player (/) and Admin (/admin/) SPAs.
type Config struct {
	Enabled bool
	Dir     string
}

type handler struct {
	playerFS fs.FS
	adminFS  fs.FS
}

// NewHandler constructs an HTTP handler serving the Player SPA at "/" and the
// Admin SPA at "/admin/". It returns (nil, false) when UI serving is disabled
// or when neither disk nor embedded UI assets are available.
func NewHandler(cfg Config) (http.Handler, bool) {
	if !cfg.Enabled {
		return nil, false
	}

	if dir := strings.TrimSpace(cfg.Dir); dir != "" {
		if h, ok := newHandlerFromFS(os.DirFS(dir)); ok {
			return h, true
		}
		return nil, false
	}

	if info, err := os.Stat(path.Join(defaultDiskUIDir, "player", "index.html")); err == nil && !info.IsDir() {
		if h, ok := newHandlerFromFS(os.DirFS(defaultDiskUIDir)); ok {
			return h, true
		}
	}

	if emb := embeddedUI(); emb != nil {
		if h, ok := newHandlerFromFS(emb); ok {
			return h, true
		}
	}

	return nil, false
}

func newHandlerFromFS(root fs.FS) (*handler, bool) {
	if root == nil {
		return nil, false
	}
	var playerFS, adminFS fs.FS
	if st, err := fs.Stat(root, "player/index.html"); err == nil && !st.IsDir() {
		if sub, err := fs.Sub(root, "player"); err == nil {
			playerFS = sub
		}
	}
	if st, err := fs.Stat(root, "admin/index.html"); err == nil && !st.IsDir() {
		if sub, err := fs.Sub(root, "admin"); err == nil {
			adminFS = sub
		}
	}
	if playerFS == nil && adminFS == nil {
		return nil, false
	}
	return &handler{
		playerFS: playerFS,
		adminFS:  adminFS,
	}, true
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	setSecurityHeaders(w.Header())

	if hasPathTraversal(r.URL.Path, r.URL.RawPath) {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}

	if isReservedPath(r.URL.Path) {
		http.NotFound(w, r)
		return
	}

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if r.URL.Path == "/admin" {
		if h.adminFS == nil {
			http.NotFound(w, r)
			return
		}
		target := "/admin/"
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, target, http.StatusMovedPermanently)
		return
	}

	if strings.HasPrefix(r.URL.Path, "/admin/") {
		if h.adminFS == nil {
			http.NotFound(w, r)
			return
		}
		rel := strings.TrimPrefix(r.URL.Path, "/admin/")
		serveSPA(w, r, h.adminFS, rel)
		return
	}

	if h.playerFS == nil {
		http.NotFound(w, r)
		return
	}
	rel := strings.TrimPrefix(r.URL.Path, "/")
	serveSPA(w, r, h.playerFS, rel)
}

func setSecurityHeaders(hdr http.Header) {
	hdr.Set("X-Content-Type-Options", "nosniff")
	hdr.Set("Referrer-Policy", "no-referrer")
	hdr.Set("X-Frame-Options", "SAMEORIGIN")
	hdr.Set("Content-Security-Policy", contentSecurityPolicy)
}

func hasPathTraversal(urlPath, rawPath string) bool {
	if strings.ContainsAny(urlPath, "\\\x00") || strings.ContainsAny(rawPath, "\\\x00") {
		return true
	}
	for seg := range strings.SplitSeq(urlPath, "/") {
		if seg == ".." {
			return true
		}
	}
	if rawPath != "" {
		lowerRaw := strings.ToLower(rawPath)
		if strings.Contains(lowerRaw, "%2e%2e") || strings.Contains(lowerRaw, "%5c") || strings.Contains(lowerRaw, "%00") {
			return true
		}
		for seg := range strings.SplitSeq(rawPath, "/") {
			if seg == ".." {
				return true
			}
		}
	}
	return false
}

func isReservedPath(p string) bool {
	for _, prefix := range []string{
		"/api",
		"/admin/v1",
		"/media",
		"/emby",
		"/internal",
		"/healthz",
		"/embywebsocket",
		"/socket",
	} {
		if p == prefix || strings.HasPrefix(p, prefix+"/") {
			return true
		}
	}
	return false
}

func serveSPA(w http.ResponseWriter, r *http.Request, fsys fs.FS, rel string) {
	if rel == "" || rel == "index.html" {
		serveFile(w, r, fsys, "index.html", cacheNoCache)
		return
	}

	if strings.HasPrefix(rel, "assets/") {
		if !fs.ValidPath(rel) || !serveFileIfExists(w, r, fsys, rel, cacheImmutable) {
			http.NotFound(w, r)
		}
		return
	}

	if fs.ValidPath(rel) && serveFileIfExists(w, r, fsys, rel, cacheNoCache) {
		return
	}

	serveFile(w, r, fsys, "index.html", cacheNoCache)
}

func serveFile(w http.ResponseWriter, r *http.Request, fsys fs.FS, name, cacheControl string) {
	if !serveFileIfExists(w, r, fsys, name, cacheControl) {
		http.NotFound(w, r)
	}
}

func serveFileIfExists(w http.ResponseWriter, r *http.Request, fsys fs.FS, name, cacheControl string) bool {
	f, err := fsys.Open(name)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()

	st, err := f.Stat()
	if err != nil || st.IsDir() {
		return false
	}

	if ct := contentTypeForName(name); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("Cache-Control", cacheControl)

	if rs, ok := f.(io.ReadSeeker); ok {
		http.ServeContent(w, r, st.Name(), modTimeOrZero(st), rs)
		return true
	}

	raw, err := io.ReadAll(f)
	if err != nil {
		http.Error(w, "failed to read asset", http.StatusInternalServerError)
		return true
	}
	http.ServeContent(w, r, st.Name(), modTimeOrZero(st), bytes.NewReader(raw))
	return true
}

func modTimeOrZero(st fs.FileInfo) time.Time {
	if st == nil {
		return time.Time{}
	}
	return st.ModTime()
}

func contentTypeForName(name string) string {
	ext := strings.ToLower(path.Ext(name))
	switch ext {
	case ".html":
		return "text/html; charset=utf-8"
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".wasm":
		return "application/wasm"
	case ".svg":
		return "image/svg+xml"
	case ".json":
		return "application/json; charset=utf-8"
	case ".woff2":
		return "font/woff2"
	case ".woff":
		return "font/woff"
	default:
		return mime.TypeByExtension(ext)
	}
}
