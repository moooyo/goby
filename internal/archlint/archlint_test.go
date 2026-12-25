package archlint_test

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const modulePath = "github.com/moooyo/goby"

type parsedGoFile struct {
	relPath   string
	pkgDir    string
	raw       []byte
	lineCount int
	fset      *token.FileSet
	file      *ast.File
}

var (
	prodGoFilesOnce sync.Once
	prodGoFiles     []parsedGoFile
	prodGoFilesErr  error
)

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

// loadProdGoFiles walks and parses all non-test Go files under cmd/ and
// internal/ once per test binary invocation so every archlint check shares a
// single cached AST scan.
func loadProdGoFiles(t *testing.T) []parsedGoFile {
	t.Helper()
	root := repoRoot(t)
	prodGoFilesOnce.Do(func() {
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
				raw, err := os.ReadFile(path)
				if err != nil {
					return fmt.Errorf("read %s: %w", path, err)
				}
				lineCount := 1
				for _, b := range raw {
					if b == '\n' {
						lineCount++
					}
				}
				fset := token.NewFileSet()
				parsed, err := parser.ParseFile(fset, path, raw, 0)
				if err != nil {
					return fmt.Errorf("parse %s: %w", path, err)
				}
				rel, _ := filepath.Rel(root, path)
				relSlash := filepath.ToSlash(rel)
				prodGoFiles = append(prodGoFiles, parsedGoFile{
					relPath:   relSlash,
					pkgDir:    filepath.ToSlash(filepath.Dir(relSlash)),
					raw:       raw,
					lineCount: lineCount,
					fset:      fset,
					file:      parsed,
				})
				return nil
			})
			if err != nil {
				prodGoFilesErr = err
				return
			}
		}
	})
	if prodGoFilesErr != nil {
		t.Fatalf("loadProdGoFiles: %v", prodGoFilesErr)
	}
	return prodGoFiles
}

// TestPackageIsolationBoundaries enforces clean-room package layering rules
// so lower layers (kernel, platform, core, mediaplane, api, webui) never import
// higher transport or compat adapter layers.
func TestPackageIsolationBoundaries(t *testing.T) {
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
			// Platform substrates must remain independent of core domain logic, HTTP edges, embedded UI, and compat adapters.
			pkgPrefix: "internal/platform",
			forbidden: []string{
				modulePath + "/internal/core",
				modulePath + "/internal/mediaplane",
				modulePath + "/internal/api",
				modulePath + "/internal/compat",
				modulePath + "/internal/webui",
				modulePath + "/internal/archlint",
			},
		},
		{
			// Core domain packages must never depend on HTTP edge handlers, mediaplane delivery, embedded UI, or compat adapters.
			pkgPrefix: "internal/core",
			forbidden: []string{
				modulePath + "/internal/mediaplane",
				modulePath + "/internal/api",
				modulePath + "/internal/compat",
				modulePath + "/internal/webui",
				modulePath + "/internal/archlint",
			},
		},
		{
			// MediaPlane delivery must remain protocol-neutral and never depend on HTTP API edges, embedded UI, or compat adapters.
			pkgPrefix: "internal/mediaplane",
			forbidden: []string{
				modulePath + "/internal/api",
				modulePath + "/internal/compat",
				modulePath + "/internal/webui",
				modulePath + "/internal/archlint",
			},
		},
		{
			// Native API and router packages must never import concrete compat adapters directly.
			pkgPrefix: "internal/api",
			forbidden: []string{
				modulePath + "/internal/compat",
			},
		},
		{
			// Embedded UI asset package is a pure static-asset edge with zero domain/platform/API dependencies.
			pkgPrefix: "internal/webui",
			forbidden: []string{
				modulePath + "/internal/platform",
				modulePath + "/internal/core",
				modulePath + "/internal/mediaplane",
				modulePath + "/internal/api",
				modulePath + "/internal/compat",
				modulePath + "/internal/archlint",
			},
		},
	}

	for _, pf := range loadProdGoFiles(t) {
		for _, imp := range pf.file.Imports {
			impPath := strings.Trim(imp.Path.Value, `"`)
			for _, rule := range forbiddenByPrefix {
				if pf.pkgDir != rule.pkgPrefix && !strings.HasPrefix(pf.pkgDir, rule.pkgPrefix+"/") {
					continue
				}
				for _, forbidden := range rule.forbidden {
					if impPath == forbidden || strings.HasPrefix(impPath, forbidden+"/") {
						pos := pf.fset.Position(imp.Pos())
						t.Errorf("%s:%d: package %s must not import %s", pf.relPath, pos.Line, pf.pkgDir, impPath)
					}
				}
			}
		}
	}
}

// TestCompatAdapterOneWayBoundary enforces Route B strict one-way outer-edge
// isolation for internal/compat/... adapters:
//   - Only explicitly allowlisted internal Service / MediaPlane / Kernel
//     contracts may be imported (no direct DB, PG repository, storage,
//     blob store, segcache, search, ingest, jobs, compute, metadata, or admin API access).
//   - Sibling compat adapters must never import each other.
//   - Concrete PGRepository references are forbidden.
func TestCompatAdapterOneWayBoundary(t *testing.T) {
	allowedInternal := map[string]bool{
		modulePath + "/internal/compat":           true,
		modulePath + "/internal/core/catalog":     true,
		modulePath + "/internal/core/collections": true,
		modulePath + "/internal/core/identity":    true,
		modulePath + "/internal/core/playback":    true,
		modulePath + "/internal/core/playstate":   true,
		modulePath + "/internal/mediaplane":      true,
		modulePath + "/internal/kernel/httputil": true,
		modulePath + "/internal/kernel/subtitle": true,
		modulePath + "/internal/kernel/ticket":   true,
	}

	for _, pf := range loadProdGoFiles(t) {
		if !strings.HasPrefix(pf.relPath, "internal/compat/") {
			continue
		}
		var adapterName string
		if strings.HasPrefix(pf.pkgDir, "internal/compat/") {
			adapterName = strings.Split(strings.TrimPrefix(pf.pkgDir, "internal/compat/"), "/")[0]
		}
		for _, imp := range pf.file.Imports {
			impPath := strings.Trim(imp.Path.Value, `"`)
			if adapterName != "" && strings.HasPrefix(impPath, modulePath+"/internal/compat/") {
				targetAdapter := strings.Split(strings.TrimPrefix(impPath, modulePath+"/internal/compat/"), "/")[0]
				if targetAdapter != adapterName {
					pos := pf.fset.Position(imp.Pos())
					t.Errorf("%s:%d: compat/%s imports sibling compat adapter %q", pf.relPath, pos.Line, adapterName, impPath)
				}
			}
			if strings.HasPrefix(impPath, modulePath+"/internal/") && !allowedInternal[impPath] {
				pos := pf.fset.Position(imp.Pos())
				t.Errorf("%s:%d: compat adapter import %s is outside Route B one-way allowlist", pf.relPath, pos.Line, impPath)
			}
		}
		ast.Inspect(pf.file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			name := sel.Sel.Name
			if strings.Contains(name, "PGRepository") || strings.HasPrefix(name, "NewPGRepository") {
				pos := pf.fset.Position(sel.Pos())
				t.Errorf("%s:%d: compat adapter must consume Service contracts, not concrete %s", pf.relPath, pos.Line, name)
			}
			return true
		})
	}
}

// TestNoShellExecInProductionCode enforces direct argv execution via
// exec.CommandContext (never uncancelled exec.Command or shell-wrapped sh/bash).
func TestNoShellExecInProductionCode(t *testing.T) {
	forbiddenShells := map[string]bool{
		"sh": true, "/bin/sh": true, "/usr/bin/sh": true,
		"bash": true, "/bin/bash": true, "/usr/bin/bash": true,
		"cmd": true, "cmd.exe": true, "powershell": true, "pwsh": true,
	}

	for _, pf := range loadProdGoFiles(t) {
		execAliases := map[string]bool{}
		for _, imp := range pf.file.Imports {
			if strings.Trim(imp.Path.Value, `"`) == "os/exec" {
				if imp.Name != nil {
					execAliases[imp.Name.Name] = true
				} else {
					execAliases["exec"] = true
				}
			}
		}
		if len(execAliases) == 0 {
			continue
		}

		ast.Inspect(pf.file, func(n ast.Node) bool {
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
			pos := pf.fset.Position(call.Pos())
			switch sel.Sel.Name {
			case "Command":
				t.Errorf("%s:%d: use exec.CommandContext instead of exec.Command so subprocesses obey cancellation", pf.relPath, pos.Line)
			case "CommandContext":
				if len(call.Args) >= 2 {
					if lit, ok := call.Args[1].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						name, err := strconv.Unquote(lit.Value)
						if err == nil && forbiddenShells[strings.ToLower(name)] {
							t.Errorf("%s:%d: forbidden shell invocation %q in exec.CommandContext; pass executable and argv directly", pf.relPath, pos.Line, name)
						}
					}
				}
			}
			return true
		})
	}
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

	for _, relPkg := range []string{"web/package.json", "web/shared/package.json", "web/admin/package.json", "web/player/package.json"} {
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
// isolated resident Rust goby-media-worker engine (RFC v2.0 Step 3).
func TestNoCLIFfmpegInProductionCode(t *testing.T) {
	allowedExecFiles := map[string]bool{
		"internal/kernel/gpupool/pool.go":    true,
		"internal/kernel/gpupool/hwprobe.go": true,
		"internal/kernel/gpupool/warmup.go":  true,
		"internal/testutil/ffmpeg.go":        true, // test-only synthetic fixture helper (guarded by TestNoTestutilInProductionCode)
	}
	for _, pf := range loadProdGoFiles(t) {
		if allowedExecFiles[pf.relPath] {
			continue
		}
		execAliases := map[string]bool{}
		for _, imp := range pf.file.Imports {
			if strings.Trim(imp.Path.Value, `"`) == "os/exec" {
				if imp.Name != nil {
					execAliases[imp.Name.Name] = true
				} else {
					execAliases["exec"] = true
				}
			}
		}
		if len(execAliases) == 0 {
			continue
		}
		// LookPath-only helper discovery is allowed outside internal/kernel/gpupool;
		// any Command/CommandContext call (even via aliased os/exec import) is forbidden.
		ast.Inspect(pf.file, func(n ast.Node) bool {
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
			if sel.Sel.Name == "Command" || sel.Sel.Name == "CommandContext" {
				pos := pf.fset.Position(call.Pos())
				t.Errorf("%s:%d invokes os/exec.%s in production code; only internal/kernel/gpupool may spawn goby-media-worker", pf.relPath, pos.Line, sel.Sel.Name)
			}
			return true
		})
	}
}

// TestNoTestutilInProductionCode guarantees that no production (non-test) Go
// file under cmd/ or internal/ imports internal/testutil.
func TestNoTestutilInProductionCode(t *testing.T) {
	testutilPrefix := modulePath + "/internal/testutil"
	for _, pf := range loadProdGoFiles(t) {
		if pf.pkgDir == "internal/testutil" || strings.HasPrefix(pf.pkgDir, "internal/testutil/") {
			continue
		}
		for _, imp := range pf.file.Imports {
			impPath := strings.Trim(imp.Path.Value, `"`)
			if impPath == testutilPrefix || strings.HasPrefix(impPath, testutilPrefix+"/") {
				pos := pf.fset.Position(imp.Pos())
				t.Errorf("%s:%d: production package %s must not import test-only package %s", pf.relPath, pos.Line, pf.pkgDir, impPath)
			}
		}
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

// TestNoSecretsInAdminBrowserStorage enforces that web/admin, web/player, and
// web/shared never persist credentials, tokens, API keys, or CSRF secrets in
// localStorage/sessionStorage.
func TestNoSecretsInAdminBrowserStorage(t *testing.T) {
	root := repoRoot(t)
	setItemRe := regexp.MustCompile(`(?:localStorage|sessionStorage)\.setItem\s*\(([^,]+)`)
	secretKeyRe := regexp.MustCompile(`(?i)(token|password|passwd|secret|apikey|api_key|csrf|credential|auth)`)

	for _, relDir := range []string{"web/admin/src", "web/player/src", "web/shared"} {
		srcDir := filepath.Join(root, filepath.FromSlash(relDir))
		if _, err := os.Stat(srcDir); err != nil {
			continue
		}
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
			t.Fatalf("walk %s: %v", relDir, err)
		}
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
		"deploy/oci/README.md",
		"deploy/oci/compose.yaml",
		"deploy/oci/compose.amd-gpu.override.yaml",
		"deploy/oci/compose.intel-gpu.override.yaml",
		"deploy/oci/compose.nvidia-gpu.override.yaml",
		"deploy/oci/goby.env.example",
		"deploy/oci/seccomp.amd.json",
		"docs/architecture/target-architecture.md",
		"docs/architecture/clean-room-architecture-rfc.md",
		"docs/api/v1-openapi.json",
		"docs/api/admin-v1-openapi.json",
		"scripts/verify-arch.sh",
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

	// Enforce no external CDNs and no unsafe DOM/eval sinks across web/admin and web/shared too.
	checkSafetyOnly := func(path string, checkCode bool) {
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
		if checkCode {
			if m := unsafeJSRe.FindString(text); m != "" {
				t.Errorf("%s uses forbidden unsafe pattern %q", rel, m)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(root, "web", "admin", "index.html")); err == nil {
		checkSafetyOnly(filepath.Join(root, "web", "admin", "index.html"), false)
	}
	for _, relDir := range []string{"web/admin/src", "web/shared"} {
		dir := filepath.Join(root, filepath.FromSlash(relDir))
		if _, err := os.Stat(dir); err != nil {
			continue
		}
		if werr := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			switch strings.ToLower(filepath.Ext(path)) {
			case ".ts", ".tsx", ".js", ".mjs":
				checkSafetyOnly(path, true)
			case ".css", ".html":
				checkSafetyOnly(path, false)
			}
			return nil
		}); werr != nil {
			t.Fatalf("walk %s: %v", relDir, werr)
		}
	}

	// Verify production Go files only embed frontend assets inside internal/webui/
	// (RFC v3.0 Pillar 5: single-binary UI embedding isolated from core/api/cmd).
	embedFrontendRe := regexp.MustCompile(`(?m)^//go:embed\b.*(?:player|admin|dist)`)
	for _, pf := range loadProdGoFiles(t) {
		if strings.HasPrefix(pf.relPath, "internal/webui/") {
			continue
		}
		if embedFrontendRe.Match(pf.raw) {
			t.Errorf("%s embeds frontend assets in Go; UI embedding is permitted exclusively inside internal/webui/", pf.relPath)
		}
	}
	if webBase := filepath.Join(root, "web"); func() bool { _, err := os.Stat(webBase); return err == nil }() {
		_ = filepath.WalkDir(webBase, func(path string, d fs.DirEntry, err error) error {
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
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if embedFrontendRe.Match(data) {
				t.Errorf("%s embeds frontend assets in Go; UI embedding is permitted exclusively inside internal/webui/", filepath.ToSlash(rel))
			}
			return nil
		})
	}
}

// TestRootMarkdownLinksValid checks that non-archived root markdown docs
// (AGENTS.md and README.md) contain no broken local links or hardcoded Windows paths.
func TestRootMarkdownLinksValid(t *testing.T) {
	root := repoRoot(t)
	linkRe := regexp.MustCompile(`\[[^\]]+\]\(([^)]+)\)`)
	winPathRe := regexp.MustCompile(`[A-Z]:[/\\]Code[/\\]`)

	mdFiles := []string{"AGENTS.md", "README.md", "deploy/oci/README.md", "docs/handoff.md"}
	if archEntries, err := os.ReadDir(filepath.Join(root, "docs", "architecture")); err == nil {
		for _, e := range archEntries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") {
				mdFiles = append(mdFiles, filepath.ToSlash(filepath.Join("docs", "architecture", e.Name())))
			}
		}
	}
	for _, rel := range mdFiles {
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
// root markdown files, deploy/oci docs, architecture docs, handoff, or benchmarks.
func TestNoWorkstationPathsInDocs(t *testing.T) {
	root := repoRoot(t)
	winPathRe := regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])[a-z]:[/\\](?:users|code)[/\\]`)
	// Require a non-path boundary before /Users/ so Emby routes like /emby/Users/...
	// do not false-positive, and ignore known Emby API route segments.
	macHomeRe := regexp.MustCompile(`(?:^|[^A-Za-z0-9_./-])(/Users/([A-Za-z0-9._-]+)/([A-Za-z0-9._-]*))`)
	embyUserRouteSegs := map[string]bool{
		"Me":                 true,
		"Public":             true,
		"Query":              true,
		"AuthenticateByName": true,
	}
	embyUserSubroutes := map[string]bool{
		"Items":         true,
		"Views":         true,
		"PlayedItems":   true,
		"FavoriteItems": true,
		"PlayingItems":  true,
	}

	dirs := []string{
		root,
		filepath.Join(root, "deploy", "oci"),
		filepath.Join(root, "docs"),
		filepath.Join(root, "docs", "architecture"),
		filepath.Join(root, "docs", "benchmarks"),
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
				if m := winPathRe.FindString(line); m != "" {
					t.Errorf("%s:%d contains forbidden Windows workstation path %q", rel, lineNo+1, strings.TrimSpace(m))
				}
				for _, m := range macHomeRe.FindAllStringSubmatch(line, -1) {
					userSeg, nextSeg := m[2], m[3]
					if embyUserRouteSegs[userSeg] || embyUserSubroutes[nextSeg] {
						continue
					}
					t.Errorf("%s:%d contains forbidden macOS user home path %q", rel, lineNo+1, strings.TrimSpace(m[1]))
				}
			}
		}
	}
	if scanned == 0 {
		t.Fatal("expected to scan at least one markdown file")
	}
}

// TestComposeEnvParityWithExample ensures every non-compose-only GOBY_* runtime
// variable documented in deploy/oci/goby.env.example is explicitly passed
// through in services.goby.environment inside deploy/oci/compose.yaml (with
// ${VAR...} interpolation), and that every compose-only variable is referenced
// in compose.yaml or one of the GPU override files.
func TestComposeEnvParityWithExample(t *testing.T) {
	root := repoRoot(t)
	ociDir := filepath.Join(root, "deploy", "oci")

	exampleBytes, err := os.ReadFile(filepath.Join(ociDir, "goby.env.example"))
	if err != nil {
		t.Fatalf("read deploy/oci/goby.env.example: %v", err)
	}
	composeBytes, err := os.ReadFile(filepath.Join(ociDir, "compose.yaml"))
	if err != nil {
		t.Fatalf("read deploy/oci/compose.yaml: %v", err)
	}

	// Variables consumed exclusively by Docker Compose interpolation (ports,
	// bind mounts, Postgres credentials, or GPU override files) rather than as
	// direct runtime keys in services.goby.environment.
	composeOnly := map[string]bool{
		"GOBY_MEDIA_DIR":          true,
		"GOBY_PORT":               true,
		"GOBY_POSTGRES_PASSWORD":  true,
		"GOBY_DRM_DEVICE":         true,
		"GOBY_RENDER_GID":         true,
		"GOBY_LIBVA_DRIVER":       true,
		"GOBY_INTEL_HW_BACKEND":   true,
		"GOBY_INTEL_LIBVA_DRIVER": true,
		"GOBY_NVIDIA_GPU_COUNT":   true,
		"GOBY_NVIDIA_HW_DEVICE":   true,
	}

	// Collect all compose + GPU override texts so compose-only variables are also
	// verified to be actively interpolated somewhere in deploy/oci/compose*.yaml,
	// and verify GPU overrides allow overriding GOBY_HW_BACKEND (e.g. vulkan).
	var allComposeText strings.Builder
	allComposeText.Write(composeBytes)
	hardcodedBackendRe := regexp.MustCompile(`(?m)^\s*GOBY_HW_BACKEND:\s*[a-z0-9_-]+\s*$`)
	for _, override := range []string{
		"compose.amd-gpu.override.yaml",
		"compose.intel-gpu.override.yaml",
		"compose.nvidia-gpu.override.yaml",
	} {
		data, rerr := os.ReadFile(filepath.Join(ociDir, override))
		if rerr != nil {
			t.Fatalf("read deploy/oci/%s: %v", override, rerr)
		}
		if hardcodedBackendRe.Match(data) {
			t.Errorf("deploy/oci/%s hardcodes GOBY_HW_BACKEND; interpolate ${GOBY_HW_BACKEND:-...} so GOBY_HW_BACKEND=vulkan works", override)
		}
		allComposeText.WriteByte('\n')
		allComposeText.Write(data)
	}
	allCompose := allComposeText.String()

	// Parse services.goby.environment entries from compose.yaml.
	gobyEnv := make(map[string]string)
	inGobyService := false
	inGobyEnv := false
	for _, rawLine := range strings.Split(string(composeBytes), "\n") {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(rawLine) - len(strings.TrimLeft(rawLine, " "))
		if indent == 2 && strings.HasSuffix(trimmed, ":") {
			inGobyService = (trimmed == "goby:")
			inGobyEnv = false
			continue
		}
		if !inGobyService {
			continue
		}
		if indent == 4 && strings.HasSuffix(trimmed, ":") {
			inGobyEnv = (trimmed == "environment:")
			continue
		}
		if inGobyEnv && indent == 6 {
			key, val, ok := strings.Cut(trimmed, ":")
			if ok {
				gobyEnv[strings.TrimSpace(key)] = strings.TrimSpace(val)
			}
		}
	}
	if len(gobyEnv) == 0 {
		t.Fatal("failed to parse services.goby.environment from deploy/oci/compose.yaml")
	}

	envKeyRe := regexp.MustCompile(`^(GOBY_[A-Z0-9_]+)=(.*)$`)
	exampleValues := make(map[string]string)
	seenRuntime := 0
	for lineNo, rawLine := range strings.Split(string(exampleBytes), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		m := envKeyRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		key := m[1]
		exampleValues[key] = strings.TrimSpace(m[2])
		if composeOnly[key] {
			if !strings.Contains(allCompose, "${"+key) {
				t.Errorf("deploy/oci/goby.env.example:%d: compose-only var %s is not interpolated in deploy/oci/compose*.yaml", lineNo+1, key)
			}
			continue
		}
		seenRuntime++
		val, ok := gobyEnv[key]
		if !ok {
			t.Errorf("deploy/oci/goby.env.example:%d: runtime var %s is missing from services.goby.environment in deploy/oci/compose.yaml", lineNo+1, key)
			continue
		}
		if !strings.Contains(val, "${"+key) {
			t.Errorf("deploy/oci/compose.yaml: services.goby.environment.%s = %q must pass through ${%s...} from .env", key, val, key)
		}
	}
	if seenRuntime == 0 {
		t.Fatal("expected at least one runtime GOBY_* variable in deploy/oci/goby.env.example")
	}

	// Ensure hardware backend/device keys remain blank in goby.env.example so copying
	// the template never shadows GPU override files (vaapi / qsv / nvenc).
	for _, mustBeBlank := range []string{"GOBY_HW_BACKEND", "GOBY_HW_DEVICE"} {
		val, ok := exampleValues[mustBeBlank]
		if !ok {
			t.Errorf("deploy/oci/goby.env.example must define %s= (empty) so GPU override defaults work without shadowing", mustBeBlank)
		} else if val != "" {
			t.Errorf("deploy/oci/goby.env.example sets %s=%q; leave it empty (%s=) so base compose.yaml defaults to software and GPU override files supply vaapi/qsv/nvenc without shadowing", mustBeBlank, val, mustBeBlank)
		}
	}

	// Ensure every GOBY_* key in compose.yaml's services.goby.environment is
	// referenced in cmd/goby (including cmd/goby/internal/config) or explicitly
	// allowlisted as a runtime/worker-consumed variable.
	cmdGobyEnvVars := make(map[string]bool)
	gobyEnvNameRe := regexp.MustCompile(`^GOBY_[A-Z0-9_]+$`)
	for _, pf := range loadProdGoFiles(t) {
		if !isCmdGobyPkg(pf.pkgDir) {
			continue
		}
		ast.Inspect(pf.file, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			s, err := strconv.Unquote(lit.Value)
			if err == nil && gobyEnvNameRe.MatchString(s) {
				cmdGobyEnvVars[s] = true
			}
			return true
		})
	}
	runtimeWorkerAllowlist := map[string]bool{
		"GOBY_GPU_CACHE_DIR":    true,
		"GOBY_MEDIA_WORKER_BIN": true,
		"GOBY_VIDEO_WORKER_BIN": true,
		"GOBY_CPU_WORKER_BIN":   true,
	}
	for key := range gobyEnv {
		if !strings.HasPrefix(key, "GOBY_") {
			continue
		}
		if !cmdGobyEnvVars[key] && !runtimeWorkerAllowlist[key] {
			t.Errorf("deploy/oci/compose.yaml: services.goby.environment.%s is not referenced in cmd/goby/**/*.go or runtimeWorkerAllowlist", key)
		}
	}
}
