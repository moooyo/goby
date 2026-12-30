package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type recordedDAVReq struct {
	method string
	path   string
	depth  string
}

func newRecordingWebDAVServer(t *testing.T, basePath string, nodes map[string]mockWebDAVNode) (*httptest.Server, func() []recordedDAVReq, func()) {
	t.Helper()
	var (
		mu   sync.Mutex
		reqs []recordedDAVReq
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqs = append(reqs, recordedDAVReq{
			method: r.Method,
			path:   r.URL.Path,
			depth:  r.Header.Get("Depth"),
		})
		mu.Unlock()

		reqPath := strings.TrimRight(r.URL.Path, "/")
		rel := strings.TrimPrefix(strings.TrimPrefix(reqPath, basePath), "/")

		switch r.Method {
		case "PROPFIND":
			depth := r.Header.Get("Depth")
			if rel != "" {
				node, ok := nodes[rel]
				if !ok {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if depth == "0" || !node.isDir {
					writeDAVMultistatus(w, basePath, map[string]mockWebDAVNode{rel: node})
					return
				}
			}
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

		case http.MethodHead:
			node, ok := nodes[rel]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if !node.isDir {
				w.Header().Set("Content-Length", fmt.Sprintf("%d", len(node.data)))
			}
			w.WriteHeader(http.StatusOK)

		case http.MethodGet:
			node, ok := nodes[rel]
			if !ok || node.isDir {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if rng := r.Header.Get("Range"); rng != "" {
				var start, end int
				if _, err := fmt.Sscanf(rng, "bytes=%d-%d", &start, &end); err == nil {
					if start < 0 || start >= len(node.data) {
						w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
						return
					}
					if end >= len(node.data) {
						end = len(node.data) - 1
					}
					slice := node.data[start : end+1]
					w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(node.data)))
					w.Header().Set("Content-Length", fmt.Sprintf("%d", len(slice)))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write(slice)
					return
				}
			}
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(node.data)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(node.data)

		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(srv.Close)

	snapshot := func() []recordedDAVReq {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(reqs)
	}
	reset := func() {
		mu.Lock()
		reqs = nil
		mu.Unlock()
	}
	return srv, snapshot, reset
}

func TestWebDAVBackendPrefixedWalkSinglePropfindNoHeadOrDepth0(t *testing.T) {
	now := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	nodes := map[string]mockWebDAVNode{
		"Show":                        {isDir: true, modTime: now},
		"Show/tvshow.nfo":             {data: []byte("<tvshow/>"), modTime: now, etag: "e1"},
		"Show/Season 01":              {isDir: true, modTime: now},
		"Show/Season 01/S01E01.mkv":   {data: []byte("ep1"), modTime: now, etag: "e2"},
		"Show/Season 01/S01E01.nfo":   {data: []byte("<ep/>"), modTime: now, etag: "e3"},
		"Other":                       {isDir: true, modTime: now},
		"Other/ignored.mkv":           {data: []byte("other"), modTime: now, etag: "e4"},
	}
	srv, snapshot, reset := newRecordingWebDAVServer(t, "/dav", nodes)
	b, err := NewWebDAVBackend(WebDAVConfig{
		BaseURL:    srv.URL + "/dav",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewWebDAVBackend: %v", err)
	}
	defer func() { _ = b.Close() }()

	ctx := context.Background()

	// 1. Directory prefix walk: 0 HEAD, 0 Depth:0, exactly 1 PROPFIND Depth:1 for Show + 1 for Season 01.
	var gotDir []string
	if err := b.WalkStreamFiltered(ctx, "Show", WalkOptions{}, func(e FileEntry) error {
		gotDir = append(gotDir, e.RelPath)
		return nil
	}); err != nil {
		t.Fatalf("WalkStreamFiltered(Show): %v", err)
	}
	wantDir := []string{
		"Show/Season 01/S01E01.mkv",
		"Show/Season 01/S01E01.nfo",
		"Show/tvshow.nfo",
	}
	if !slices.Equal(gotDir, wantDir) {
		t.Fatalf("WalkStreamFiltered(Show) = %v, want %v", gotDir, wantDir)
	}
	reqs := snapshot()
	if len(reqs) != 2 {
		t.Fatalf("prefixed dir walk requests = %+v, want exactly 2 PROPFIND Depth:1 calls", reqs)
	}
	for _, r := range reqs {
		if r.method != "PROPFIND" || r.depth != "1" {
			t.Fatalf("unexpected non-Depth:1 request %+v", r)
		}
	}

	// 2. Single-file prefix walk: exactly 1 PROPFIND Depth:1, 0 HEAD, 0 Depth:0.
	reset()
	var gotFile []string
	if err := b.WalkStreamFiltered(ctx, "Show/Season 01/S01E01.mkv", WalkOptions{}, func(e FileEntry) error {
		gotFile = append(gotFile, e.RelPath)
		return nil
	}); err != nil {
		t.Fatalf("WalkStreamFiltered(single file): %v", err)
	}
	if !slices.Equal(gotFile, []string{"Show/Season 01/S01E01.mkv"}) {
		t.Fatalf("single file walk = %v", gotFile)
	}
	reqs = snapshot()
	if len(reqs) != 1 || reqs[0].method != "PROPFIND" || reqs[0].depth != "1" {
		t.Fatalf("single-file prefix walk requests = %+v, want 1 PROPFIND Depth:1", reqs)
	}
}

func TestWebDAVBackendDirFilterAndWalkDirsOrder(t *testing.T) {
	now := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	nodes := map[string]mockWebDAVNode{
		"Show":                        {isDir: true, modTime: now},
		"Show/tvshow.nfo":             {data: []byte("<tvshow/>"), modTime: now, etag: "e1"},
		"Show/notes.txt":              {data: []byte("skip"), modTime: now, etag: "e2"},
		"Show/Season 01":              {isDir: true, modTime: now},
		"Show/Season 01/S01E01.mkv":   {data: []byte("ep1"), modTime: now, etag: "e3"},
		"Show/Season 01/debug.log":    {data: []byte("log"), modTime: now, etag: "e4"},
		"Show/@eaDir":                 {isDir: true, modTime: now},
		"Show/@eaDir/thumb.mkv":       {data: []byte("t"), modTime: now, etag: "e5"},
		"EmptyParent":                 {isDir: true, modTime: now},
		"EmptyParent/Sub":             {isDir: true, modTime: now},
		"EmptyParent/Sub/movie.mkv":   {data: []byte("m"), modTime: now, etag: "e6"},
		"#recycle":                    {isDir: true, modTime: now},
		"#recycle/old.mkv":            {data: []byte("old"), modTime: now, etag: "e7"},
		"BDMV":                        {isDir: true, modTime: now},
		"BDMV/STREAM":                 {isDir: true, modTime: now},
		"BDMV/STREAM/00001.mkv":       {data: []byte("bd"), modTime: now, etag: "e8"},
	}
	srv, snapshot, reset := newRecordingWebDAVServer(t, "/dav", nodes)
	b, err := NewWebDAVBackend(WebDAVConfig{
		BaseURL:    srv.URL + "/dav",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewWebDAVBackend: %v", err)
	}
	defer func() { _ = b.Close() }()

	opts := WalkOptions{
		DirFilter: func(name string) bool {
			return name != "@eaDir" && name != "#recycle" && name != "BDMV"
		},
		NameFilter: func(name string) bool {
			return strings.HasSuffix(name, ".mkv") || strings.HasSuffix(name, ".nfo")
		},
	}

	ctx := context.Background()

	// 1. WalkDirs emits parent dirs before child subdirs, includes empty parent dirs
	//    with subdirs, and issues 0 PROPFINDs into pruned subdirs.
	var deliveredOrder []string
	gotByDir := make(map[string][]string)
	if err := b.WalkDirs(ctx, "", opts, func(dir string, entries []FileEntry) error {
		deliveredOrder = append(deliveredOrder, dir)
		for _, e := range entries {
			gotByDir[dir] = append(gotByDir[dir], e.RelPath)
		}
		return nil
	}); err != nil {
		t.Fatalf("WalkDirs: %v", err)
	}

	idxOf := func(dir string) int {
		for i, d := range deliveredOrder {
			if d == dir {
				return i
			}
		}
		return -1
	}
	if idxOf("Show") < 0 || idxOf("Show/Season 01") < 0 || idxOf("Show") >= idxOf("Show/Season 01") {
		t.Fatalf("expected Show before Show/Season 01, order = %v", deliveredOrder)
	}
	if idxOf("EmptyParent") < 0 || idxOf("EmptyParent/Sub") < 0 || idxOf("EmptyParent") >= idxOf("EmptyParent/Sub") {
		t.Fatalf("expected EmptyParent before EmptyParent/Sub, order = %v", deliveredOrder)
	}
	if !slices.Equal(gotByDir["Show"], []string{"Show/tvshow.nfo"}) {
		t.Fatalf("Show files = %v, want [Show/tvshow.nfo]", gotByDir["Show"])
	}
	if !slices.Equal(gotByDir["Show/Season 01"], []string{"Show/Season 01/S01E01.mkv"}) {
		t.Fatalf("Season 01 files = %v", gotByDir["Show/Season 01"])
	}
	if len(gotByDir["EmptyParent"]) != 0 {
		t.Fatalf("EmptyParent files = %v, want empty", gotByDir["EmptyParent"])
	}
	if !slices.Equal(gotByDir["EmptyParent/Sub"], []string{"EmptyParent/Sub/movie.mkv"}) {
		t.Fatalf("EmptyParent/Sub files = %v", gotByDir["EmptyParent/Sub"])
	}

	for _, r := range snapshot() {
		if r.method != "PROPFIND" || r.depth != "1" {
			t.Fatalf("unexpected request %+v", r)
		}
		if strings.Contains(r.path, "@eaDir") || strings.Contains(r.path, "#recycle") || strings.Contains(r.path, "BDMV") {
			t.Fatalf("DirFilter failed: issued PROPFIND into pruned path %q", r.path)
		}
	}

	// 2. WalkStreamFiltered also skips pruned dirs with 0 PROPFINDs into them.
	reset()
	var streamGot []string
	if err := b.WalkStreamFiltered(ctx, "", opts, func(e FileEntry) error {
		streamGot = append(streamGot, e.RelPath)
		return nil
	}); err != nil {
		t.Fatalf("WalkStreamFiltered: %v", err)
	}
	wantStream := []string{
		"EmptyParent/Sub/movie.mkv",
		"Show/Season 01/S01E01.mkv",
		"Show/tvshow.nfo",
	}
	if !slices.Equal(streamGot, wantStream) {
		t.Fatalf("WalkStreamFiltered = %v, want %v", streamGot, wantStream)
	}
	for _, r := range snapshot() {
		if strings.Contains(r.path, "@eaDir") || strings.Contains(r.path, "#recycle") || strings.Contains(r.path, "BDMV") {
			t.Fatalf("WalkStreamFiltered issued PROPFIND into pruned path %q", r.path)
		}
	}

	// 3. WalkDirs with single-file prefix uses 1 PROPFIND Depth:1 and delivers parent dir.
	reset()
	var singleDir string
	var singleEntries []FileEntry
	if err := b.WalkDirs(ctx, "Show/Season 01/S01E01.mkv", opts, func(dir string, entries []FileEntry) error {
		singleDir = dir
		singleEntries = append(singleEntries, entries...)
		return nil
	}); err != nil {
		t.Fatalf("WalkDirs(single file): %v", err)
	}
	if singleDir != "Show/Season 01" || len(singleEntries) != 1 || singleEntries[0].RelPath != "Show/Season 01/S01E01.mkv" {
		t.Fatalf("WalkDirs(single file) = (%q, %+v)", singleDir, singleEntries)
	}
	if reqs := snapshot(); len(reqs) != 1 || reqs[0].method != "PROPFIND" || reqs[0].depth != "1" {
		t.Fatalf("WalkDirs(single file) requests = %+v, want 1 PROPFIND Depth:1", reqs)
	}
}

func TestWebDAVBackendOpenReaderAtWithSizeSkipsHeadAndPropfind(t *testing.T) {
	payload := []byte("0123456789abcdefghijklmnopqrstuvwxyz")
	nodes := map[string]mockWebDAVNode{
		"films":          {isDir: true},
		"films/demo.mp4": {data: payload, etag: "dav-etag"},
	}
	srv, snapshot, _ := newRecordingWebDAVServer(t, "/dav", nodes)
	b, err := NewWebDAVBackend(WebDAVConfig{
		BaseURL:    srv.URL + "/dav",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewWebDAVBackend: %v", err)
	}
	defer func() { _ = b.Close() }()

	ctx := context.Background()

	// 1. Direct OpenReaderAtWithSize issues 0 HEAD / 0 PROPFIND calls.
	ra, err := b.OpenReaderAtWithSize(ctx, "films/demo.mp4", int64(len(payload)))
	if err != nil {
		t.Fatalf("OpenReaderAtWithSize: %v", err)
	}
	defer func() { _ = ra.Close() }()
	buf := make([]byte, 6)
	n, err := ra.ReadAt(buf, 10)
	if err != nil || n != 6 || string(buf) != "abcdef" {
		t.Fatalf("ReadAt = (%d, %q, %v), want (6, abcdef, nil)", n, string(buf), err)
	}

	// 2. OpenReaderAt with WithKnownSize context skips HEAD/PROPFIND too.
	ra2, sz, err := b.OpenReaderAt(WithKnownSize(ctx, int64(len(payload))), "films/demo.mp4")
	if err != nil || sz != int64(len(payload)) {
		t.Fatalf("OpenReaderAt(WithKnownSize) = (%d, %v)", sz, err)
	}
	defer func() { _ = ra2.Close() }()
	buf2 := make([]byte, 6)
	if _, err := ra2.ReadAt(buf2, 10); err != nil || string(buf2) != "abcdef" {
		t.Fatalf("ra2.ReadAt = (%q, %v)", string(buf2), err)
	}

	// 3. OpenReaderAtWithKnownSize helper dispatches to SizedReaderAtOpener.
	ra3, sz3, err := OpenReaderAtWithKnownSize(ctx, b, "films/demo.mp4", int64(len(payload)))
	if err != nil || sz3 != int64(len(payload)) {
		t.Fatalf("OpenReaderAtWithKnownSize = (%d, %v)", sz3, err)
	}
	_ = ra3.Close()

	// EOF read past known size issues 0 requests.
	if n, err := ra.ReadAt(buf, int64(len(payload))); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("ReadAt at EOF = (%d, %v), want (0, io.EOF)", n, err)
	}

	reqs := snapshot()
	if len(reqs) != 2 {
		t.Fatalf("requests = %+v, want exactly 2 GET requests", reqs)
	}
	for _, r := range reqs {
		if r.method != http.MethodGet {
			t.Fatalf("expected only GET requests (0 HEAD/PROPFIND), got %+v", r)
		}
	}

	// Validation checks.
	if _, err := b.OpenReaderAtWithSize(ctx, "../escape.mp4", 10); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("invalid path err = %v, want ErrInvalidPath", err)
	}
	if _, err := b.OpenReaderAtWithSize(ctx, "films/demo.mp4", -1); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("negative size err = %v, want ErrInvalidPath", err)
	}
	if _, err := b.OpenReaderAtWithSize(WithColdOriginDenied(ctx), "films/demo.mp4", 10); !errors.Is(err, ErrColdOriginDenied) {
		t.Fatalf("cold origin err = %v, want ErrColdOriginDenied", err)
	}
}
