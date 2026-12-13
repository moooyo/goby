package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/kernel/workerwire"
	"github.com/moooyo/goby/internal/mediaplane"
	mpcompute "github.com/moooyo/goby/internal/mediaplane/compute"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/cluster"
	"github.com/moooyo/goby/internal/platform/netguard"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

func TestResolveStorageDirConfinement(t *testing.T) {
	outsideDir := t.TempDir()
	mediaRoot := t.TempDir()
	moviesDir := filepath.Join(mediaRoot, "movies")
	if err := os.MkdirAll(moviesDir, 0o755); err != nil {
		t.Fatalf("mkdir movies: %v", err)
	}

	// Sibling directory sharing the same path prefix (e.g. /tmp/root vs /tmp/root2).
	siblingDir := mediaRoot + "2"
	if err := os.MkdirAll(siblingDir, 0o755); err != nil {
		t.Fatalf("mkdir sibling: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(siblingDir) })

	// Symlink inside mediaRoot pointing outside.
	escapeLink := filepath.Join(mediaRoot, "escape_link")
	if err := os.Symlink(outsideDir, escapeLink); err != nil {
		t.Fatalf("symlink escape_link: %v", err)
	}

	// Intra-root symlink inside mediaRoot pointing to movies.
	intraLink := filepath.Join(mediaRoot, "movies_alias")
	if err := os.Symlink(moviesDir, intraLink); err != nil {
		t.Fatalf("symlink movies_alias: %v", err)
	}

	mediaRootReal, err := filepath.EvalSymlinks(mediaRoot)
	if err != nil {
		t.Fatalf("EvalSymlinks(mediaRoot): %v", err)
	}
	moviesReal, err := filepath.EvalSymlinks(moviesDir)
	if err != nil {
		t.Fatalf("EvalSymlinks(moviesDir): %v", err)
	}

	validCases := []struct {
		name string
		uri  string
		want string
	}{
		{name: "empty defaults to mediaRoot", uri: "", want: mediaRootReal},
		{name: "relative subpath", uri: "movies", want: moviesReal},
		{name: "nested non-existent subpath", uri: "movies/4k", want: filepath.Join(moviesReal, "4k")},
		{name: "absolute path inside mediaRoot", uri: moviesDir, want: moviesReal},
		{name: "file URI inside mediaRoot", uri: "file://" + moviesDir, want: moviesReal},
		{name: "intra-root symlink", uri: "movies_alias", want: moviesReal},
	}
	for _, tc := range validCases {
		t.Run("accept/"+tc.name, func(t *testing.T) {
			got, err := storage.ResolveStorageDir(mediaRoot, tc.uri)
			if err != nil {
				t.Fatalf("resolveStorageDir(%q, %q) unexpected error: %v", mediaRoot, tc.uri, err)
			}
			if got != tc.want {
				t.Fatalf("resolveStorageDir(%q, %q) = %q, want %q", mediaRoot, tc.uri, got, tc.want)
			}
		})
	}

	rejectCases := []struct {
		name    string
		uri     string
		wantErr error
	}{
		{name: "absolute path outside mediaRoot", uri: outsideDir, wantErr: storage.ErrOutsideRoot},
		{name: "absolute /etc", uri: "/etc", wantErr: storage.ErrOutsideRoot},
		{name: "file URI outside mediaRoot", uri: "file://" + outsideDir, wantErr: storage.ErrOutsideRoot},
		{name: "relative traversal", uri: "../outside", wantErr: storage.ErrOutsideRoot},
		{name: "nested traversal", uri: "movies/../../outside", wantErr: storage.ErrOutsideRoot},
		{name: "sibling prefix collision", uri: siblingDir, wantErr: storage.ErrOutsideRoot},
		{name: "symlink escaping mediaRoot", uri: "escape_link", wantErr: storage.ErrOutsideRoot},
		{name: "non-existent child under escaping symlink", uri: "escape_link/nested/dir", wantErr: storage.ErrOutsideRoot},
		{name: "absolute path via escaping symlink", uri: filepath.Join(mediaRoot, "escape_link"), wantErr: storage.ErrOutsideRoot},
		{name: "non-local file URI host", uri: "file://evil.host/etc/passwd", wantErr: storage.ErrInvalidPath},
		{name: "NUL byte", uri: "movies\x00/etc", wantErr: storage.ErrInvalidPath},
	}
	for _, tc := range rejectCases {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			got, err := storage.ResolveStorageDir(mediaRoot, tc.uri)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("resolveStorageDir(%q, %q) = (%q, %v), want error %v", mediaRoot, tc.uri, got, err, tc.wantErr)
			}
		})
	}
}

func TestResolvePOSIXInputPathConfinement(t *testing.T) {
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.mkv")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}

	rootDir := t.TempDir()
	moviesDir := filepath.Join(rootDir, "movies")
	if err := os.MkdirAll(moviesDir, 0o755); err != nil {
		t.Fatalf("mkdir movies: %v", err)
	}
	legitFile := filepath.Join(moviesDir, "demo.mkv")
	if err := os.WriteFile(legitFile, []byte("media"), 0o644); err != nil {
		t.Fatalf("write legit file: %v", err)
	}

	if err := os.Symlink(filepath.Join("movies", "demo.mkv"), filepath.Join(rootDir, "intra.mkv")); err != nil {
		t.Fatalf("symlink intra: %v", err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(rootDir, "escape.mkv")); err != nil {
		t.Fatalf("symlink escape: %v", err)
	}
	if _, err := os.Stat("/etc/hosts"); err == nil {
		if err := os.Symlink("/etc/hosts", filepath.Join(rootDir, "hosts.mkv")); err != nil {
			t.Fatalf("symlink hosts: %v", err)
		}
	}

	posix, err := storage.NewPOSIXBackend(rootDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posix.Close() }()

	wantReal, err := filepath.EvalSymlinks(legitFile)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}

	if got, err := storage.ResolvePOSIXPath(posix, "movies/demo.mkv"); err != nil || got != wantReal {
		t.Fatalf("ResolvePOSIXPath(movies/demo.mkv) = (%q, %v), want (%q, nil)", got, err, wantReal)
	}
	if got, err := storage.ResolvePOSIXPath(posix, "intra.mkv"); err != nil || got != wantReal {
		t.Fatalf("ResolvePOSIXPath(intra.mkv) = (%q, %v), want (%q, nil)", got, err, wantReal)
	}
	if got, err := storage.ResolvePOSIXPath(posix, "escape.mkv"); !errors.Is(err, storage.ErrOutsideRoot) {
		t.Fatalf("ResolvePOSIXPath(escape.mkv) = (%q, %v), want ErrOutsideRoot", got, err)
	}
	if _, err := os.Stat("/etc/hosts"); err == nil {
		if got, err := storage.ResolvePOSIXPath(posix, "hosts.mkv"); !errors.Is(err, storage.ErrOutsideRoot) {
			t.Fatalf("ResolvePOSIXPath(hosts.mkv) = (%q, %v), want ErrOutsideRoot", got, err)
		}
	}

	// Non-POSIX backends return empty path with nil error so callers stream via OpenRange.
	mem := storage.NewMemoryBackend()
	defer func() { _ = mem.Close() }()
	if got, err := storage.ResolvePOSIXPath(mem, "movies/demo.mkv"); err != nil || got != "" {
		t.Fatalf("ResolvePOSIXPath(MemoryBackend) = (%q, %v), want (\"\", nil)", got, err)
	}

	// rustMediaProber must reject escaping symlinks before opening or sending fds to the helper.
	prober := media.NewRustMediaProber(nil, nil)
	if _, err := prober.Probe(context.Background(), posix, "escape.mkv"); !errors.Is(err, storage.ErrOutsideRoot) {
		t.Fatalf("Probe(escape.mkv) err = %v, want ErrOutsideRoot", err)
	}
}

func TestSeccompAMDProfileHardened(t *testing.T) {
	seccompPath := filepath.Join("..", "..", "deploy", "oci", "seccomp.amd.json")
	raw, err := os.ReadFile(seccompPath)
	if err != nil {
		t.Fatalf("read %s: %v", seccompPath, err)
	}

	var profile struct {
		DefaultAction string `json:"defaultAction"`
		Syscalls      []struct {
			Action string   `json:"action"`
			Names  []string `json:"names"`
		} `json:"syscalls"`
	}
	if err := json.Unmarshal(raw, &profile); err != nil {
		t.Fatalf("parse %s: %v", seccompPath, err)
	}
	if profile.DefaultAction == "" || len(profile.Syscalls) == 0 {
		t.Fatalf("unexpected empty seccomp profile: defaultAction=%q rules=%d", profile.DefaultAction, len(profile.Syscalls))
	}

	forbidden := map[string]bool{
		"ptrace":            true,
		"process_vm_readv":  true,
		"process_vm_writev": true,
	}
	for _, rule := range profile.Syscalls {
		if rule.Action != "SCMP_ACT_ALLOW" {
			continue
		}
		for _, name := range rule.Names {
			if forbidden[name] {
				t.Errorf("deploy/oci/seccomp.amd.json must not allow dangerous syscall %q", name)
			}
		}
	}
}

func TestMaterializeBurnSubtitleBoundedLRUEviction(t *testing.T) {
	ctx := context.Background()
	blobs := blob.NewMemoryStore()
	cacheDir := t.TempDir()

	curTime := time.Unix(1_730_000_000, 0).UTC()
	adapter := mpcompute.NewAdapter(mpcompute.AdapterConfig{
		Blobs:           blobs,
		BurnSubDir:      cacheDir,
		BurnSubMaxBytes: 500,
		BurnSubMaxFiles: 3,
		Now:             func() time.Time { return curTime },
	})

	putSub := func(idx int, size int) mediaplane.SubtitleMeta {
		payload := bytes.Repeat([]byte{byte('a' + idx)}, size)
		k, _, err := blobs.Put(ctx, bytes.NewReader(payload))
		if err != nil {
			t.Fatalf("blobs.Put[%d]: %v", idx, err)
		}
		return mediaplane.SubtitleMeta{Index: idx, Codec: "srt", BlobKey: k}
	}

	// Materialize 4 subtitles of 150 bytes each (total 600 > 500 byte cap, 4 > 3 file cap).
	subs := make([]mediaplane.SubtitleMeta, 4)
	paths := make([]string, 4)
	for i := 0; i < 4; i++ {
		subs[i] = putSub(i, 150)
		curTime = curTime.Add(time.Minute)
		p, err := adapter.MaterializeBurnSubtitle(ctx, subs, i)
		if err != nil {
			t.Fatalf("materialize[%d]: %v", i, err)
		}
		paths[i] = p
		// Touch sub[0] right after sub[1] so sub[1] becomes the LRU victim instead of sub[0].
		if i == 1 {
			curTime = curTime.Add(time.Minute)
			if _, err := adapter.MaterializeBurnSubtitle(ctx, subs, 0); err != nil {
				t.Fatalf("touch sub[0]: %v", err)
			}
		}
	}

	// Verify directory strictly obeys both maxFiles (<=3) and maxBytes (<=500).
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	var totalBytes int64
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			t.Fatalf("Info: %v", err)
		}
		totalBytes += info.Size()
	}
	if len(entries) > 3 {
		t.Fatalf("burn-sub cache file count = %d, want <= 3", len(entries))
	}
	if totalBytes > 500 {
		t.Fatalf("burn-sub cache total bytes = %d, want <= 500", totalBytes)
	}
	// sub[1] was the oldest untouched file and must have been evicted; sub[3] must remain.
	if _, err := os.Stat(paths[1]); !os.IsNotExist(err) {
		t.Fatalf("expected LRU victim sub[1] (%s) to be evicted", paths[1])
	}
	if _, err := os.Stat(paths[3]); err != nil {
		t.Fatalf("expected newest sub[3] (%s) to remain: %v", paths[3], err)
	}

	// Oversized single subtitle (> maxBytes) must be rejected without leaving tmp files.
	oversized := putSub(9, 600)
	if _, err := adapter.MaterializeBurnSubtitle(ctx, []mediaplane.SubtitleMeta{oversized}, 9); err == nil {
		t.Fatal("expected error for subtitle exceeding burnSubMaxBytes")
	}
	entriesAfter, _ := os.ReadDir(cacheDir)
	for _, e := range entriesAfter {
		if filepath.Ext(e.Name()) == ".tmp" {
			t.Fatalf("leaked temp file after oversized subtitle rejection: %s", e.Name())
		}
	}
}

func TestSecuritySSRFConfinementBoundaries(t *testing.T) {
	ctx := context.Background()

	// 1. Default compute router HTTP client blocks cloud IMDS and disables redirects.
	computeClient := mpcompute.NewDefaultHTTPClient()
	if _, err := computeClient.Get("http://169.254.169.254/latest/meta-data/"); !errors.Is(err, netguard.ErrBlockedAddress) {
		t.Fatalf("compute HTTP client Get(IMDS) = %v, want ErrBlockedAddress", err)
	}
	if _, err := computeClient.Get("http://[::ffff:169.254.169.254]/latest/meta-data/"); !errors.Is(err, netguard.ErrBlockedAddress) {
		t.Fatalf("compute HTTP client Get(IPv4-mapped IMDS) = %v, want ErrBlockedAddress", err)
	}

	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	}))
	defer redirSrv.Close()

	resp, err := computeClient.Get(redirSrv.URL)
	if err != nil {
		t.Fatalf("computeClient.Get(redirect): %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("expected compute HTTP client to refuse redirect (302), got %d", resp.StatusCode)
	}

	// 2. PeerStore refuses to dial IMDS even if an attacker injects 169.254.169.254 into ring.
	auth, err := workerwire.NewAuthenticator([]byte("0123456789abcdef0123456789abcdef-ssrf-test-secret"))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	imdsRing := cluster.NewRing(cluster.RingConfig{
		SelfURL:  "http://127.0.0.1:18096",
		PeerURLs: []string{"http://169.254.169.254"},
	})
	ps, err := segcache.NewPeerStore(nil, segcache.PeerConfig{
		Ring:    imdsRing,
		SelfURL: "http://127.0.0.1:18096",
		Auth:    auth,
		NodeID:  "ssrf-node",
	})
	if err != nil {
		t.Fatalf("NewPeerStore: %v", err)
	}
	// Find a key owned by 169.254.169.254 and confirm Get fails cleanly without reaching IMDS.
	for assetID := int64(1); assetID < 1000; assetID++ {
		k := segcache.SegmentKey{AssetID: assetID, MediaRevision: 1, ProfileHash: "p", Track: "video", Index: 0}
		if ps.OwnerURL(k) == "http://169.254.169.254" {
			if _, getErr := ps.Get(ctx, k); !errors.Is(getErr, segcache.ErrNotFound) {
				t.Fatalf("PeerStore.Get(IMDS owner) = %v, want ErrNotFound", getErr)
			}
			break
		}
	}

	// 3. Metadata external providers strictly block IMDS and private LAN IPs.
	if _, err := metadata.NewHTTPProvider(metadata.HTTPProviderConfig{
		Name:    "imds-provider",
		BaseURL: "http://169.254.169.254/latest/meta-data",
	}); !errors.Is(err, netguard.ErrBlockedAddress) {
		t.Fatalf("NewHTTPProvider(IMDS) = %v, want ErrBlockedAddress", err)
	}
	if _, err := metadata.NewTMDBScraper(metadata.TMDBConfig{
		APIKey:       "test-key",
		ImageBaseURL: "http://10.0.0.1/images",
	}); !errors.Is(err, netguard.ErrBlockedAddress) {
		t.Fatalf("NewTMDBScraper(private ImageBaseURL) = %v, want ErrBlockedAddress", err)
	}
}
