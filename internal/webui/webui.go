package webui

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
)

var gzipWriterPool = sync.Pool{
	New: func() any {
		return gzip.NewWriter(io.Discard)
	},
}

const (
	defaultDiskUIDir = "/usr/share/goby/ui"

	cacheImmutable = "public, max-age=31536000, immutable"
	cacheNoCache   = "no-cache"

	cspPrefix  = "default-src 'self'; img-src 'self' data: blob:; media-src 'self' blob:; "
	connectSrc = "connect-src 'self'"
	cspSuffix  = "; style-src 'self' 'unsafe-inline'; script-src 'self' 'wasm-unsafe-eval'; worker-src 'self' blob:; frame-ancestors 'none'; base-uri 'none'; object-src 'none'; form-action 'self'"

	contentSecurityPolicy       = cspPrefix + connectSrc + cspSuffix
	playerContentSecurityPolicy = cspPrefix + connectSrc + " https://ddplay-api.7o7o.cc" + cspSuffix
)

// Config controls embedded/static Web UI serving for the Player (/) and Admin (/admin/) SPAs.
type Config struct {
	Enabled bool
	Dir     string
}

type cachedAsset struct {
	name        string
	raw         []byte // nil when gz is populated; decompressed lazily for non-gzip clients
	gz          []byte
	rawLen      int64
	etag        string
	contentType string
}

type spaAssets struct {
	fsys   fs.FS
	cached map[string]*cachedAsset
}

type handler struct {
	player *spaAssets
	admin  *spaAssets
}

func hasDiskUIIndex(dir string) bool {
	for _, rel := range []string{"index.html", "player/index.html", "admin/index.html"} {
		if info, err := os.Stat(path.Join(dir, rel)); err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

// NewHandler constructs an HTTP handler serving the Player SPA at "/" and the
// Admin SPA at "/admin/". It returns (nil, false) when UI serving is disabled
// or when neither disk nor embedded UI assets are available.
func NewHandler(cfg Config) (http.Handler, bool) {
	if !cfg.Enabled {
		return nil, false
	}

	if dir := strings.TrimSpace(cfg.Dir); dir != "" {
		if h, ok := newHandlerFromFS(os.DirFS(dir), false); ok {
			return h, true
		}
		return nil, false
	}

	if hasDiskUIIndex(defaultDiskUIDir) {
		if h, ok := newHandlerFromFS(os.DirFS(defaultDiskUIDir), false); ok {
			return h, true
		}
	}

	if emb := embeddedUI(); emb != nil {
		if h, ok := newHandlerFromFS(emb, true); ok {
			return h, true
		}
	}

	return nil, false
}

func newHandlerFromFS(root fs.FS, immutable bool) (*handler, bool) {
	if root == nil {
		return nil, false
	}
	var player, admin *spaAssets
	// Support both the legacy two-folder layout (player/index.html + admin/index.html)
	// and the unified multi-entry layout (index.html + admin/index.html + shared assets/).
	if st, err := fs.Stat(root, "player/index.html"); err == nil && !st.IsDir() {
		if sub, err := fs.Sub(root, "player"); err == nil {
			player = buildSPAAssets(sub, immutable, false)
		}
	} else if st, err := fs.Stat(root, "index.html"); err == nil && !st.IsDir() {
		player = buildSPAAssets(root, immutable, true)
	}
	if st, err := fs.Stat(root, "admin/index.html"); err == nil && !st.IsDir() {
		if sub, err := fs.Sub(root, "admin"); err == nil {
			admin = buildSPAAssets(sub, immutable, false)
		}
	}
	if player == nil && admin == nil {
		return nil, false
	}
	return &handler{
		player: player,
		admin:  admin,
	}, true
}

func buildSPAAssets(fsys fs.FS, immutable, skipAdminDir bool) *spaAssets {
	spa := &spaAssets{fsys: fsys}
	if !immutable {
		return spa
	}
	cached := make(map[string]*cachedAsset)
	_ = fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if skipAdminDir && p == "admin" {
				return fs.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(strings.ToLower(p), ".gz") {
			return nil
		}
		raw, readErr := fs.ReadFile(fsys, p)
		if readErr != nil {
			return nil
		}
		sum := sha256.Sum256(raw)
		entry := &cachedAsset{
			name:        path.Base(p),
			rawLen:      int64(len(raw)),
			etag:        `W/"` + hex.EncodeToString(sum[:8]) + `"`,
			contentType: contentTypeForName(p),
		}
		if isCompressible(p) && len(raw) > 0 {
			if gzRaw, gzErr := fs.ReadFile(fsys, p+".gz"); gzErr == nil && len(gzRaw) > 0 {
				entry.gz = gzRaw
			} else {
				var buf bytes.Buffer
				gw, gzErr := gzip.NewWriterLevel(&buf, gzip.BestCompression)
				if gzErr == nil {
					if _, wErr := gw.Write(raw); wErr == nil && gw.Close() == nil && buf.Len() > 0 {
						entry.gz = buf.Bytes()
					}
				}
			}
		}
		// Keep raw bytes in memory ONLY when no gzip payload is stored,
		// avoiding duplicate raw + .gz resident heap for embedded assets.
		if len(entry.gz) == 0 {
			entry.raw = raw
		}
		cached[p] = entry
		return nil
	})
	spa.cached = cached
	return spa
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	setSecurityHeaders(w.Header())

	if hasPathTraversal(r.URL.Path, r.URL.RawPath) {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}

	cleanPath := cleanWebUIPath(r.URL.Path)
	if isReservedPath(cleanPath) {
		http.NotFound(w, r)
		return
	}

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if cleanPath == "/admin" {
		if h.admin == nil {
			http.NotFound(w, r)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/") {
			target := "/admin/"
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			http.Redirect(w, r, target, http.StatusMovedPermanently)
			return
		}
		serveSPA(w, r, h.admin, "", contentSecurityPolicy)
		return
	}

	if strings.HasPrefix(cleanPath, "/admin/") {
		if h.admin == nil {
			http.NotFound(w, r)
			return
		}
		rel := strings.TrimPrefix(cleanPath, "/admin/")
		serveSPA(w, r, h.admin, rel, contentSecurityPolicy)
		return
	}

	if h.player == nil {
		http.NotFound(w, r)
		return
	}
	rel := strings.TrimPrefix(cleanPath, "/")
	serveSPA(w, r, h.player, rel, playerContentSecurityPolicy)
}

func setSecurityHeaders(hdr http.Header) {
	hdr.Set("X-Content-Type-Options", "nosniff")
	hdr.Set("Referrer-Policy", "no-referrer")
	hdr.Set("X-Frame-Options", "DENY")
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

func cleanWebUIPath(p string) string {
	if p == "" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return path.Clean(p)
}

func isReservedPath(p string) bool {
	p = cleanWebUIPath(p)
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

func serveSPA(w http.ResponseWriter, r *http.Request, spa *spaAssets, rel, indexCSP string) {
	if rel != "" && rel != "index.html" {
		if strings.HasPrefix(rel, "assets/") {
			if !fs.ValidPath(rel) || !serveFileIfExists(w, r, spa, rel, cacheImmutable) {
				http.NotFound(w, r)
			}
			return
		}

		if fs.ValidPath(rel) && serveFileIfExists(w, r, spa, rel, cacheNoCache) {
			return
		}
	}

	// The Player uses hash routing; all its views inherit the index document's CSP.
	w.Header().Set("Content-Security-Policy", indexCSP)
	if !serveFileIfExists(w, r, spa, "index.html", cacheNoCache) {
		w.Header().Set("Content-Security-Policy", contentSecurityPolicy)
		http.NotFound(w, r)
	}
}

func serveFileIfExists(w http.ResponseWriter, r *http.Request, spa *spaAssets, name, cacheControl string) bool {
	if strings.HasSuffix(strings.ToLower(name), ".gz") {
		return false
	}
	methodAllowsGzip := r.Method == http.MethodGet || r.Method == http.MethodHead
	if spa.cached != nil {
		entry, ok := spa.cached[name]
		if !ok {
			return false
		}
		if entry.contentType != "" {
			w.Header().Set("Content-Type", entry.contentType)
		}
		w.Header().Set("Cache-Control", cacheControl)
		w.Header().Set("ETag", entry.etag)
		if isCompressible(name) {
			addVaryHeader(w.Header(), "Accept-Encoding")
			if len(entry.gz) > 0 && methodAllowsGzip && r.Header.Get("Range") == "" && acceptsGzip(r) {
				w.Header().Set("Content-Encoding", "gzip")
				w.Header().Set("Content-Length", strconv.Itoa(len(entry.gz)))
				http.ServeContent(w, r, entry.name, time.Time{}, bytes.NewReader(entry.gz))
				return true
			}
		}
		raw := entry.raw
		if raw == nil && len(entry.gz) > 0 {
			var err error
			raw, err = gunzipAsset(entry.gz, entry.rawLen)
			if err != nil {
				http.Error(w, "failed to decompress asset", http.StatusInternalServerError)
				return true
			}
		}
		http.ServeContent(w, r, entry.name, time.Time{}, bytes.NewReader(raw))
		return true
	}

	f, err := spa.fsys.Open(name)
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

	target := w
	var gzw *gzipResponseWriter
	if isCompressible(name) {
		addVaryHeader(w.Header(), "Accept-Encoding")
		if st.Size() > 0 && methodAllowsGzip && r.Header.Get("Range") == "" && acceptsGzip(r) {
			if servePrecompressedDiskGzip(w, r, spa.fsys, name, st) {
				return true
			}
			w.Header().Set("ETag", diskAssetETag(st, "-gz"))
			gzw = &gzipResponseWriter{
				ResponseWriter: w,
				isHead:         r.Method == http.MethodHead,
			}
			defer gzw.Close()
			target = gzw
		} else {
			w.Header().Set("ETag", diskAssetETag(st, ""))
		}
	} else {
		w.Header().Set("ETag", diskAssetETag(st, ""))
	}

	if rs, ok := f.(io.ReadSeeker); ok {
		http.ServeContent(target, r, st.Name(), modTimeOrZero(st), rs)
		return true
	}

	raw, err := io.ReadAll(f)
	if err != nil {
		http.Error(w, "failed to read asset", http.StatusInternalServerError)
		return true
	}
	http.ServeContent(target, r, st.Name(), modTimeOrZero(st), bytes.NewReader(raw))
	return true
}

func gunzipAsset(gz []byte, expectedLen int64) ([]byte, error) {
	gr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return nil, err
	}
	defer func() { _ = gr.Close() }()
	var buf bytes.Buffer
	if expectedLen > 0 && expectedLen <= 64<<20 {
		buf.Grow(int(expectedLen))
	}
	if _, err := buf.ReadFrom(gr); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func diskAssetETag(st fs.FileInfo, suffix string) string {
	return `"` + strconv.FormatInt(st.Size(), 16) + "-" + strconv.FormatInt(st.ModTime().UnixNano(), 16) + suffix + `"`
}

func servePrecompressedDiskGzip(w http.ResponseWriter, r *http.Request, fsys fs.FS, name string, origStat fs.FileInfo) bool {
	gzFile, err := fsys.Open(name + ".gz")
	if err != nil {
		return false
	}
	defer func() { _ = gzFile.Close() }()

	gzStat, err := gzFile.Stat()
	if err != nil || gzStat.IsDir() || gzStat.Size() <= 0 {
		return false
	}
	if gzStat.ModTime().Compare(origStat.ModTime()) < 0 {
		return false
	}
	w.Header().Set("ETag", diskAssetETag(origStat, "-gz"))
	w.Header().Set("Content-Encoding", "gzip")
	if rs, ok := gzFile.(io.ReadSeeker); ok {
		http.ServeContent(w, r, origStat.Name(), modTimeOrZero(origStat), rs)
		return true
	}
	raw, err := io.ReadAll(gzFile)
	if err != nil {
		return false
	}
	http.ServeContent(w, r, origStat.Name(), modTimeOrZero(origStat), bytes.NewReader(raw))
	return true
}

type gzipResponseWriter struct {
	http.ResponseWriter
	gz          *gzip.Writer
	wroteHeader bool
	compress    bool
	isHead      bool
}

func (g *gzipResponseWriter) WriteHeader(code int) {
	if g.wroteHeader {
		return
	}
	g.wroteHeader = true
	if code == http.StatusOK {
		g.compress = true
		g.Header().Set("Content-Encoding", "gzip")
		g.Header().Del("Content-Length")
	}
	g.ResponseWriter.WriteHeader(code)
}

func (g *gzipResponseWriter) Write(p []byte) (int, error) {
	if !g.wroteHeader {
		g.WriteHeader(http.StatusOK)
	}
	if !g.compress {
		return g.ResponseWriter.Write(p)
	}
	if g.gz == nil {
		g.gz = gzipWriterPool.Get().(*gzip.Writer)
		g.gz.Reset(g.ResponseWriter)
	}
	return g.gz.Write(p)
}

func (g *gzipResponseWriter) Close() {
	if g.compress && g.gz == nil && !g.isHead {
		// Defense-in-depth: if Content-Encoding: gzip was sent with a 200 GET header
		// but no Write occurred, emit a valid empty gzip stream.
		g.gz = gzipWriterPool.Get().(*gzip.Writer)
		g.gz.Reset(g.ResponseWriter)
	}
	if g.gz == nil {
		return
	}
	_ = g.gz.Close()
	g.gz.Reset(io.Discard)
	gzipWriterPool.Put(g.gz)
	g.gz = nil
}

func addVaryHeader(hdr http.Header, token string) {
	existing := hdr.Get("Vary")
	if existing == "" {
		hdr.Set("Vary", token)
		return
	}
	for part := range strings.SplitSeq(existing, ",") {
		if strings.EqualFold(strings.TrimSpace(part), token) {
			return
		}
	}
	hdr.Set("Vary", existing+", "+token)
}

func acceptsGzip(r *http.Request) bool {
	values := r.Header.Values("Accept-Encoding")
	if len(values) == 0 {
		return false
	}
	for _, ae := range values {
		for item := range strings.SplitSeq(ae, ",") {
			parts := strings.Split(strings.TrimSpace(item), ";")
			enc := strings.ToLower(strings.TrimSpace(parts[0]))
			if enc != "gzip" {
				continue
			}
			q := 1.0
			for _, param := range parts[1:] {
				kv := strings.SplitN(strings.TrimSpace(param), "=", 2)
				if len(kv) == 2 && strings.EqualFold(strings.TrimSpace(kv[0]), "q") {
					if parsed, err := strconv.ParseFloat(strings.TrimSpace(kv[1]), 64); err == nil {
						q = parsed
					}
				}
			}
			return q > 0
		}
	}
	return false
}

func isCompressible(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".js", ".mjs", ".css", ".wasm", ".svg", ".json", ".html", ".htm", ".xml", ".txt", ".map":
		return true
	default:
		return false
	}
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
