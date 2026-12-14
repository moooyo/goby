package archlint_test

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

const modulePath = "github.com/moooyo/goby"

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not locate repository root containing go.mod")
		}
		dir = parent
	}
}

func walkProductionGoFiles(t *testing.T, root string, fn func(relPath string, fset *token.FileSet, file *ast.File)) {
	t.Helper()
	for _, top := range []string{"cmd", "internal"} {
		base := filepath.Join(root, top)
		if _, err := os.Stat(base); err != nil {
			continue
		}
		err := filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "testdata" || d.Name() == "vendor" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			fset := token.NewFileSet()
			parsed, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				t.Errorf("parse %s: %v", path, err)
				return nil
			}
			rel, _ := filepath.Rel(root, path)
			fn(filepath.ToSlash(rel), fset, parsed)
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", base, err)
		}
	}
}

// TestPackageIsolationBoundaries enforces clean-room package layering rules
// so lower layers (kernel, platform, core, mediaplane, api) never import
// higher transport or compat adapter layers.
func TestPackageIsolationBoundaries(t *testing.T) {
	root := repoRoot(t)

	forbiddenByPrefix := []struct {
		pkgPrefix string
		forbidden []string
	}{
		{
			// Kernel packages are pure stdlib/domain primitives with zero higher-layer dependencies.
			pkgPrefix: "internal/kernel",
			forbidden: []string{
				modulePath + "/internal/platform",
				modulePath + "/internal/core",
				modulePath + "/internal/mediaplane",
				modulePath + "/internal/api",
				modulePath + "/internal/compat",
			},
		},
		{
			// Platform substrates must remain independent of core domain logic, HTTP edges, and compat adapters.
			pkgPrefix: "internal/platform",
			forbidden: []string{
				modulePath + "/internal/core",
				modulePath + "/internal/mediaplane",
				modulePath + "/internal/api",
				modulePath + "/internal/compat",
			},
		},
		{
			// Core domain packages must never depend on HTTP edge handlers, mediaplane delivery, or compat adapters.
			pkgPrefix: "internal/core",
			forbidden: []string{
				modulePath + "/internal/mediaplane",
				modulePath + "/internal/api",
				modulePath + "/internal/compat",
			},
		},
		{
			// MediaPlane delivery must remain protocol-neutral and never depend on HTTP API edges or compat adapters.
			pkgPrefix: "internal/mediaplane",
			forbidden: []string{
				modulePath + "/internal/api",
				modulePath + "/internal/compat",
			},
		},
		{
			// Native API and router packages must never import concrete compat adapters directly.
			pkgPrefix: "internal/api",
			forbidden: []string{
				modulePath + "/internal/compat",
			},
		},
	}

	walkProductionGoFiles(t, root, func(relPath string, fset *token.FileSet, file *ast.File) {
		pkgDir := filepath.ToSlash(filepath.Dir(relPath))
		for _, imp := range file.Imports {
			impPath := strings.Trim(imp.Path.Value, `"`)
			for _, rule := range forbiddenByPrefix {
				if pkgDir != rule.pkgPrefix && !strings.HasPrefix(pkgDir, rule.pkgPrefix+"/") {
					continue
				}
				for _, forbidden := range rule.forbidden {
					if impPath == forbidden || strings.HasPrefix(impPath, forbidden+"/") {
						pos := fset.Position(imp.Pos())
						t.Errorf("%s:%d: package %s must not import %s", relPath, pos.Line, pkgDir, impPath)
					}
				}
			}
		}
	})
}

// TestCompatAdapterOneWayBoundary enforces Route B strict one-way outer-edge
// isolation for internal/compat/... adapters:
//   - Only explicitly allowlisted internal Service / MediaPlane / Kernel / Bus /
//     WSHub contracts may be imported (no direct DB, PG repository, storage,
//     blob store, segcache, search, ingest, jobs, compute, metadata, or admin API access).
//   - Direct SQL/pgx driver imports and concrete PGRepository references are forbidden.
func TestCompatAdapterOneWayBoundary(t *testing.T) {
	root := repoRoot(t)

	allowedInternal := map[string]bool{
		modulePath + "/internal/compat":           true,
		modulePath + "/internal/core/catalog":     true,
		modulePath + "/internal/core/collections": true,
		modulePath + "/internal/core/identity":    true,
		modulePath + "/internal/core/playback":    true,
		modulePath + "/internal/core/playstate":   true,
		modulePath + "/internal/mediaplane":       true,
		modulePath + "/internal/kernel/idcodec":   true,
		modulePath + "/internal/kernel/subtitle":  true,
		modulePath + "/internal/kernel/ticket":    true,
		modulePath + "/internal/platform/bus":     true,
		modulePath + "/internal/platform/wshub":   true,
	}

	walkProductionGoFiles(t, root, func(relPath string, fset *token.FileSet, file *ast.File) {
		if !strings.HasPrefix(relPath, "internal/compat/") {
			return
		}
		for _, imp := range file.Imports {
			impPath := strings.Trim(imp.Path.Value, `"`)
			if impPath == "database/sql" || strings.HasPrefix(impPath, "github.com/jackc/pgx") {
				pos := fset.Position(imp.Pos())
				t.Errorf("%s:%d: compat adapter must not import database driver %s directly", relPath, pos.Line, impPath)
			}
			if strings.HasPrefix(impPath, modulePath+"/internal/") && !allowedInternal[impPath] {
				pos := fset.Position(imp.Pos())
				t.Errorf("%s:%d: compat adapter import %s is outside Route B one-way allowlist", relPath, pos.Line, impPath)
			}
		}
		ast.Inspect(file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			name := sel.Sel.Name
			if strings.Contains(name, "PGRepository") || strings.HasPrefix(name, "NewPGRepository") {
				pos := fset.Position(sel.Pos())
				t.Errorf("%s:%d: compat adapter must consume Service contracts, not concrete %s", relPath, pos.Line, name)
			}
			return true
		})
	})
}

// TestNoShellExecInProductionCode enforces direct argv execution via
// exec.CommandContext (never uncancelled exec.Command or shell-wrapped sh/bash).
func TestNoShellExecInProductionCode(t *testing.T) {
	root := repoRoot(t)
	forbiddenShells := map[string]bool{
		"sh": true, "/bin/sh": true, "/usr/bin/sh": true,
		"bash": true, "/bin/bash": true, "/usr/bin/bash": true,
		"cmd": true, "cmd.exe": true, "powershell": true, "pwsh": true,
	}

	walkProductionGoFiles(t, root, func(relPath string, fset *token.FileSet, file *ast.File) {
		execAliases := map[string]bool{}
		for _, imp := range file.Imports {
			if strings.Trim(imp.Path.Value, `"`) == "os/exec" {
				if imp.Name != nil {
					execAliases[imp.Name.Name] = true
				} else {
					execAliases["exec"] = true
				}
			}
		}
		if len(execAliases) == 0 {
			return
		}

		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			ident, ok := sel.X.(*ast.Ident)
			if !ok || !execAliases[ident.Name] {
				return true
			}
			pos := fset.Position(call.Pos())
			switch sel.Sel.Name {
			case "Command":
				t.Errorf("%s:%d: use exec.CommandContext instead of exec.Command so subprocesses obey cancellation", relPath, pos.Line)
			case "CommandContext":
				if len(call.Args) >= 2 {
					if lit, ok := call.Args[1].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						name, err := strconv.Unquote(lit.Value)
						if err == nil && forbiddenShells[strings.ToLower(name)] {
							t.Errorf("%s:%d: forbidden shell invocation %q in exec.CommandContext; pass executable and argv directly", relPath, pos.Line, name)
						}
					}
				}
			}
			return true
		})
	})
}

// TestDependencyPolicy enforces standard net/http routing on the backend and
// native/static CSS with exact-pinned versions (no MUI/Emotion/floating ranges)
// in both web/admin and web/player.
func TestDependencyPolicy(t *testing.T) {
	root := repoRoot(t)

	goModBytes, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	goMod := string(goModBytes)
	forbiddenGoDeps := []string{
		"github.com/gin-gonic/gin",
		"github.com/labstack/echo",
		"github.com/gofiber/fiber",
		"github.com/go-chi/chi",
		"github.com/gorilla/mux",
	}
	for _, dep := range forbiddenGoDeps {
		if strings.Contains(goMod, dep) {
			t.Errorf("go.mod must not depend on HTTP framework %q; use stdlib net/http", dep)
		}
	}

	for _, relPkg := range []string{"web/admin/package.json", "web/player/package.json"} {
		pkgBytes, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(relPkg)))
		if err != nil {
			t.Fatalf("read %s: %v", relPkg, err)
		}
		var pkg struct {
			Dependencies    map[string]string `json:"dependencies"`
			DevDependencies map[string]string `json:"devDependencies"`
		}
		if err := json.Unmarshal(pkgBytes, &pkg); err != nil {
			t.Fatalf("parse %s: %v", relPkg, err)
		}
		checkDeps := func(section string, deps map[string]string) {
			for name, ver := range deps {
				if strings.HasPrefix(name, "@mui/") || strings.HasPrefix(name, "@emotion/") || name == "styled-components" {
					t.Errorf("%s %s must not depend on %q (no MUI/Emotion/CSS-in-JS runtime styles)", relPkg, section, name)
				}
				v := strings.TrimSpace(ver)
				if v == "" || strings.HasPrefix(v, "^") || strings.HasPrefix(v, "~") || v == "*" || strings.EqualFold(v, "latest") {
					t.Errorf("%s %s[%q] = %q must be an exact pinned version", relPkg, section, name, ver)
				}
			}
		}
		checkDeps("dependencies", pkg.Dependencies)
		checkDeps("devDependencies", pkg.DevDependencies)
	}
}

// TestNoCLIFfmpegInProductionCode guarantees that production Go code never
// invokes CLI ffmpeg or ffprobe binaries via os/exec; all native media probing,
// transcoding, subtitle extraction, trickplay BIF, and imaging run through the
// isolated resident Rust goby-gpu-helper engine (RFC v2.0 Step 3).
func TestNoCLIFfmpegInProductionCode(t *testing.T) {
	root := repoRoot(t)
	allowedExecFiles := map[string]bool{
		"internal/kernel/gpupool/pool.go":    true,
		"internal/kernel/gpupool/hwprobe.go": true,
		"internal/kernel/gpupool/warmup.go":  true,
		"internal/platform/search/client.go": true, // resident Rust goby-search (Tantivy) subprocess
	}
	for _, top := range []string{"cmd", "internal"} {
		base := filepath.Join(root, top)
		_ = filepath.WalkDir(base, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
				return nil
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			if allowedExecFiles[rel] {
				return nil
			}
			fset := token.NewFileSet()
			file, perr := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
			if perr != nil {
				t.Errorf("parse %s: %v", rel, perr)
				return nil
			}
			for _, imp := range file.Imports {
				if strings.Trim(imp.Path.Value, `"`) == "os/exec" {
					// LookPath-only helper discovery is allowed in main/node_warm_pool;
					// any exec.Command* call outside internal/kernel/gpupool is forbidden.
					data, rerr := os.ReadFile(path)
					if rerr != nil {
						t.Errorf("read %s: %v", rel, rerr)
						return nil
					}
					if strings.Contains(string(data), "exec.Command") {
						t.Errorf("%s invokes exec.Command in production code; only internal/kernel/gpupool may spawn goby-gpu-helper", rel)
					}
				}
			}
			return nil
		})
	}
}

// TestNoGoMediaIndexBuilderInProductionCode enforces that production Go code
// never imports the test-only Go index fixture package
// (internal/kernel/cmaf/cmaftest) or invokes its serializer entry points, and
// permanently locks retirement of the duplicate pure-Go MP4/MKV container
// parsers (cmaftest must contain zero mp4.go/mkv.go parser files and <= 1,200
// non-test LOC). Production goby.idx.v2 index building runs exclusively in
// Rust crates/goby-index via goby-cpu-helper (kind="build_index").
func TestNoGoMediaIndexBuilderInProductionCode(t *testing.T) {
	root := repoRoot(t)
	forbiddenImport := modulePath + "/internal/kernel/cmaf/cmaftest"
	forbiddenCalls := []string{
		"IndexMultiAudio(",
		"MarshalMultiAudioIndex(",
		"BuildIndexBlob(",
		"BuildRegisteredIndexBlob(",
	}
	const maxCMAFTestNonTestLOC = 1200
	cmaftestLOC := 0
	for _, top := range []string{"cmd", "internal"} {
		base := filepath.Join(root, top)
		_ = filepath.WalkDir(base, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
				return nil
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			if strings.HasPrefix(rel, "internal/kernel/cmaf/cmaftest/") {
				baseName := filepath.Base(rel)
				if baseName == "mp4.go" || baseName == "mkv.go" {
					t.Errorf("forbidden duplicate Go container parser %s; container parsing belongs exclusively in Rust crates/goby-index", rel)
				}
				data, rerr := os.ReadFile(path)
				if rerr != nil {
					t.Errorf("read %s: %v", rel, rerr)
					return nil
				}
				cmaftestLOC += strings.Count(string(data), "\n")
				return nil
			}
			fset := token.NewFileSet()
			file, perr := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
			if perr != nil {
				t.Errorf("parse %s: %v", rel, perr)
				return nil
			}
			for _, imp := range file.Imports {
				impPath := strings.Trim(imp.Path.Value, `"`)
				if impPath == forbiddenImport || strings.HasPrefix(impPath, forbiddenImport+"/") {
					t.Errorf("%s imports test-only %s in production code; production goby.idx.v2 index building must run in Rust goby-cpu-helper", rel, impPath)
				}
			}
			data, rerr := os.ReadFile(path)
			if rerr != nil {
				t.Errorf("read %s: %v", rel, rerr)
				return nil
			}
			src := string(data)
			for _, tok := range forbiddenCalls {
				if strings.Contains(src, tok) {
					t.Errorf("%s calls %s in production code; production goby.idx.v2 index building must run in Rust goby-cpu-helper", rel, tok)
				}
			}
			return nil
		})
	}
	if cmaftestLOC > maxCMAFTestNonTestLOC {
		t.Errorf("internal/kernel/cmaf/cmaftest non-test LOC = %d, exceeds cap %d; do not reintroduce Go container parsers", cmaftestLOC, maxCMAFTestNonTestLOC)
	}
}

// TestNoNASPathsInTestsOrScripts enforces the repository-side prohibition against
// referencing NAS mounts or CIFS/NFS/SMB paths and destructive shared-cache
// cleanup commands in tests and verification scripts.
func TestNoNASPathsInTestsOrScripts(t *testing.T) {
	root := repoRoot(t)
	forbidden := []string{
		"/srv/" + "goby/nas",
		"mount " + "-t cifs",
		"mount " + "-t nfs",
		"mount " + "-t smb",
		"cifs" + "://",
		"smb" + "://",
		"nfs" + "://",
		"go clean " + "-modcache",
		"docker system " + "prune",
	}

	checkFile := func(path string) {
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if rel == "internal/archlint/archlint_test.go" {
			return
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Errorf("read %s: %v", rel, err)
			return
		}
		lower := strings.ToLower(string(data))
		for _, pat := range forbidden {
			if strings.Contains(lower, pat) {
				t.Errorf("%s contains forbidden NAS mount reference %q", rel, pat)
			}
		}
	}

	for _, top := range []string{"cmd", "internal", "tests", "scripts", "web/admin/e2e", "web/player/e2e"} {
		base := filepath.Join(root, filepath.FromSlash(top))
		if _, err := os.Stat(base); err != nil {
			continue
		}
		_ = filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "testdata" || d.Name() == "vendor" || d.Name() == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			if top == "cmd" || top == "internal" {
				if strings.HasSuffix(path, "_test.go") {
					checkFile(path)
				}
				return nil
			}
			ext := strings.ToLower(filepath.Ext(path))
			if ext == ".go" || ext == ".sh" || ext == ".py" || ext == ".mjs" || ext == ".js" || ext == ".ts" || ext == ".tsx" {
				checkFile(path)
			}
			return nil
		})
	}
}

// TestMigrationManifestAndNaming enforces consecutive 4-digit SQL migration
// versions and conservative ASCII identifiers.
func TestMigrationManifestAndNaming(t *testing.T) {
	root := repoRoot(t)
	migDir := filepath.Join(root, "internal", "platform", "pg", "migrations")
	entries, err := os.ReadDir(migDir)
	if err != nil {
		t.Fatalf("readdir %s: %v", migDir, err)
	}

	pattern := regexp.MustCompile(`^([0-9]{4})_[a-z][a-z0-9_]*\.sql$`)
	seen := map[int]string{}
	maxVer := 0
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		name := entry.Name()
		if len(name) > 128 {
			t.Errorf("migration %s exceeds 128-byte filename limit", name)
		}
		m := pattern.FindStringSubmatch(name)
		if m == nil {
			t.Errorf("migration %s does not match NNNN_[a-z][a-z0-9_]*.sql", name)
			continue
		}
		ver, _ := strconv.Atoi(m[1])
		if ver < 1 {
			t.Errorf("migration %s must have version >= 1", name)
			continue
		}
		if prev, dup := seen[ver]; dup {
			t.Errorf("duplicate migration version %04d: %s and %s", ver, prev, name)
		}
		seen[ver] = name
		if ver > maxVer {
			maxVer = ver
		}
	}
	if maxVer == 0 {
		t.Fatal("no SQL migrations found in internal/platform/pg/migrations")
	}
	for v := 1; v <= maxVer; v++ {
		if _, ok := seen[v]; !ok {
			t.Errorf("missing migration version %04d (versions must be consecutive 1..%04d)", v, maxVer)
		}
	}
}

// TestNoSecretsInAdminBrowserStorage enforces that web/admin never persists
// credentials, tokens, API keys, or CSRF secrets in localStorage/sessionStorage.
func TestNoSecretsInAdminBrowserStorage(t *testing.T) {
	root := repoRoot(t)
	srcDir := filepath.Join(root, "web", "admin", "src")
	if _, err := os.Stat(srcDir); err != nil {
		t.Skip("web/admin/src not present")
	}
	setItemRe := regexp.MustCompile(`(?:localStorage|sessionStorage)\.setItem\s*\(([^,]+)`)
	secretKeyRe := regexp.MustCompile(`(?i)(token|password|passwd|secret|apikey|api_key|csrf|credential|auth)`)

	err := filepath.WalkDir(srcDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !strings.HasSuffix(path, ".ts") && !strings.HasSuffix(path, ".tsx") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		for _, m := range setItemRe.FindAllStringSubmatch(string(data), -1) {
			keyExpr := strings.TrimSpace(m[1])
			if secretKeyRe.MatchString(keyExpr) {
				t.Errorf("%s writes secret-like key %s to browser storage", filepath.ToSlash(rel), keyExpr)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk web/admin/src: %v", err)
	}
}

// TestReleaseArtifactReferencesExist ensures core clean-room build, OCI,
// frontend, and documentation artifacts stay intact.
func TestReleaseArtifactReferencesExist(t *testing.T) {
	root := repoRoot(t)
	required := []string{
		".github/workflows/ci.yml",
		"THIRD_PARTY_NOTICES.md",
		"README.md",
		"deploy/oci/Dockerfile",
		"deploy/oci/Dockerfile.worker",
		"deploy/oci/README.md",
		"deploy/oci/compose.homogeneous-ha.yaml",
		"deploy/oci/compose.single-node.yaml",
		"deploy/oci/compose.single-node-gpu.override.yaml",
		"deploy/oci/seccomp.amd.json",
		"docs/architecture/clean-room-architecture-rfc.md",
		"docs/api/v1-openapi.yaml",
		"docs/api/admin-v1-openapi.yaml",
		"scripts/verify-arch.sh",
		"web/player/Dockerfile",
		"web/player/nginx.conf",
		"web/admin/Dockerfile",
		"web/admin/nginx.conf",
	}
	for _, rel := range required {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
			t.Errorf("required release/build artifact missing: %s (%v)", rel, err)
		}
	}
}

// TestPlayerIsolationAndSafety enforces that the consumer player stays
// decoupled from /admin/v1, web/admin, external CDNs, and unsafe DOM/eval
// sinks, and confines any Go UI embedding strictly to internal/webui/.
func TestPlayerIsolationAndSafety(t *testing.T) {
	root := repoRoot(t)
	playerSrc := filepath.Join(root, "web", "player", "src")
	if _, err := os.Stat(playerSrc); err != nil {
		t.Fatalf("web/player/src missing: %v", err)
	}

	forbiddenCDNs := []string{
		"fonts.googleapis.com",
		"fonts.gstatic.com",
		"unpkg.com",
		"cdn.jsdelivr.net",
		"cdnjs.cloudflare.com",
	}
	unsafeJSRe := regexp.MustCompile(`dangerouslySetInnerHTML|\beval\s*\(|new\s+Function\s*\(`)
	adminImportRe := regexp.MustCompile(`(?:\.\./admin/|web/admin/)`)

	checkAssetFile := func(path string, checkCode bool) {
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Errorf("read %s: %v", rel, err)
			return
		}
		text := string(data)
		lower := strings.ToLower(text)
		for _, cdn := range forbiddenCDNs {
			if strings.Contains(lower, cdn) {
				t.Errorf("%s references external CDN %q; bundle assets locally", rel, cdn)
			}
		}
		if !checkCode {
			return
		}
		if strings.Contains(text, "/admin/v1") {
			t.Errorf("%s references /admin/v1; consumer player must use /api/v1 and /media/v1 only", rel)
		}
		if !strings.HasSuffix(rel, ".test.ts") && !strings.HasSuffix(rel, ".test.tsx") && strings.Contains(lower, "/emby/") {
			t.Errorf("%s references /emby/; consumer player must be 100%% protocol-neutral (/api/v1 + /media/v1)", rel)
		}
		if adminImportRe.MatchString(text) {
			t.Errorf("%s imports from web/admin; keep player and admin frontends decoupled", rel)
		}
		if m := unsafeJSRe.FindString(text); m != "" {
			t.Errorf("%s uses forbidden unsafe pattern %q", rel, m)
		}
	}

	checkAssetFile(filepath.Join(root, "web", "player", "index.html"), false)

	err := filepath.WalkDir(playerSrc, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		ext := strings.ToLower(filepath.Ext(path))
		switch ext {
		case ".ts", ".tsx", ".js", ".mjs":
			checkAssetFile(path, true)
		case ".css", ".html":
			checkAssetFile(path, false)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk web/player/src: %v", err)
	}

	// Verify production Go files only embed frontend assets inside internal/webui/
	// (RFC v3.0 Pillar 5: single-binary UI embedding isolated from core/api/cmd).
	embedFrontendRe := regexp.MustCompile(`(?m)^//go:embed\b.*(?:player|admin|dist)`)
	for _, top := range []string{"cmd", "internal", "web"} {
		base := filepath.Join(root, top)
		if _, err := os.Stat(base); err != nil {
			continue
		}
		_ = filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "node_modules" || d.Name() == "dist" || d.Name() == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, _ := filepath.Rel(root, path)
			relSlash := filepath.ToSlash(rel)
			if strings.HasPrefix(relSlash, "internal/webui/") {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if embedFrontendRe.Match(data) {
				t.Errorf("%s embeds frontend assets in Go; UI embedding is permitted exclusively inside internal/webui/", relSlash)
			}
			return nil
		})
	}
}

// TestPlayerNginxProxyContract enforces streaming, WebSocket, range, cache,
// and query-string token redaction invariants in web/player/nginx.conf.
func TestPlayerNginxProxyContract(t *testing.T) {
	root := repoRoot(t)
	confPath := filepath.Join(root, "web", "player", "nginx.conf")
	data, err := os.ReadFile(confPath)
	if err != nil {
		t.Fatalf("read web/player/nginx.conf: %v", err)
	}
	text := string(data)

	requiredDirectives := []string{
		"server_tokens off;",
		"map $http_x_forwarded_proto $goby_forwarded_proto",
		"proxy_set_header X-Forwarded-Proto $goby_forwarded_proto;",
		"proxy_buffering off;",
		"proxy_request_buffering off;",
		"proxy_cache off;",
		"proxy_set_header Upgrade $http_upgrade;",
		"proxy_set_header Connection $connection_upgrade;",
		"proxy_set_header Range $http_range;",
		"proxy_set_header If-Range $http_if_range;",
		"api/v1(?:/|$)",
		"media/v1(?:/|$)",
	}
	for _, dir := range requiredDirectives {
		if !strings.Contains(text, dir) {
			t.Errorf("web/player/nginx.conf missing required directive %q", dir)
		}
	}
	if strings.Contains(text, "proxy_set_header X-Forwarded-Proto $scheme;") {
		t.Error("web/player/nginx.conf must preserve upstream X-Forwarded-Proto via $goby_forwarded_proto instead of hardcoding $scheme")
	}

	// Ensure access logs redact query strings (bearer tokens in media URLs).
	foundLogFormat := false
	rawRequestVarRe := regexp.MustCompile(`\$(?:request\b|request_uri\b|args\b|query_string\b)`)
	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "log_format ") {
			continue
		}
		foundLogFormat = true
		if !strings.Contains(line, "$uri") {
			t.Errorf("web/player/nginx.conf log_format should log redacted $uri: %s", line)
		}
		if m := rawRequestVarRe.FindString(line); m != "" {
			t.Errorf("web/player/nginx.conf log_format must not log %s (leaks query-string bearer tokens): %s", m, line)
		}
	}
	if !foundLogFormat {
		t.Error("web/player/nginx.conf missing explicit redacted log_format directive")
	}
}

// TestAdminNginxAndCaddyProxyContracts enforces WebSocket /api/v1/events routing,
// upstream X-Forwarded-Proto preservation, and bare Emby path coverage across
// web/admin/nginx.conf, web/player/nginx.conf, and deploy/oci/Caddyfile.example.
func TestAdminNginxAndCaddyProxyContracts(t *testing.T) {
	root := repoRoot(t)

	t.Run("web/admin/nginx.conf", func(t *testing.T) {
		data, err := os.ReadFile(filepath.Join(root, "web", "admin", "nginx.conf"))
		if err != nil {
			t.Fatalf("read web/admin/nginx.conf: %v", err)
		}
		text := string(data)
		required := []string{
			"map $http_x_forwarded_proto $goby_forwarded_proto",
			"proxy_set_header X-Forwarded-Proto $goby_forwarded_proto;",
			"/api/v1/events",
			"proxy_set_header Upgrade $http_upgrade;",
			`proxy_set_header Connection "upgrade";`,
			"proxy_buffering off;",
			"proxy_read_timeout 3600s;",
			"proxy_send_timeout 3600s;",
		}
		for _, dir := range required {
			if !strings.Contains(text, dir) {
				t.Errorf("web/admin/nginx.conf missing required directive %q", dir)
			}
		}
		if strings.Contains(text, "proxy_set_header X-Forwarded-Proto $scheme;") {
			t.Error("web/admin/nginx.conf must preserve upstream X-Forwarded-Proto via $goby_forwarded_proto instead of hardcoding $scheme")
		}
	})

	t.Run("web/player/nginx.conf X-Forwarded-Proto preservation", func(t *testing.T) {
		data, err := os.ReadFile(filepath.Join(root, "web", "player", "nginx.conf"))
		if err != nil {
			t.Fatalf("read web/player/nginx.conf: %v", err)
		}
		text := string(data)
		if !strings.Contains(text, "map $http_x_forwarded_proto $goby_forwarded_proto") {
			t.Error("web/player/nginx.conf missing map $http_x_forwarded_proto $goby_forwarded_proto")
		}
		if !strings.Contains(text, "proxy_set_header X-Forwarded-Proto $goby_forwarded_proto;") {
			t.Error("web/player/nginx.conf missing proxy_set_header X-Forwarded-Proto $goby_forwarded_proto;")
		}
		if strings.Contains(text, "proxy_set_header X-Forwarded-Proto $scheme;") {
			t.Error("web/player/nginx.conf must not hardcode proxy_set_header X-Forwarded-Proto $scheme;")
		}
	})

	t.Run("deploy/oci/Caddyfile.example", func(t *testing.T) {
		data, err := os.ReadFile(filepath.Join(root, "deploy", "oci", "Caddyfile.example"))
		if err != nil {
			t.Fatalf("read deploy/oci/Caddyfile.example: %v", err)
		}
		text := string(data)

		adminMatcherRe := regexp.MustCompile(`(?m)^\s*@goby_admin_backend\s+path\s+(.+)$`)
		adminMatch := adminMatcherRe.FindStringSubmatch(text)
		if adminMatch == nil {
			t.Fatal("deploy/oci/Caddyfile.example missing @goby_admin_backend path matcher")
		}
		if !strings.Contains(adminMatch[1], "/api/v1/events") {
			t.Errorf("@goby_admin_backend matcher %q must include /api/v1/events for admin WebSocket", adminMatch[1])
		}

		backendMatcherRe := regexp.MustCompile(`(?m)^\s*@goby_backend\s+path_regexp\s+goby_backend\s+(\S+)\s*$`)
		backendMatch := backendMatcherRe.FindStringSubmatch(text)
		if backendMatch == nil {
			t.Fatal("deploy/oci/Caddyfile.example missing @goby_backend path_regexp matcher")
		}
		routeRe, err := regexp.Compile(backendMatch[1])
		if err != nil {
			t.Fatalf("compile @goby_backend regex %q: %v", backendMatch[1], err)
		}
		requiredBareEmbyPaths := []string{
			"/collections",
			"/collections/123",
			"/playlists",
			"/playlists/45/items",
			"/genres",
			"/genres/Action",
			"/persons",
			"/persons/Jane",
			"/studios",
			"/studios/A24",
			"/displaypreferences",
			"/displaypreferences/usersettings",
		}
		for _, p := range requiredBareEmbyPaths {
			if !routeRe.MatchString(p) {
				t.Errorf("@goby_backend path_regexp %q does not match required bare Emby route %q", backendMatch[1], p)
			}
		}
	})
}

// TestRootMarkdownLinksValid checks that non-archived root markdown docs
// (AGENTS.md and README.md) contain no broken local links or hardcoded Windows paths.
func TestRootMarkdownLinksValid(t *testing.T) {
	root := repoRoot(t)
	linkRe := regexp.MustCompile(`\[[^\]]+\]\(([^)]+)\)`)
	winPathRe := regexp.MustCompile(`[A-Z]:[/\\]Code[/\\]`)

	for _, rel := range []string{"AGENTS.md", "README.md"} {
		full := filepath.Join(root, rel)
		data, err := os.ReadFile(full)
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		text := string(data)
		if winPathRe.MatchString(text) {
			t.Errorf("%s contains hardcoded Windows path", rel)
		}
		for _, m := range linkRe.FindAllStringSubmatch(text, -1) {
			target := strings.TrimSpace(m[1])
			if strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") || strings.HasPrefix(target, "#") {
				continue
			}
			filePart, _, _ := strings.Cut(target, "#")
			if filePart == "" {
				continue
			}
			resolved := filepath.Join(filepath.Dir(full), filepath.FromSlash(filePart))
			if _, err := os.Stat(resolved); err != nil {
				t.Errorf("%s has broken local link %q", rel, target)
			}
		}
	}
}

// TestAgentsMarkdownBudget keeps root agent instructions concise and prevents
// mechanically enforceable rules or stale prose from regrowing in AGENTS.md.
func TestAgentsMarkdownBudget(t *testing.T) {
	const maxAgentsBytes = 1536
	root := repoRoot(t)
	info, err := os.Stat(filepath.Join(root, "AGENTS.md"))
	if err != nil {
		t.Fatalf("stat AGENTS.md: %v", err)
	}
	if info.Size() > maxAgentsBytes {
		t.Errorf("AGENTS.md is %d bytes (limit %d); move enforceable rules into internal/archlint or tests instead of adding prose", info.Size(), maxAgentsBytes)
	}
}

// TestNoWorkstationPathsInDocs prevents developer workstation paths (Windows
// user/code paths or macOS /Users/<name>/ paths) from being committed into
// root markdown files or deploy/oci documentation.
func TestNoWorkstationPathsInDocs(t *testing.T) {
	root := repoRoot(t)
	patterns := []struct {
		name string
		re   *regexp.Regexp
	}{
		{
			name: "Windows workstation path",
			re:   regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])[a-z]:[/\\](?:users|code)[/\\]`),
		},
		{
			name: "macOS user home path",
			re:   regexp.MustCompile(`/Users/[A-Za-z0-9._-]+/`),
		},
	}

	dirs := []string{
		root,
		filepath.Join(root, "deploy", "oci"),
	}

	scanned := 0
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("readdir %s: %v", dir, err)
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".md") {
				continue
			}
			full := filepath.Join(dir, entry.Name())
			data, err := os.ReadFile(full)
			if err != nil {
				t.Errorf("read %s: %v", full, err)
				continue
			}
			scanned++
			rel, _ := filepath.Rel(root, full)
			rel = filepath.ToSlash(rel)
			for lineNo, line := range strings.Split(string(data), "\n") {
				for _, pat := range patterns {
					if m := pat.re.FindString(line); m != "" {
						t.Errorf("%s:%d contains forbidden %s %q", rel, lineNo+1, pat.name, strings.TrimSpace(m))
					}
				}
			}
		}
	}
	if scanned == 0 {
		t.Fatal("expected to scan at least one markdown file")
	}
}
