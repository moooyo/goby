package storage

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/platform/netguard"
)

type mockS3Object struct {
	data    []byte
	modTime time.Time
	etag    string
}

func newMockS3Server(t *testing.T, bucket string, objects map[string]mockS3Object, maxPage int) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var rangeCalls atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/")
		prefix := bucket + "/"
		if p == bucket || p == prefix {
			if r.Method != http.MethodGet || r.URL.Query().Get("list-type") != "2" {
				http.Error(w, "unsupported bucket op", http.StatusBadRequest)
				return
			}
			q := r.URL.Query()
			keyPrefix := q.Get("prefix")
			delimiter := q.Get("delimiter")
			startAfter := q.Get("start-after")
			contToken := q.Get("continuation-token")
			urlEncode := q.Get("encoding-type") == "url"
			reqMax := maxPage
			if mk, err := strconv.Atoi(q.Get("max-keys")); err == nil && mk > 0 && (reqMax <= 0 || mk < reqMax) {
				reqMax = mk
			}
			if reqMax <= 0 {
				reqMax = 1000
			}

			keys := make([]string, 0, len(objects))
			for k := range objects {
				if keyPrefix != "" && !strings.HasPrefix(k, keyPrefix) {
					continue
				}
				if delimiter != "" {
					rest := strings.TrimPrefix(k, keyPrefix)
					if strings.Contains(rest, delimiter) {
						continue
					}
				}
				if startAfter != "" && k <= startAfter {
					continue
				}
				keys = append(keys, k)
			}
			sort.Strings(keys)

			startIdx := 0
			if contToken != "" {
				if v, err := strconv.Atoi(contToken); err == nil && v >= 0 && v <= len(keys) {
					startIdx = v
				}
			}
			endIdx := min(startIdx+reqMax, len(keys))
			truncated := endIdx < len(keys)

			var sb strings.Builder
			sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?>`)
			sb.WriteString(`<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
			sb.WriteString("<Name>" + bucket + "</Name>")
			if urlEncode {
				sb.WriteString("<EncodingType>url</EncodingType>")
			}
			sb.WriteString(fmt.Sprintf("<IsTruncated>%v</IsTruncated>", truncated))
			if truncated {
				sb.WriteString(fmt.Sprintf("<NextContinuationToken>%d</NextContinuationToken>", endIdx))
			}
			for _, k := range keys[startIdx:endIdx] {
				obj := objects[k]
				outKey := k
				if urlEncode {
					outKey = url.QueryEscape(k)
				}
				var esc bytes.Buffer
				_ = xml.EscapeText(&esc, []byte(outKey))
				sb.WriteString("<Contents>")
				sb.WriteString("<Key>" + esc.String() + "</Key>")
				sb.WriteString("<LastModified>" + obj.modTime.UTC().Format(time.RFC3339) + "</LastModified>")
				sb.WriteString(`<ETag>"` + obj.etag + `"</ETag>`)
				sb.WriteString(fmt.Sprintf("<Size>%d</Size>", len(obj.data)))
				sb.WriteString("</Contents>")
			}
			sb.WriteString("</ListBucketResult>")
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(sb.String()))
			return
		}

		if !strings.HasPrefix(p, prefix) {
			http.Error(w, "NoSuchBucket", http.StatusNotFound)
			return
		}
		key := strings.TrimPrefix(p, prefix)
		obj, ok := objects[key]
		if !ok {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`<Error><Code>NoSuchKey</Code><Message>not found</Message></Error>`))
			return
		}

		w.Header().Set("ETag", `"`+obj.etag+`"`)
		w.Header().Set("Last-Modified", obj.modTime.UTC().Format(http.TimeFormat))
		w.Header().Set("Accept-Ranges", "bytes")

		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
			w.WriteHeader(http.StatusOK)
			return
		}

		if r.Method == http.MethodGet {
			rangeCalls.Add(1)
			serveMockRange(w, r, obj.data)
			return
		}
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}))
	t.Cleanup(srv.Close)
	return srv, &rangeCalls
}

func serveMockRange(w http.ResponseWriter, r *http.Request, data []byte) {
	rng := strings.TrimSpace(r.Header.Get("Range"))
	if rng == "" {
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
		return
	}
	spec := strings.TrimPrefix(rng, "bytes=")
	parts := strings.SplitN(spec, "-", 2)
	if len(parts) != 2 {
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	start, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || start < 0 || start >= int64(len(data)) {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(data)))
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	end := int64(len(data)) - 1
	if parts[1] != "" {
		parsedEnd, perr := strconv.ParseInt(parts[1], 10, 64)
		if perr != nil || parsedEnd < start {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(data)))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		if parsedEnd < end {
			end = parsedEnd
		}
	}
	slice := data[start : end+1]
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
	w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write(slice)
}

func TestS3Backend_WalkStatRangeAndSecurity(t *testing.T) {
	t.Parallel()

	mod := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	movieData := bytes.Repeat([]byte("0123456789ABCDEF"), 64) // 1024 bytes
	objects := map[string]mockS3Object{
		"media/":                        {data: nil, modTime: mod, etag: "dir"},
		"media/a/clip one.mkv":          {data: movieData, modTime: mod, etag: "etag-a"},
		"media/b/sub/episode.mp4":       {data: []byte("hello-mp4-payload"), modTime: mod, etag: "etag-b"},
		"media/c.srt":                   {data: []byte("1\n00:00:01,000 --> 00:00:02,000\nHi\n"), modTime: mod, etag: "etag-c"},
		"other/outside.mkv":             {data: []byte("ignored"), modTime: mod, etag: "etag-other"},
	}

	srv, rangeCalls := newMockS3Server(t, "test-bucket", objects, 2)

	backend, err := NewS3BackendFromURI("s3://test-bucket/media", S3Config{
		Endpoint:        srv.URL,
		Region:          "us-east-1",
		AccessKeyID:     "test-ak",
		SecretAccessKey: "test-sk",
		UsePathStyle:    true,
		HTTPClient:      srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewS3BackendFromURI: %v", err)
	}
	defer func() { _ = backend.Close() }()

	ctx := context.Background()

	// 1. WalkStream across paginated ListObjectsV2.
	var streamed []FileEntry
	if err := backend.WalkStream(ctx, "", func(fe FileEntry) error {
		streamed = append(streamed, fe)
		return nil
	}); err != nil {
		t.Fatalf("WalkStream: %v", err)
	}
	wantPaths := []string{"a/clip one.mkv", "b/sub/episode.mp4", "c.srt"}
	if len(streamed) != len(wantPaths) {
		t.Fatalf("WalkStream count = %d, want %d (%+v)", len(streamed), len(wantPaths), streamed)
	}
	for i, want := range wantPaths {
		if streamed[i].RelPath != want {
			t.Fatalf("WalkStream[%d].RelPath = %q, want %q", i, streamed[i].RelPath, want)
		}
	}
	if streamed[0].ETag != "etag-a" || streamed[0].Size != int64(len(movieData)) || streamed[0].MtimeNS != mod.UnixNano() {
		t.Fatalf("unexpected WalkStream[0] metadata: %+v", streamed[0])
	}

	// 2. Paginated Walk with cursor.
	p1, err := backend.Walk(ctx, "", "", 2)
	if err != nil {
		t.Fatalf("Walk page 1: %v", err)
	}
	if p1.Done || len(p1.Entries) != 2 || p1.NextCursor != "b/sub/episode.mp4" {
		t.Fatalf("unexpected Walk page 1: %+v", p1)
	}
	p2, err := backend.Walk(ctx, "", p1.NextCursor, 2)
	if err != nil {
		t.Fatalf("Walk page 2: %v", err)
	}
	if !p2.Done || len(p2.Entries) != 1 || p2.Entries[0].RelPath != "c.srt" {
		t.Fatalf("unexpected Walk page 2: %+v", p2)
	}

	// 3. Stat existing + missing + traversal rejection.
	st, err := backend.Stat(ctx, "a/clip one.mkv")
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if st.Size != int64(len(movieData)) || st.ETag != "etag-a" {
		t.Fatalf("unexpected Stat: %+v", st)
	}
	if _, err := backend.Stat(ctx, "missing.mkv"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Stat missing err = %v, want ErrNotFound", err)
	}
	for _, bad := range []string{"../other/outside.mkv", "/etc/passwd", `a\b.mkv`, ""} {
		if _, err := backend.Stat(ctx, bad); !errors.Is(err, ErrInvalidPath) {
			t.Fatalf("Stat(%q) err = %v, want ErrInvalidPath", bad, err)
		}
		if _, err := backend.OpenRange(ctx, bad, 0, 10); !errors.Is(err, ErrInvalidPath) {
			t.Fatalf("OpenRange(%q) err = %v, want ErrInvalidPath", bad, err)
		}
	}

	// 4. OpenRange exact slice + past EOF empty reader.
	rc, err := backend.OpenRange(ctx, "a/clip one.mkv", 100, 32)
	if err != nil {
		t.Fatalf("OpenRange: %v", err)
	}
	gotSlice, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("ReadAll OpenRange: %v", err)
	}
	if !bytes.Equal(gotSlice, movieData[100:132]) {
		t.Fatalf("OpenRange payload mismatch: got %q, want %q", gotSlice, movieData[100:132])
	}

	rcEOF, err := backend.OpenRange(ctx, "a/clip one.mkv", int64(len(movieData))+50, 16)
	if err != nil {
		t.Fatalf("OpenRange past EOF: %v", err)
	}
	eofBytes, err := io.ReadAll(rcEOF)
	_ = rcEOF.Close()
	if err != nil || len(eofBytes) != 0 {
		t.Fatalf("OpenRange past EOF returned (%d bytes, %v), want (0, nil)", len(eofBytes), err)
	}

	// 5. OpenReaderAt mid-file, short tail read, and past-EOF.
	ra, sz, err := backend.OpenReaderAt(ctx, "a/clip one.mkv")
	if err != nil {
		t.Fatalf("OpenReaderAt: %v", err)
	}
	defer func() { _ = ra.Close() }()
	if sz != int64(len(movieData)) {
		t.Fatalf("OpenReaderAt size = %d, want %d", sz, len(movieData))
	}
	buf := make([]byte, 64)
	n, err := ra.ReadAt(buf, 256)
	if err != nil || n != 64 || !bytes.Equal(buf, movieData[256:320]) {
		t.Fatalf("ReadAt mid = (%d, %v), payload match=%v", n, err, bytes.Equal(buf, movieData[256:320]))
	}
	tailBuf := make([]byte, 32)
	n, err = ra.ReadAt(tailBuf, int64(len(movieData))-10)
	if !errors.Is(err, io.EOF) || n != 10 || !bytes.Equal(tailBuf[:10], movieData[len(movieData)-10:]) {
		t.Fatalf("ReadAt tail = (%d, %v), want (10, io.EOF)", n, err)
	}
	n, err = ra.ReadAt(tailBuf, int64(len(movieData)))
	if !errors.Is(err, io.EOF) || n != 0 {
		t.Fatalf("ReadAt past EOF = (%d, %v), want (0, io.EOF)", n, err)
	}
	if rangeCalls.Load() < 3 {
		t.Fatalf("expected >= 3 S3 Range GET calls, got %d", rangeCalls.Load())
	}
}

type mockWebDAVNode struct {
	isDir   bool
	data    []byte
	modTime time.Time
	etag    string
}

func newMockWebDAVServer(t *testing.T, basePath, wantUser, wantPass string, nodes map[string]mockWebDAVNode) *httptest.Server {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if wantUser != "" || wantPass != "" {
			u, p, ok := r.BasicAuth()
			if !ok || u != wantUser || p != wantPass {
				w.Header().Set("WWW-Authenticate", `Basic realm="webdav"`)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}

		reqPath := strings.TrimRight(path.Clean("/"+strings.TrimLeft(r.URL.Path, "/")), "/")
		if reqPath == "/" {
			reqPath = ""
		}
		if basePath != "" && reqPath != basePath && !strings.HasPrefix(reqPath, basePath+"/") {
			http.NotFound(w, r)
			return
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(reqPath, basePath), "/")

		switch r.Method {
		case "PROPFIND":
			depth := r.Header.Get("Depth")
			if rel != "" {
				node, ok := nodes[rel]
				if !ok {
					http.NotFound(w, r)
					return
				}
				if depth == "0" || !node.isDir {
					writeDAVMultistatus(w, basePath, map[string]mockWebDAVNode{rel: node})
					return
				}
			}
			// Depth: 1 — return self plus direct children of rel.
			out := make(map[string]mockWebDAVNode)
			out[rel] = mockWebDAVNode{isDir: true}
			for k, v := range nodes {
				var parent string
				if idx := strings.LastIndexByte(k, '/'); idx >= 0 {
					parent = k[:idx]
				}
				if parent == rel {
					out[k] = v
				}
			}
			writeDAVMultistatus(w, basePath, out)
			return

		case http.MethodHead:
			node, ok := nodes[rel]
			if !ok {
				http.NotFound(w, r)
				return
			}
			if node.isDir {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(node.data)))
			w.Header().Set("Last-Modified", node.modTime.UTC().Format(http.TimeFormat))
			w.Header().Set("ETag", `"`+node.etag+`"`)
			w.Header().Set("Accept-Ranges", "bytes")
			w.WriteHeader(http.StatusOK)
			return

		case http.MethodGet:
			node, ok := nodes[rel]
			if !ok || node.isDir {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("ETag", `"`+node.etag+`"`)
			w.Header().Set("Last-Modified", node.modTime.UTC().Format(http.TimeFormat))
			w.Header().Set("Accept-Ranges", "bytes")
			serveMockRange(w, r, node.data)
			return

		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func writeDAVMultistatus(w http.ResponseWriter, basePath string, items map[string]mockWebDAVNode) {
	keys := make([]string, 0, len(items))
	for k := range items {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var sb strings.Builder
	sb.WriteString(`<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:">`)
	for _, rel := range keys {
		node := items[rel]
		var segs []string
		if basePath != "" {
			for s := range strings.SplitSeq(strings.TrimPrefix(basePath, "/"), "/") {
				if s != "" {
					segs = append(segs, url.PathEscape(s))
				}
			}
		}
		if rel != "" {
			for s := range strings.SplitSeq(rel, "/") {
				segs = append(segs, url.PathEscape(s))
			}
		}
		href := "/" + strings.Join(segs, "/")
		if node.isDir && !strings.HasSuffix(href, "/") {
			href += "/"
		}
		sb.WriteString("<D:response><D:href>" + href + "</D:href><D:propstat><D:prop>")
		if node.isDir {
			sb.WriteString("<D:resourcetype><D:collection/></D:resourcetype>")
		} else {
			sb.WriteString("<D:resourcetype/>")
			sb.WriteString(fmt.Sprintf("<D:getcontentlength>%d</D:getcontentlength>", len(node.data)))
			if !node.modTime.IsZero() {
				sb.WriteString("<D:getlastmodified>" + node.modTime.UTC().Format(http.TimeFormat) + "</D:getlastmodified>")
			}
			if node.etag != "" {
				sb.WriteString(`<D:getetag>"` + node.etag + `"</D:getetag>`)
			}
		}
		sb.WriteString("</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>")
	}
	sb.WriteString("</D:multistatus>")
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)
	_, _ = w.Write([]byte(sb.String()))
}

func TestWebDAVBackend_WalkStatRangeAndLexicalOrder(t *testing.T) {
	t.Parallel()

	mod := time.Date(2026, 7, 15, 8, 30, 0, 0, time.UTC)
	payload := bytes.Repeat([]byte("WEBDAV-RANGE-TEST-"), 64)
	nodes := map[string]mockWebDAVNode{
		"dir":             {isDir: true},
		"dir/child 1.mkv": {data: payload, modTime: mod, etag: "dav-1"},
		"dir/nested":      {isDir: true},
		"dir/nested/z.ts": {data: []byte("nested-ts"), modTime: mod, etag: "dav-2"},
		"dir-2.mkv":       {data: []byte("dash-before-slash"), modTime: mod, etag: "dav-dash"},
		"dir0.mkv":        {data: []byte("zero-after-slash"), modTime: mod, etag: "dav-zero"},
	}

	srv := newMockWebDAVServer(t, "/dav/media", "goby", "secret", nodes)
	davURI := strings.Replace(srv.URL, "http://", "webdav://goby:secret@", 1) + "/dav/media"

	backend, err := NewWebDAVBackendFromURI(davURI, WebDAVConfig{
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewWebDAVBackendFromURI: %v", err)
	}
	defer func() { _ = backend.Close() }()

	ctx := context.Background()

	// Verify exact global UTF-8 lexical order: '-' (45) < '/' (47) < '0' (48).
	var got []string
	if err := backend.WalkStream(ctx, "", func(fe FileEntry) error {
		got = append(got, fe.RelPath)
		return nil
	}); err != nil {
		t.Fatalf("WalkStream: %v", err)
	}
	want := []string{"dir-2.mkv", "dir/child 1.mkv", "dir/nested/z.ts", "dir0.mkv"}
	if len(got) != len(want) {
		t.Fatalf("WalkStream = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("WalkStream[%d] = %q, want %q (all=%v)", i, got[i], want[i], got)
		}
	}

	// Prefix walk into subdirectory.
	var sub []string
	if err := backend.WalkStream(ctx, "dir", func(fe FileEntry) error {
		sub = append(sub, fe.RelPath)
		return nil
	}); err != nil {
		t.Fatalf("WalkStream(dir): %v", err)
	}
	if len(sub) != 2 || sub[0] != "dir/child 1.mkv" || sub[1] != "dir/nested/z.ts" {
		t.Fatalf("WalkStream(dir) = %v", sub)
	}

	// Stat + missing + traversal rejection.
	st, err := backend.Stat(ctx, "dir/child 1.mkv")
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if st.Size != int64(len(payload)) || st.ETag != "dav-1" || st.MtimeNS != mod.UnixNano() {
		t.Fatalf("unexpected Stat: %+v", st)
	}
	if _, err := backend.Stat(ctx, "does-not-exist.mkv"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Stat missing err = %v, want ErrNotFound", err)
	}
	if _, err := backend.OpenRange(ctx, "../escape.mkv", 0, 16); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("OpenRange traversal err = %v, want ErrInvalidPath", err)
	}

	// OpenRange + OpenReaderAt.
	rc, err := backend.OpenRange(ctx, "dir/child 1.mkv", 50, 40)
	if err != nil {
		t.Fatalf("OpenRange: %v", err)
	}
	chunk, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !bytes.Equal(chunk, payload[50:90]) {
		t.Fatalf("OpenRange = (%q, %v), want %q", chunk, err, payload[50:90])
	}

	ra, sz, err := backend.OpenReaderAt(ctx, "dir/child 1.mkv")
	if err != nil {
		t.Fatalf("OpenReaderAt: %v", err)
	}
	defer func() { _ = ra.Close() }()
	if sz != int64(len(payload)) {
		t.Fatalf("OpenReaderAt size = %d, want %d", sz, len(payload))
	}
	buf := make([]byte, 32)
	n, err := ra.ReadAt(buf, 128)
	if err != nil || n != 32 || !bytes.Equal(buf, payload[128:160]) {
		t.Fatalf("ReadAt = (%d, %v), match=%v", n, err, bytes.Equal(buf, payload[128:160]))
	}
}

func TestBackendRegistry_SchemeRoutingAndProfiles(t *testing.T) {
	t.Parallel()

	tmpRoot := t.TempDir()
	localSub := filepath.Join(tmpRoot, "movies")
	if err := os.MkdirAll(localSub, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(localSub, "local.mkv"), []byte("local-bytes"), 0o644); err != nil {
		t.Fatalf("write local file: %v", err)
	}

	s3Srv, _ := newMockS3Server(t, "bucket1", map[string]mockS3Object{
		"shows/ep1.mkv": {data: []byte("s3-bytes"), modTime: time.Now().UTC(), etag: "s3e"},
	}, 100)
	davSrv := newMockWebDAVServer(t, "/dav", "u", "p", map[string]mockWebDAVNode{
		"clip.mp4": {data: []byte("dav-bytes"), modTime: time.Now().UTC(), etag: "dave"},
	})

	reg := NewBackendRegistry(RegistryConfig{
		MediaRoot: tmpRoot,
		S3Defaults: S3Config{
			Endpoint:        s3Srv.URL,
			Region:          "us-east-1",
			AccessKeyID:     "ak",
			SecretAccessKey: "sk",
			UsePathStyle:    true,
			HTTPClient:      s3Srv.Client(),
		},
		WebDAVDefaults: WebDAVConfig{
			Username:   "u",
			Password:   "p",
			HTTPClient: davSrv.Client(),
		},
	})
	defer reg.Close()

	// 1. Plain local path and file:// route to confined *POSIXBackend.
	localB, err := reg.BackendForURI("movies")
	if err != nil {
		t.Fatalf("BackendForURI(movies): %v", err)
	}
	if _, ok := localB.(*POSIXBackend); !ok {
		t.Fatalf("expected *POSIXBackend for local path, got %T", localB)
	}
	if BackendProfile(localB) != ProfileLocal {
		t.Fatalf("BackendProfile(local) = %q, want %q", BackendProfile(localB), ProfileLocal)
	}

	fileB, err := reg.BackendForURI("file://" + localSub)
	if err != nil {
		t.Fatalf("BackendForURI(file://): %v", err)
	}
	if fileB != localB {
		t.Fatalf("expected file:// and relative local path to share cached POSIXBackend")
	}

	// Local confinement still rejects escaping paths.
	if _, err := reg.BackendForURI("/etc"); !errors.Is(err, ErrOutsideRoot) {
		t.Fatalf("BackendForURI(/etc) err = %v, want ErrOutsideRoot", err)
	}

	// 2. s3:// routes to *S3Backend and caches instance.
	s3B, err := reg.BackendForURI("s3://bucket1/shows")
	if err != nil {
		t.Fatalf("BackendForURI(s3://): %v", err)
	}
	if _, ok := s3B.(*S3Backend); !ok {
		t.Fatalf("expected *S3Backend, got %T", s3B)
	}
	if BackendProfile(s3B) != ProfileRemoteObject {
		t.Fatalf("BackendProfile(s3) = %q, want %q", BackendProfile(s3B), ProfileRemoteObject)
	}
	s3B2, err := reg.BackendForURI("s3://bucket1/shows")
	if err != nil || s3B2 != s3B {
		t.Fatalf("expected cached *S3Backend on second lookup")
	}
	st, err := s3B.Stat(context.Background(), "ep1.mkv")
	if err != nil || st.Size != 8 {
		t.Fatalf("s3B.Stat(ep1.mkv) = (%+v, %v)", st, err)
	}

	// 3. webdav:// routes to *WebDAVBackend.
	davURI := strings.Replace(davSrv.URL, "http://", "webdav://", 1) + "/dav"
	davB, err := reg.BackendForURI(davURI)
	if err != nil {
		t.Fatalf("BackendForURI(webdav://): %v", err)
	}
	if _, ok := davB.(*WebDAVBackend); !ok {
		t.Fatalf("expected *WebDAVBackend, got %T", davB)
	}
	if BackendProfile(davB) != ProfileRemoteObject {
		t.Fatalf("BackendProfile(webdav) = %q, want %q", BackendProfile(davB), ProfileRemoteObject)
	}
	davSt, err := davB.Stat(context.Background(), "clip.mp4")
	if err != nil || davSt.Size != 9 {
		t.Fatalf("davB.Stat(clip.mp4) = (%+v, %v)", davSt, err)
	}

	// 4. Unsupported scheme rejected.
	if _, err := reg.BackendForURI("ftp://example.com/media"); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("BackendForURI(ftp://) err = %v, want ErrInvalidPath", err)
	}

	// 5. StorageProfile classification.
	for uri, want := range map[string]string{
		"/mnt/media":                   ProfileLocal,
		"movies/Dune: Part Two":        ProfileLocal,
		"file:///mnt/media":            ProfileLocal,
		"s3://bucket/prefix":           ProfileRemoteObject,
		"webdav://nas.local/media":     ProfileRemoteObject,
		"webdavs://nas.local/media":    ProfileRemoteObject,
	} {
		if got := StorageProfile(uri); got != want {
			t.Errorf("StorageProfile(%q) = %q, want %q", uri, got, want)
		}
	}
}

func TestBackendsReadDir(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Now().UTC()

	// 1. POSIXBackend (including symlink escape confinement).
	t.Run("POSIX", func(t *testing.T) {
		root := t.TempDir()
		outside := t.TempDir()
		if err := os.WriteFile(filepath.Join(outside, "secret.nfo"), []byte("nope"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, "Show", "Season 01"), 0o755); err != nil {
			t.Fatal(err)
		}
		for rel, body := range map[string]string{
			"root.txt":                       "root",
			"Show/tvshow.nfo":                "<tvshow/>",
			"Show/poster.jpg":                "jpg",
			"Show/Season 01/S01E01.mkv":      "video",
			"Show/Season 01/S01E01.nfo":      "<ep/>",
		} {
			if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(rel)), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		_ = os.Symlink(filepath.Join(outside, "secret.nfo"), filepath.Join(root, "Show", "escape.nfo"))

		b, err := NewPOSIXBackend(root)
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()

		gotShow, err := b.ReadDir(ctx, "Show")
		if err != nil {
			t.Fatalf("POSIX ReadDir(Show): %v", err)
		}
		var names []string
		for _, e := range gotShow {
			if e.IsDir {
				t.Fatalf("POSIX ReadDir returned dir entry: %+v", e)
			}
			names = append(names, e.RelPath)
		}
		want := []string{"Show/poster.jpg", "Show/tvshow.nfo"}
		if strings.Join(names, ",") != strings.Join(want, ",") {
			t.Fatalf("POSIX ReadDir(Show) = %v, want %v", names, want)
		}

		gotRoot, err := b.ReadDir(ctx, "")
		if err != nil || len(gotRoot) != 1 || gotRoot[0].RelPath != "root.txt" {
			t.Fatalf("POSIX ReadDir(root) = (%+v, %v)", gotRoot, err)
		}
		if _, err := b.ReadDir(ctx, "../outside"); !errors.Is(err, ErrInvalidPath) {
			t.Fatalf("POSIX ReadDir traversal err = %v, want ErrInvalidPath", err)
		}
		if _, err := b.ReadDir(ctx, "MissingDir"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("POSIX ReadDir missing err = %v, want ErrNotFound", err)
		}
	})

	// 2. MemoryBackend.
	t.Run("Memory", func(t *testing.T) {
		mem := NewMemoryBackend()
		_ = mem.Put("root.nfo", []byte("r"), now.UnixNano(), "")
		_ = mem.Put("Show/tvshow.nfo", []byte("t"), now.UnixNano(), "")
		_ = mem.Put("Show/poster.jpg", []byte("p"), now.UnixNano(), "")
		_ = mem.Put("Show/Season 01/S01E01.mkv", []byte("v"), now.UnixNano(), "")

		gotShow, err := mem.ReadDir(ctx, "Show")
		if err != nil {
			t.Fatalf("Memory ReadDir(Show): %v", err)
		}
		if len(gotShow) != 2 || gotShow[0].RelPath != "Show/poster.jpg" || gotShow[1].RelPath != "Show/tvshow.nfo" {
			t.Fatalf("Memory ReadDir(Show) = %+v", gotShow)
		}
		gotRoot, err := mem.ReadDir(ctx, ".")
		if err != nil || len(gotRoot) != 1 || gotRoot[0].RelPath != "root.nfo" {
			t.Fatalf("Memory ReadDir(.) = (%+v, %v)", gotRoot, err)
		}
		if _, err := mem.ReadDir(ctx, "NoSuch"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Memory ReadDir(NoSuch) err = %v, want ErrNotFound", err)
		}
	})

	// 3. S3Backend (delimiter-bounded "/" ListObjectsV2).
	t.Run("S3", func(t *testing.T) {
		srv, _ := newMockS3Server(t, "media-bkt", map[string]mockS3Object{
			"lib/root.nfo":                    {data: []byte("r"), modTime: now, etag: "e1"},
			"lib/Show/tvshow.nfo":             {data: []byte("t"), modTime: now, etag: "e2"},
			"lib/Show/poster.jpg":             {data: []byte("p"), modTime: now, etag: "e3"},
			"lib/Show/Season 01/S01E01.mkv":   {data: []byte("v"), modTime: now, etag: "e4"},
		}, 100)
		b, err := NewS3Backend(S3Config{
			Bucket:          "media-bkt",
			Prefix:          "lib",
			Endpoint:        srv.URL,
			Region:          "us-east-1",
			AccessKeyID:     "ak",
			SecretAccessKey: "sk",
			UsePathStyle:    true,
			HTTPClient:      srv.Client(),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()

		gotShow, err := b.ReadDir(ctx, "Show")
		if err != nil {
			t.Fatalf("S3 ReadDir(Show): %v", err)
		}
		if len(gotShow) != 2 || gotShow[0].RelPath != "Show/poster.jpg" || gotShow[1].RelPath != "Show/tvshow.nfo" {
			t.Fatalf("S3 ReadDir(Show) = %+v", gotShow)
		}
		gotRoot, err := b.ReadDir(ctx, "")
		if err != nil || len(gotRoot) != 1 || gotRoot[0].RelPath != "root.nfo" {
			t.Fatalf("S3 ReadDir(root) = (%+v, %v)", gotRoot, err)
		}
	})

	// 4. WebDAVBackend (PROPFIND Depth: 1).
	t.Run("WebDAV", func(t *testing.T) {
		davSrv := newMockWebDAVServer(t, "/dav", "u", "p", map[string]mockWebDAVNode{
			"Show":                    {isDir: true, modTime: now},
			"Show/tvshow.nfo":         {data: []byte("t"), modTime: now, etag: "e1"},
			"Show/poster.jpg":         {data: []byte("p"), modTime: now, etag: "e2"},
			"Show/Season 01":          {isDir: true, modTime: now},
			"Show/Season 01/S01E01.mkv": {data: []byte("v"), modTime: now, etag: "e3"},
		})
		b, err := NewWebDAVBackend(WebDAVConfig{
			BaseURL:    davSrv.URL + "/dav",
			Username:   "u",
			Password:   "p",
			HTTPClient: davSrv.Client(),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()

		gotShow, err := b.ReadDir(ctx, "Show")
		if err != nil {
			t.Fatalf("WebDAV ReadDir(Show): %v", err)
		}
		var files []string
		for _, e := range gotShow {
			if !e.IsDir {
				files = append(files, e.RelPath)
			}
		}
		want := []string{"Show/poster.jpg", "Show/tvshow.nfo"}
		if strings.Join(files, ",") != strings.Join(want, ",") {
			t.Fatalf("WebDAV ReadDir(Show) files = %v, want %v (all=%+v)", files, want, gotShow)
		}
	})
}

func TestWebDAVStatZeroContentLengthDirectoryAndProxyDisabled(t *testing.T) {
	ctx := context.Background()
	var propfindHits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodHead:
			// Simulate WebDAV servers returning 200 OK with Content-Length: 0 for directories and 0-byte files.
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusOK)
		case "PROPFIND":
			propfindHits++
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			if strings.HasSuffix(r.URL.Path, "/movies") {
				_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:"><D:response><D:href>/dav/movies/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`))
				return
			}
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:"><D:response><D:href>/dav/empty.txt</D:href><D:propstat><D:prop><D:resourcetype/><D:getcontentlength>0</D:getcontentlength></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`))
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	// 1. Default transport must set Proxy == nil so HTTP_PROXY env vars cannot bypass netguard.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	defaultBackend, err := NewWebDAVBackend(WebDAVConfig{
		BaseURL:      srv.URL + "/dav",
		NetguardOpts: &netguard.Options{AllowLoopback: true, AllowPrivate: true},
	})
	if err != nil {
		t.Fatalf("NewWebDAVBackend: %v", err)
	}
	defer defaultBackend.Close()
	if tr, ok := defaultBackend.httpClient.Transport.(*http.Transport); !ok || tr.Proxy != nil {
		t.Fatalf("WebDAV default transport Proxy must be nil, got %T (Proxy!=nil)", defaultBackend.httpClient.Transport)
	}

	// 2. HEAD 200 with Content-Length: 0 must fall through to PROPFIND Depth: 0.
	dirEntry, err := defaultBackend.Stat(ctx, "movies")
	if err != nil {
		t.Fatalf("Stat(movies): %v", err)
	}
	if !dirEntry.IsDir {
		t.Fatalf("Stat(movies) IsDir = false, want true (entry=%+v)", dirEntry)
	}
	emptyEntry, err := defaultBackend.Stat(ctx, "empty.txt")
	if err != nil {
		t.Fatalf("Stat(empty.txt): %v", err)
	}
	if emptyEntry.IsDir || emptyEntry.Size != 0 {
		t.Fatalf("Stat(empty.txt) = %+v, want non-dir Size=0", emptyEntry)
	}
	if propfindHits != 2 {
		t.Fatalf("PROPFIND Depth: 0 hits = %d, want 2", propfindHits)
	}
}
