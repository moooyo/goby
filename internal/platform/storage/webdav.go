package storage

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/platform/netguard"
)

var (
	_ Backend      = (*WebDAVBackend)(nil)
	_ StreamWalker = (*WebDAVBackend)(nil)
	_ DirReader    = (*WebDAVBackend)(nil)
)

const (
	defaultWebDAVTimeout        = 30 * time.Second
	defaultWebDAVMaxDepth       = 64
	maxWebDAVPropfindBodyBytes  = 16 << 20 // 16 MiB XML safety cap per directory PROPFIND
	maxWebDAVDiscardOn200Bytes  = 8 << 20  // 8 MiB safety cap if server ignores Range header
	maxWebDAVErrorDrainBytes    = 4096     // bounded drain for HEAD/error/redirect response bodies
	webdavPropfindRequestXML    = `<?xml version="1.0" encoding="utf-8"?><D:propfind xmlns:D="DAV:"><D:prop><D:resourcetype/><D:getcontentlength/><D:getlastmodified/><D:getetag/></D:prop></D:propfind>`
)

// WebDAVConfig configures a pure-stdlib read-only WebDAV storage.Backend.
type WebDAVConfig struct {
	BaseURL      string // http:// or https:// base URL (converted from webdav:// or webdavs://)
	Username     string
	Password     string
	Timeout      time.Duration     // ResponseHeaderTimeout; defaults to 30s
	MaxDepth     int               // max directory recursion depth; defaults to 64
	HTTPClient   *http.Client      // optional custom HTTP client (overrides default SSRF-safe client)
	NetguardOpts *netguard.Options // optional SSRF policy when HTTPClient is nil
}

// WebDAVBackend implements storage.Backend and storage.StreamWalker over
// standard WebDAV (RFC 4918) using pure Go stdlib (net/http + encoding/xml).
// All operations are strictly read-only.
type WebDAVBackend struct {
	baseURL    *url.URL
	basePath   string // normalized slash-prefixed base path without trailing slash ("" or "/dav/media")
	username   string
	password   string
	maxDepth   int
	httpClient *http.Client
	ownsHTTP   bool
	closeOnce  sync.Once
}

// ParseWebDAVURI parses a webdav:// or webdavs:// URI (with optional Basic
// auth userinfo) into a normalized WebDAVConfig.
func ParseWebDAVURI(rawURI string) (WebDAVConfig, error) {
	raw := strings.TrimSpace(rawURI)
	if raw == "" {
		return WebDAVConfig{}, fmt.Errorf("%w: empty webdav URI", ErrInvalidPath)
	}
	if strings.ContainsRune(raw, 0) {
		return WebDAVConfig{}, fmt.Errorf("%w: webdav URI contains NUL byte", ErrInvalidPath)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return WebDAVConfig{}, fmt.Errorf("%w: invalid webdav URI: %v", ErrInvalidPath, err)
	}
	var httpScheme string
	switch strings.ToLower(u.Scheme) {
	case "webdav", "http":
		httpScheme = "http"
	case "webdavs", "https":
		httpScheme = "https"
	default:
		return WebDAVConfig{}, fmt.Errorf("%w: unsupported webdav URI scheme %q", ErrInvalidPath, u.Scheme)
	}
	if u.Host == "" {
		return WebDAVConfig{}, fmt.Errorf("%w: webdav URI missing host", ErrInvalidPath)
	}

	var user, pass string
	if u.User != nil {
		user = u.User.Username()
		pass, _ = u.User.Password()
	}

	cleanURL := *u
	cleanURL.Scheme = httpScheme
	cleanURL.User = nil
	cleanURL.RawQuery = ""
	cleanURL.Fragment = ""

	return WebDAVConfig{
		BaseURL:  cleanURL.String(),
		Username: user,
		Password: pass,
	}, nil
}

// NewWebDAVBackendFromURI parses rawURI (webdav:// or webdavs://) and merges
// it with defaults to construct a WebDAVBackend.
func NewWebDAVBackendFromURI(rawURI string, defaults WebDAVConfig) (*WebDAVBackend, error) {
	parsed, err := ParseWebDAVURI(rawURI)
	if err != nil {
		return nil, err
	}
	cfg := defaults
	cfg.BaseURL = parsed.BaseURL
	if parsed.Username != "" {
		cfg.Username = parsed.Username
		cfg.Password = parsed.Password
	}
	return NewWebDAVBackend(cfg)
}

// NewWebDAVBackend validates cfg and constructs a read-only WebDAVBackend.
func NewWebDAVBackend(cfg WebDAVConfig) (*WebDAVBackend, error) {
	rawBase := strings.TrimSpace(cfg.BaseURL)
	if rawBase == "" {
		return nil, fmt.Errorf("%w: webdav base URL is required", ErrInvalidPath)
	}
	if strings.ContainsRune(rawBase, 0) {
		return nil, fmt.Errorf("%w: webdav base URL contains NUL byte", ErrInvalidPath)
	}
	u, err := url.Parse(rawBase)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("%w: invalid webdav base URL %q", ErrInvalidPath, rawBase)
	}
	switch strings.ToLower(u.Scheme) {
	case "webdav":
		u.Scheme = "http"
	case "webdavs":
		u.Scheme = "https"
	case "http", "https":
		u.Scheme = strings.ToLower(u.Scheme)
	default:
		return nil, fmt.Errorf("%w: unsupported webdav scheme %q", ErrInvalidPath, u.Scheme)
	}

	username := cfg.Username
	password := cfg.Password
	if u.User != nil {
		if username == "" {
			username = u.User.Username()
			password, _ = u.User.Password()
		}
		u.User = nil
	}
	u.RawQuery = ""
	u.Fragment = ""

	basePath := strings.TrimRight(path.Clean("/"+strings.TrimLeft(u.Path, "/")), "/")
	if basePath == "/" {
		basePath = ""
	}
	u.Path = basePath
	u.RawPath = ""

	maxDepth := cfg.MaxDepth
	if maxDepth <= 0 {
		maxDepth = defaultWebDAVMaxDepth
	}

	hc := cfg.HTTPClient
	ownsHTTP := false
	if hc == nil {
		headerTimeout := cfg.Timeout
		if headerTimeout <= 0 {
			headerTimeout = defaultWebDAVTimeout
		}
		ngOpts := netguard.Options{AllowPrivate: true}
		if cfg.NetguardOpts != nil {
			ngOpts = *cfg.NetguardOpts
		}
		baseTransport := &http.Transport{
			Proxy:                 nil,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          100,
			MaxIdleConnsPerHost:   32,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: headerTimeout,
			ExpectContinueTimeout: 1 * time.Second,
		}
		baseTransport.DialContext = netguard.NewSafeDialContext(&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}, ngOpts)
		hc = &http.Client{
			Timeout:       0, // streaming GETs governed by caller ctx
			Transport:     baseTransport,
			CheckRedirect: netguard.DisableRedirects,
		}
		ownsHTTP = true
	}

	return &WebDAVBackend{
		baseURL:    u,
		basePath:   basePath,
		username:   username,
		password:   password,
		maxDepth:   maxDepth,
		httpClient: hc,
		ownsHTTP:   ownsHTTP,
	}, nil
}

func (b *WebDAVBackend) buildTargetURL(cleanRel string, isDir bool) string {
	u := *b.baseURL
	var segs []string
	if b.basePath != "" {
		for s := range strings.SplitSeq(strings.TrimPrefix(b.basePath, "/"), "/") {
			if s != "" {
				segs = append(segs, url.PathEscape(s))
			}
		}
	}
	if cleanRel != "" {
		for s := range strings.SplitSeq(cleanRel, "/") {
			if s != "" {
				segs = append(segs, url.PathEscape(s))
			}
		}
	}
	joined := "/" + strings.Join(segs, "/")
	if isDir && !strings.HasSuffix(joined, "/") {
		joined += "/"
	}
	u.RawPath = joined
	if decoded, err := url.PathUnescape(joined); err == nil {
		u.Path = decoded
	} else {
		u.Path = joined
	}
	return u.String()
}

func (b *WebDAVBackend) newRequest(ctx context.Context, method, targetURL string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, targetURL, body)
	if err != nil {
		return nil, err
	}
	if b.username != "" || b.password != "" {
		req.SetBasicAuth(b.username, b.password)
	}
	return req, nil
}

// Walk enumerates regular files in deterministic UTF-8 lexical order via
// recursive PROPFIND Depth: 1.
func (b *WebDAVBackend) Walk(ctx context.Context, prefix, cursor string, pageSize int) (WalkPage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := CheckOriginContext(ctx); err != nil {
		return WalkPage{}, err
	}
	cleanPrefix, err := cleanWalkPrefix(prefix)
	if err != nil {
		return WalkPage{}, err
	}
	limit := normalizePageSize(pageSize)

	entries := make([]FileEntry, 0, min(limit, 128))
	hasMore := false
	errStop := errors.New("webdav walk page full")

	walkErr := b.WalkStream(ctx, cleanPrefix, func(entry FileEntry) error {
		if cursor != "" && entry.RelPath <= cursor {
			return nil
		}
		if len(entries) >= limit {
			hasMore = true
			return errStop
		}
		entries = append(entries, entry)
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, errStop) {
		return WalkPage{}, walkErr
	}

	var nextCursor string
	if hasMore && len(entries) > 0 {
		nextCursor = entries[len(entries)-1].RelPath
	}
	return WalkPage{
		Entries:    entries,
		NextCursor: nextCursor,
		Done:       !hasMore,
	}, nil
}

// WalkStream recursively traverses WebDAV collections via PROPFIND Depth: 1,
// emitting regular files in strictly deterministic UTF-8 lexical order with
// bounded recursion depth and cycle protection.
func (b *WebDAVBackend) WalkStream(ctx context.Context, prefix string, fn func(FileEntry) error) error {
	if fn == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := CheckOriginContext(ctx); err != nil {
		return err
	}
	cleanPrefix, err := cleanWalkPrefix(prefix)
	if err != nil {
		return err
	}

	visited := make(map[string]struct{})
	startDir := ""
	if cleanPrefix != "" {
		// Check whether prefix itself is a file or collection.
		entry, statErr := b.Stat(ctx, cleanPrefix)
		if statErr != nil {
			if errors.Is(statErr, ErrNotFound) {
				return nil
			}
			return statErr
		}
		if !entry.IsDir {
			return fn(entry)
		}
		startDir = cleanPrefix
	}
	return b.walkDir(ctx, startDir, cleanPrefix, 0, visited, fn)
}

func (b *WebDAVBackend) walkDir(
	ctx context.Context,
	curDir string,
	cleanPrefix string,
	depth int,
	visited map[string]struct{},
	fn func(FileEntry) error,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if depth > b.maxDepth {
		return fmt.Errorf("storage/webdav: walk depth exceeded limit %d at %q", b.maxDepth, curDir)
	}
	if _, seen := visited[curDir]; seen {
		return nil
	}
	visited[curDir] = struct{}{}

	children, err := b.propfind(ctx, curDir, "1")
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	}

	// Sort children by (isDir ? RelPath + "/" : RelPath) so streaming DFS visits
	// every file in exact global UTF-8 lexical order (since '-' < '/' < '0').
	sort.Slice(children, func(i, j int) bool {
		ki := children[i].RelPath
		if children[i].IsDir {
			ki += "/"
		}
		kj := children[j].RelPath
		if children[j].IsDir {
			kj += "/"
		}
		return ki < kj
	})

	for _, child := range children {
		if err := ctx.Err(); err != nil {
			return err
		}
		if child.IsDir {
			if err := b.walkDir(ctx, child.RelPath, cleanPrefix, depth+1, visited, fn); err != nil {
				return err
			}
			continue
		}
		if !matchesPrefix(child.RelPath, cleanPrefix) {
			continue
		}
		if err := fn(child); err != nil {
			return err
		}
	}
	return nil
}

// ReadDir lists immediate children of relDir ("" or "." for the storage root)
// via a single PROPFIND Depth: 1 request.
func (b *WebDAVBackend) ReadDir(ctx context.Context, relDir string) ([]FileEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := CheckOriginContext(ctx); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cleanDir, err := cleanDirArg(relDir)
	if err != nil {
		return nil, err
	}
	raw, err := b.propfind(ctx, cleanDir, "1")
	if err != nil {
		return nil, err
	}
	children := make([]FileEntry, 0, len(raw))
	for _, entry := range raw {
		if !isImmediateChild(entry.RelPath, cleanDir) {
			continue
		}
		children = append(children, entry)
	}
	sort.Slice(children, func(i, j int) bool {
		return children[i].RelPath < children[j].RelPath
	})
	return children, nil
}

// Stat retrieves metadata for relPath via HTTP HEAD, falling back to PROPFIND
// Depth: 0 when HEAD is unsupported or does not return a Content-Length.
func (b *WebDAVBackend) Stat(ctx context.Context, relPath string) (FileEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := CheckOriginContext(ctx); err != nil {
		return FileEntry{}, err
	}
	clean, err := CleanRelPath(relPath)
	if err != nil {
		return FileEntry{}, err
	}

	req, err := b.newRequest(ctx, http.MethodHead, b.buildTargetURL(clean, false), nil)
	if err != nil {
		return FileEntry{}, err
	}
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return FileEntry{}, fmt.Errorf("storage/webdav: HEAD %q: %w", clean, err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxWebDAVErrorDrainBytes))
	_ = resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		// Some WebDAV servers return 200 on HEAD for collections with Content-Length <= 0.
		if resp.ContentLength > 0 {
			return FileEntry{
				RelPath: clean,
				Size:    resp.ContentLength,
				MtimeNS: parseWebDAVTimeNS(resp.Header.Get("Last-Modified")),
				ETag:    cleanWebDAVETag(resp.Header.Get("ETag")),
			}, nil
		}
		// Fall through to PROPFIND Depth: 0 to distinguish collection vs missing Content-Length.
	case http.StatusNotFound:
		return FileEntry{}, fmt.Errorf("%w: webdav %q", ErrNotFound, clean)
	case http.StatusMethodNotAllowed, http.StatusMovedPermanently, http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		// Fall through to PROPFIND Depth: 0.
	default:
		return FileEntry{}, fmt.Errorf("storage/webdav: HEAD %q returned HTTP %d", clean, resp.StatusCode)
	}

	items, propErr := b.propfind(ctx, clean, "0")
	if propErr != nil {
		return FileEntry{}, propErr
	}
	for _, it := range items {
		if it.RelPath == clean {
			return it, nil
		}
	}
	return FileEntry{}, fmt.Errorf("%w: webdav %q", ErrNotFound, clean)
}

// OpenRange streams bytes [offset, offset+length) via HTTP GET with an RFC 9110
// Range header.
func (b *WebDAVBackend) OpenRange(ctx context.Context, relPath string, offset, length int64) (io.ReadCloser, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := CheckOriginContext(ctx); err != nil {
		return nil, err
	}
	if offset < 0 {
		return nil, fmt.Errorf("%w: negative offset %d", ErrInvalidPath, offset)
	}
	clean, err := CleanRelPath(relPath)
	if err != nil {
		return nil, err
	}

	req, err := b.newRequest(ctx, http.MethodGet, b.buildTargetURL(clean, false), nil)
	if err != nil {
		return nil, err
	}
	if length > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+length-1))
	} else if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}

	resp, err := b.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("storage/webdav: GET %q: %w", clean, err)
	}

	switch resp.StatusCode {
	case http.StatusPartialContent:
		if length > 0 {
			return &boundedReadCloser{
				r: io.LimitReader(resp.Body, length),
				c: resp.Body,
			}, nil
		}
		return resp.Body, nil

	case http.StatusOK:
		if offset > 0 {
			if offset > maxWebDAVDiscardOn200Bytes {
				_ = resp.Body.Close()
				return nil, fmt.Errorf("storage/webdav: server ignored Range header for %q at offset %d", clean, offset)
			}
			n, copyErr := io.CopyN(io.Discard, resp.Body, offset)
			if copyErr != nil {
				_ = resp.Body.Close()
				if errors.Is(copyErr, io.EOF) && n < offset {
					return io.NopCloser(bytes.NewReader(nil)), nil
				}
				return nil, fmt.Errorf("storage/webdav: skip offset on 200 OK for %q: %w", clean, copyErr)
			}
		}
		if length > 0 {
			return &boundedReadCloser{
				r: io.LimitReader(resp.Body, length),
				c: resp.Body,
			}, nil
		}
		return resp.Body, nil

	case http.StatusRequestedRangeNotSatisfiable:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxWebDAVErrorDrainBytes))
		_ = resp.Body.Close()
		if st, statErr := b.Stat(ctx, clean); statErr == nil && offset >= st.Size {
			return io.NopCloser(bytes.NewReader(nil)), nil
		}
		return nil, fmt.Errorf("storage/webdav: range not satisfiable for %q offset=%d", clean, offset)

	case http.StatusNotFound:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxWebDAVErrorDrainBytes))
		_ = resp.Body.Close()
		return nil, fmt.Errorf("%w: webdav %q", ErrNotFound, clean)

	default:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxWebDAVErrorDrainBytes))
		_ = resp.Body.Close()
		return nil, fmt.Errorf("storage/webdav: GET %q returned HTTP %d", clean, resp.StatusCode)
	}
}

// OpenReaderAt returns a ReaderAtCloser backed by bounded HTTP Range GETs along
// with the authoritative file size from Stat.
func (b *WebDAVBackend) OpenReaderAt(ctx context.Context, relPath string) (ReaderAtCloser, int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := CheckOriginContext(ctx); err != nil {
		return nil, 0, err
	}
	st, err := b.Stat(ctx, relPath)
	if err != nil {
		return nil, 0, err
	}
	if st.IsDir {
		return nil, 0, fmt.Errorf("%w: %q is a directory", ErrInvalidPath, st.RelPath)
	}
	return &rangeReaderAt{
		ctx:     ctx,
		backend: b,
		relPath: st.RelPath,
		size:    st.Size,
	}, st.Size, nil
}

// Close releases idle HTTP connections owned by the WebDAVBackend.
func (b *WebDAVBackend) Close() error {
	b.closeOnce.Do(func() {
		if b.ownsHTTP && b.httpClient != nil {
			b.httpClient.CloseIdleConnections()
		}
	})
	return nil
}

// --- WebDAV PROPFIND XML codec ---

type davMultistatus struct {
	Responses []davResponse `xml:"response"`
}

type davResponse struct {
	Href      string        `xml:"href"`
	Propstats []davPropstat `xml:"propstat"`
}

type davPropstat struct {
	Prop   davProp `xml:"prop"`
	Status string  `xml:"status"`
}

type davProp struct {
	ResourceType  davResourceType `xml:"resourcetype"`
	ContentLength string          `xml:"getcontentlength"`
	LastModified  string          `xml:"getlastmodified"`
	ETag          string          `xml:"getetag"`
}

type davResourceType struct {
	Collection *struct{} `xml:"collection"`
}

// sameHostTrailingSlashRedirect validates that a 301/308 Location header points
// strictly to the same scheme+host+query with only a trailing "/" added to the
// path, preventing open redirects and SSRF while allowing standard WebDAV
// directory canonicalization.
func sameHostTrailingSlashRedirect(origURL, location string) (string, bool) {
	loc := strings.TrimSpace(location)
	if loc == "" {
		return "", false
	}
	orig, err := url.Parse(origURL)
	if err != nil {
		return "", false
	}
	resolved, err := orig.Parse(loc)
	if err != nil {
		return "", false
	}
	if !strings.EqualFold(resolved.Scheme, orig.Scheme) || !strings.EqualFold(resolved.Host, orig.Host) {
		return "", false
	}
	if resolved.User != nil || resolved.RawQuery != orig.RawQuery {
		return "", false
	}
	if strings.HasSuffix(orig.Path, "/") || resolved.Path != orig.Path+"/" {
		return "", false
	}
	return resolved.String(), true
}

func (b *WebDAVBackend) doPropfindRequest(ctx context.Context, targetURL, depth string) (*http.Response, error) {
	req, err := b.newRequest(ctx, "PROPFIND", targetURL, strings.NewReader(webdavPropfindRequestXML))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Depth", depth)
	req.Header.Set("Content-Type", "application/xml; charset=utf-8")
	return b.httpClient.Do(req)
}

func (b *WebDAVBackend) propfind(ctx context.Context, cleanRel, depth string) ([]FileEntry, error) {
	isDirTarget := depth == "1" || cleanRel == ""
	targetURL := b.buildTargetURL(cleanRel, isDirTarget)

	resp, err := b.doPropfindRequest(ctx, targetURL, depth)
	if err != nil {
		return nil, fmt.Errorf("storage/webdav: PROPFIND %q: %w", cleanRel, err)
	}
	if !isDirTarget && (resp.StatusCode == http.StatusMovedPermanently || resp.StatusCode == http.StatusPermanentRedirect) {
		loc := resp.Header.Get("Location")
		if retryURL, ok := sameHostTrailingSlashRedirect(targetURL, loc); ok {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxWebDAVErrorDrainBytes))
			_ = resp.Body.Close()
			resp, err = b.doPropfindRequest(ctx, retryURL, depth)
			if err != nil {
				return nil, fmt.Errorf("storage/webdav: PROPFIND %q (trailing slash retry): %w", cleanRel, err)
			}
		}
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxWebDAVErrorDrainBytes))
		return nil, fmt.Errorf("%w: webdav %q", ErrNotFound, cleanRel)
	}
	if resp.StatusCode != http.StatusMultiStatus && resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxWebDAVErrorDrainBytes))
		return nil, fmt.Errorf("storage/webdav: PROPFIND %q returned HTTP %d", cleanRel, resp.StatusCode)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxWebDAVPropfindBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("storage/webdav: read PROPFIND %q: %w", cleanRel, err)
	}
	if int64(len(raw)) > maxWebDAVPropfindBodyBytes {
		return nil, fmt.Errorf("storage/webdav: PROPFIND response for %q exceeds %d bytes", cleanRel, maxWebDAVPropfindBodyBytes)
	}

	var ms davMultistatus
	if err := xml.Unmarshal(raw, &ms); err != nil {
		return nil, fmt.Errorf("storage/webdav: parse PROPFIND XML for %q: %w", cleanRel, err)
	}

	entries := make([]FileEntry, 0, len(ms.Responses))
	for _, r := range ms.Responses {
		rel, hrefTrailingSlash, ok := b.hrefToRelPath(r.Href)
		if !ok {
			continue
		}
		if depth == "1" && (rel == "" || rel == cleanRel) {
			continue
		}
		if rel == "" {
			continue
		}
		cleanChild, cleanErr := CleanRelPath(rel)
		if cleanErr != nil {
			continue
		}

		var (
			foundOK bool
			isDir   = hrefTrailingSlash
			size    int64
			mtimeNS int64
			etag    string
		)
		for _, ps := range r.Propstats {
			if !davStatusIs200(ps.Status) {
				continue
			}
			foundOK = true
			if ps.Prop.ResourceType.Collection != nil {
				isDir = true
			}
			if cl := strings.TrimSpace(ps.Prop.ContentLength); cl != "" {
				if v, parseErr := strconv.ParseInt(cl, 10, 64); parseErr == nil && v >= 0 {
					size = v
				}
			}
			if lm := strings.TrimSpace(ps.Prop.LastModified); lm != "" {
				mtimeNS = parseWebDAVTimeNS(lm)
			}
			if et := strings.TrimSpace(ps.Prop.ETag); et != "" {
				etag = cleanWebDAVETag(et)
			}
		}
		if !foundOK {
			continue
		}
		if isDir {
			size = 0
		}
		entries = append(entries, FileEntry{
			RelPath: cleanChild,
			Size:    size,
			MtimeNS: mtimeNS,
			ETag:    etag,
			IsDir:   isDir,
		})
	}
	return entries, nil
}

func (b *WebDAVBackend) hrefToRelPath(rawHref string) (rel string, trailingSlash bool, ok bool) {
	trimmed := strings.TrimSpace(rawHref)
	if trimmed == "" {
		return "", false, false
	}
	var hrefPath string
	if strings.Contains(trimmed, "://") {
		u, err := url.Parse(trimmed)
		if err != nil {
			return "", false, false
		}
		hrefPath = u.Path
	} else {
		if q := strings.IndexByte(trimmed, '?'); q >= 0 {
			trimmed = trimmed[:q]
		}
		decoded, err := url.PathUnescape(trimmed)
		if err != nil {
			hrefPath = trimmed
		} else {
			hrefPath = decoded
		}
	}

	trailingSlash = strings.HasSuffix(hrefPath, "/")
	norm := strings.TrimRight(path.Clean("/"+strings.TrimLeft(hrefPath, "/")), "/")
	if norm == "/" {
		norm = ""
	}

	if b.basePath != "" {
		if norm == b.basePath {
			return "", true, true
		}
		pfx := b.basePath + "/"
		if !strings.HasPrefix(norm, pfx) {
			return "", false, false
		}
		return strings.TrimPrefix(norm, pfx), trailingSlash, true
	}
	return strings.TrimPrefix(norm, "/"), trailingSlash, true
}

func davStatusIs200(status string) bool {
	s := strings.TrimSpace(status)
	if s == "" {
		return true
	}
	return strings.Contains(s, " 200 ") || strings.HasSuffix(s, " 200")
}

func parseWebDAVTimeNS(raw string) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if t, err := http.ParseTime(raw); err == nil {
		return t.UTC().UnixNano()
	}
	for _, layout := range []string{time.RFC1123Z, time.RFC1123, time.RFC3339, time.RFC3339Nano} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC().UnixNano()
		}
	}
	return 0
}

func cleanWebDAVETag(raw string) string {
	s := strings.TrimSpace(raw)
	weak := false
	switch {
	case strings.HasPrefix(s, "W/"):
		weak = true
		s = s[2:]
	case strings.HasPrefix(s, "w/"):
		weak = true
		s = s[2:]
	}
	s = strings.Trim(strings.TrimSpace(s), `"`)
	if s == "" {
		return ""
	}
	if weak {
		return "W/" + s
	}
	return s
}
