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

// TestPackageIsolationBoundaries enforces package-level purity and layering rules
// previously documented only in prose (internal/*/README.md, docs/architecture/).
func TestPackageIsolationBoundaries(t *testing.T) {
	root := repoRoot(t)

	forbiddenByPkg := map[string][]string{
		// Pure image transform renderer: never opens URLs or filesystem paths.
		"internal/artwork": {
			"os",
			"net/http",
			"net/url",
			modulePath + "/internal/database",
			modulePath + "/internal/server",
		},
		// Bounded timeshift storage: no upstream HTTP, subtitle parsing, auth, or DB.
		"internal/timeshift": {
			"net/http",
			modulePath + "/internal/subtitle",
			modulePath + "/internal/identity",
			modulePath + "/internal/database",
			modulePath + "/internal/server",
		},
		// Managed provider credentials: no direct HTTP or provider adapter coupling.
		"internal/providerconfig": {
			"net/http",
			modulePath + "/internal/providers",
			modulePath + "/internal/server",
		},
		// Transaction ownership contract: zero internal package or transport/pool imports.
		"internal/catalogowner": {
			"os",
			"net/http",
			"database/sql",
			"github.com/jackc/pgx/v5/pgxpool",
			modulePath + "/internal",
		},
		// Managed settings and server policy: decoupled from internal/library via catalogowner.
		"internal/settings": {
			"net/http",
			modulePath + "/internal/library",
			modulePath + "/internal/server",
		},
		// Standalone subtitle extraction and disk cache: no HTTP, DB, or server coupling.
		"internal/subtitlecache": {
			"net/http",
			"database/sql",
			"github.com/jackc/pgx",
			modulePath + "/internal/database",
			modulePath + "/internal/server",
		},
		// Standalone HLS cache engines: no HTTP, DB, or server coupling.
		"internal/hlsruntime": {
			"net/http",
			"database/sql",
			"github.com/jackc/pgx",
			modulePath + "/internal/database",
			modulePath + "/internal/server",
		},
		// Pure storage path helpers: no OS, HTTP, DB, or parent library coupling.
		"internal/library/storagepaths": {
			"os",
			"net/http",
			"database/sql",
			"github.com/jackc/pgx",
			modulePath + "/internal/database",
			modulePath + "/internal/library",
			modulePath + "/internal/server",
		},
		// Binary scan reconciliation spool: no HTTP, DB, or server coupling.
		"internal/library/spool": {
			"net/http",
			"database/sql",
			"github.com/jackc/pgx",
			modulePath + "/internal/database",
			modulePath + "/internal/server",
		},
		// Pure catalog search, sort, and media-info decode helpers: no OS, HTTP, DB, parent library, or server coupling.
		"internal/library/catalogmodel": {
			"os",
			"net/http",
			"database/sql",
			"github.com/jackc/pgx",
			modulePath + "/internal/database",
			modulePath + "/internal/library",
			modulePath + "/internal/server",
		},
		// Pure in-process cache and version bus primitives: no OS, HTTP, DB, or domain coupling.
		"internal/cachebus": {
			"os",
			"net/http",
			"database/sql",
			"github.com/jackc/pgx",
			modulePath + "/internal/database",
			modulePath + "/internal/library",
			modulePath + "/internal/identity",
			modulePath + "/internal/server",
		},
		// Pure-Go CMAF/fMP4 muxer and container indexer: strictly stdlib-only on io.ReaderAt/[]byte.
		"internal/fmp4": {
			"os",
			"net/http",
			"database/sql",
			"github.com/jackc/pgx",
			modulePath + "/internal/database",
			modulePath + "/internal/library",
			modulePath + "/internal/server",
		},
		// Pure HTTP transport and security primitives: stdlib net/http only, no OS, DB, or domain coupling.
		"internal/httpcore": {
			"os",
			"database/sql",
			"github.com/jackc/pgx",
			modulePath + "/internal/database",
			modulePath + "/internal/library",
			modulePath + "/internal/identity",
			modulePath + "/internal/transcode",
			modulePath + "/internal/server",
		},
		// Remote transcode/analysis worker wire protocol and scheduler: stdlib only, no OS, DB, or domain coupling.
		"internal/workerproto": {
			"os",
			"database/sql",
			"github.com/jackc/pgx",
			modulePath + "/internal/database",
			modulePath + "/internal/library",
			modulePath + "/internal/identity",
			modulePath + "/internal/server",
		},
		// Stateless remote worker execution runtime: no DB, library, identity, or server coupling.
		"internal/workerruntime": {
			"database/sql",
			"github.com/jackc/pgx",
			modulePath + "/internal/database",
			modulePath + "/internal/library",
			modulePath + "/internal/identity",
			modulePath + "/internal/server",
		},
		// Lock-free CQRS in-memory catalog read model: pure stdlib + catalogmodel only.
		"internal/catalogindex": {
			"os",
			"net/http",
			"database/sql",
			"github.com/jackc/pgx",
			modulePath + "/internal/database",
			modulePath + "/internal/identity",
			modulePath + "/internal/server",
		},
		// Schema-independent logical export/import bundle engine: no OS, DB, HTTP, or PG recovery coupling.
		"internal/logicalbackup": {
			"os",
			"io/fs",
			"net/http",
			"database/sql",
			"github.com/jackc/pgx",
			modulePath + "/internal/database",
			modulePath + "/internal/backuppg",
			modulePath + "/internal/recovery",
			modulePath + "/internal/library",
			modulePath + "/internal/identity",
			modulePath + "/internal/server",
		},
		// Pure ingest filename, layout, and scan-policy parsers: stdlib only, no OS, HTTP, DB, parent library, or server coupling.
		"internal/library/ingestparse": {
			"os",
			"net/http",
			"database/sql",
			"github.com/jackc/pgx",
			modulePath + "/internal/database",
			modulePath + "/internal/library",
			modulePath + "/internal/server",
		},
		// Pure playback session state rules and time-update batch partitioning: stdlib only, no OS, HTTP, DB, parent library, or server coupling.
		"internal/library/playstate": {
			"os",
			"net/http",
			"database/sql",
			"github.com/jackc/pgx",
			modulePath + "/internal/database",
			modulePath + "/internal/library",
			modulePath + "/internal/server",
		},
		// Signed media access ticket engine: stdlib only, no OS, HTTP, DB, or domain coupling.
		"internal/mediaticket": {
			"os",
			"net/http",
			"database/sql",
			"github.com/jackc/pgx",
			modulePath + "/internal/database",
			modulePath + "/internal/library",
			modulePath + "/internal/identity",
			modulePath + "/internal/transcode",
			modulePath + "/internal/server",
		},
		// Pure Emby wire DTO and query parameter parsers: stdlib only, no OS, DB, or domain coupling.
		"internal/embydto": {
			"os",
			"database/sql",
			"github.com/jackc/pgx",
			modulePath + "/internal/database",
			modulePath + "/internal/library",
			modulePath + "/internal/identity",
			modulePath + "/internal/transcode",
			modulePath + "/internal/server",
		},
		// Pure Kodi/Emby XML NFO parser and metadata projection helpers: stdlib only, no OS, HTTP, DB, parent library, or server coupling.
		"internal/library/nfoparse": {
			"os",
			"net/http",
			"database/sql",
			"github.com/jackc/pgx",
			modulePath + "/internal/database",
			modulePath + "/internal/library",
			modulePath + "/internal/server",
		},
		// Pure HLS master/media/subtitle/multi-audio playlist renderer: stdlib only, no OS, HTTP, DB, or domain coupling.
		"internal/hlsmanifest": {
			"os",
			"net/http",
			"database/sql",
			"github.com/jackc/pgx",
			modulePath + "/internal/database",
			modulePath + "/internal/library",
			modulePath + "/internal/identity",
			modulePath + "/internal/transcode",
			modulePath + "/internal/server",
		},
		// Pure metadata value schema, merging, and detached-metadata helpers: stdlib only, no OS, HTTP, DB, parent library, or server coupling.
		"internal/library/metadatamodel": {
			"os",
			"net/http",
			"database/sql",
			"github.com/jackc/pgx",
			modulePath + "/internal/database",
			modulePath + "/internal/library",
			modulePath + "/internal/server",
		},
		// Pure user content policy evaluation and sort/query SQL builders: stdlib only, no OS, HTTP, DB, parent library, or server coupling.
		"internal/library/policyeval": {
			"os",
			"net/http",
			"database/sql",
			"github.com/jackc/pgx",
			modulePath + "/internal/database",
			modulePath + "/internal/library",
			modulePath + "/internal/server",
		},
		// Declarative HTTP domain error mapping and request body bounds: stdlib only, no OS, DB, or domain coupling.
		"internal/httperr": {
			"os",
			"database/sql",
			"github.com/jackc/pgx",
			modulePath + "/internal/database",
			modulePath + "/internal/library",
			modulePath + "/internal/identity",
			modulePath + "/internal/transcode",
			modulePath + "/internal/server",
		},
		// Pure HTTP media streaming, range, ETag, Content-Disposition, and MIME helpers: stdlib only, no OS, DB, or domain coupling.
		"internal/streamhttp": {
			"os",
			"database/sql",
			"github.com/jackc/pgx",
			modulePath + "/internal/database",
			modulePath + "/internal/library",
			modulePath + "/internal/identity",
			modulePath + "/internal/transcode",
			modulePath + "/internal/server",
		},
		// Sandboxed declarative metadata provider extensions: stdlib + literaldial only, no OS, DB, or domain coupling.
		"internal/providerext": {
			"os",
			"database/sql",
			"github.com/jackc/pgx",
			modulePath + "/internal/database",
			modulePath + "/internal/library",
			modulePath + "/internal/identity",
			modulePath + "/internal/server",
		},
		// Test-only generated AV diagnostics: no HTTP, DB, or server coupling.
		"internal/transcode/avdiag": {
			"net/http",
			"database/sql",
			"github.com/jackc/pgx",
			modulePath + "/internal/database",
			modulePath + "/internal/server",
		},
	}

	walkProductionGoFiles(t, root, func(relPath string, fset *token.FileSet, file *ast.File) {
		pkgDir := filepath.ToSlash(filepath.Dir(relPath))
		for _, imp := range file.Imports {
			impPath := strings.Trim(imp.Path.Value, `"`)

			// Global layering rule: Emby/Admin HTTP DTOs live in internal/server;
			// domain and storage packages under internal/ must not import internal/server.
			if strings.HasPrefix(pkgDir, "internal/") &&
				pkgDir != "internal/server" &&
				!strings.HasPrefix(pkgDir, "internal/server/") &&
				(impPath == modulePath+"/internal/server" || strings.HasPrefix(impPath, modulePath+"/internal/server/")) {
				pos := fset.Position(imp.Pos())
				t.Errorf("%s:%d: domain package %s must not import %s (keep HTTP transport isolated in internal/server)",
					relPath, pos.Line, pkgDir, impPath)
			}

			// Global layering rule: internal/transcode/avdiag is test-only diagnostic
			// harness code and must never be imported by production Go files.
			if pkgDir != "internal/transcode/avdiag" &&
				!strings.HasPrefix(pkgDir, "internal/transcode/avdiag/") &&
				(impPath == modulePath+"/internal/transcode/avdiag" || strings.HasPrefix(impPath, modulePath+"/internal/transcode/avdiag/")) {
				pos := fset.Position(imp.Pos())
				t.Errorf("%s:%d: production package %s must not import test-only diagnostic package %s",
					relPath, pos.Line, pkgDir, impPath)
			}

			for _, forbidden := range forbiddenByPkg[pkgDir] {
				if impPath == forbidden || strings.HasPrefix(impPath, forbidden+"/") {
					pos := fset.Position(imp.Pos())
					t.Errorf("%s:%d: package %s must not import %s", relPath, pos.Line, pkgDir, impPath)
				}
			}
		}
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

	for _, top := range []string{"cmd", "internal", "tests", "scripts", "web/admin/e2e", "web/player/scripts", "web/player/tests"} {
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

// TestReleaseArtifactReferencesExist ensures required legal notices, OCI
// companion docs, CMake-installed files, and FFmpeg patch READMEs stay intact.
func TestReleaseArtifactReferencesExist(t *testing.T) {
	root := repoRoot(t)
	required := []string{
		".github/workflows/ci.yml",
		"THIRD_PARTY_NOTICES.md",
		"README.md",
		"deploy/oci/QUICKSTART.md",
		"deploy/oci/README.md",
		"deploy/oci/README.amd.md",
		"deploy/oci/README.player.md",
		"deploy/oci/README.providers.md",
		"docs/development/third-party-notices-inventory.json",
		"scripts/verify-arch.sh",
		"scripts/test-env/toolchain-patches/decoder-queue-wakeup/README.md",
		"scripts/test-env/toolchain-patches/progress-copyts-nopts/README.md",
		"web/player/Dockerfile",
		"web/player/THIRD-PARTY.md",
		"web/player/build-notices.mjs",
		"web/player/nginx.conf",
	}
	for _, rel := range required {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
			t.Errorf("required release/build artifact missing: %s (%v)", rel, err)
		}
	}
}

// TestPlayerIsolationAndSafety enforces that the standalone consumer player
// stays decoupled from /admin/v1, web/admin, external CDNs, unsafe DOM/eval
// sinks, and Go binary embedding.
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

	// Verify production Go files never embed web/player assets into the backend binary.
	embedPlayerRe := regexp.MustCompile(`(?m)^//go:embed\b.*player`)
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
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if embedPlayerRe.Match(data) {
				rel, _ := filepath.Rel(root, path)
				t.Errorf("%s embeds web/player assets in Go; consumer player must deploy independently", filepath.ToSlash(rel))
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
