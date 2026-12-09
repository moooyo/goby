package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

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
			got, err := resolveStorageDir(mediaRoot, tc.uri)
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
			got, err := resolveStorageDir(mediaRoot, tc.uri)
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

	if got, err := resolvePOSIXInputPath(posix, "movies/demo.mkv"); err != nil || got != wantReal {
		t.Fatalf("resolvePOSIXInputPath(movies/demo.mkv) = (%q, %v), want (%q, nil)", got, err, wantReal)
	}
	if got, err := resolvePOSIXInputPath(posix, "intra.mkv"); err != nil || got != wantReal {
		t.Fatalf("resolvePOSIXInputPath(intra.mkv) = (%q, %v), want (%q, nil)", got, err, wantReal)
	}
	if got, err := resolvePOSIXInputPath(posix, "escape.mkv"); !errors.Is(err, storage.ErrOutsideRoot) {
		t.Fatalf("resolvePOSIXInputPath(escape.mkv) = (%q, %v), want ErrOutsideRoot", got, err)
	}
	if _, err := os.Stat("/etc/hosts"); err == nil {
		if got, err := resolvePOSIXInputPath(posix, "hosts.mkv"); !errors.Is(err, storage.ErrOutsideRoot) {
			t.Fatalf("resolvePOSIXInputPath(hosts.mkv) = (%q, %v), want ErrOutsideRoot", got, err)
		}
	}

	// Non-POSIX backends return empty path with nil error so callers stream via OpenRange.
	mem := storage.NewMemoryBackend()
	defer func() { _ = mem.Close() }()
	if got, err := resolvePOSIXInputPath(mem, "movies/demo.mkv"); err != nil || got != "" {
		t.Fatalf("resolvePOSIXInputPath(MemoryBackend) = (%q, %v), want (\"\", nil)", got, err)
	}

	// ffprobeFallbackProber must reject escaping symlinks before invoking ffprobe.
	prober := &ffprobeFallbackProber{FFprobeBin: "/nonexistent/ffprobe"}
	if _, err := prober.ProbeFallback(context.Background(), posix, "escape.mkv"); !errors.Is(err, storage.ErrOutsideRoot) {
		t.Fatalf("ProbeFallback(escape.mkv) err = %v, want ErrOutsideRoot", err)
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
