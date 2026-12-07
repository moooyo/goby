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
		// Streaming container layer: no filesystem, database, or HTTP server access.
		"internal/backupformat": {
			"os",
			"io/fs",
			"database/sql",
			"github.com/jackc/pgx",
			modulePath + "/internal/database",
			modulePath + "/internal/backuppg",
			modulePath + "/internal/backupstore",
			modulePath + "/internal/server",
		},
		// Object storage layer: no age encryption, database, audit, or auth coupling.
		"internal/backupstore": {
			"filippo.io/age",
			"database/sql",
			"github.com/jackc/pgx",
			modulePath + "/internal/database",
			modulePath + "/internal/backuppg",
			modulePath + "/internal/identity",
			modulePath + "/internal/activity",
			modulePath + "/internal/server",
		},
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
		// Recovery control record: no DB, HTTP, or backup payload coupling.
		"internal/recoverycontrol": {
			"net/http",
			"database/sql",
			"github.com/jackc/pgx",
			modulePath + "/internal/database",
			modulePath + "/internal/backuppg",
			modulePath + "/internal/backupstore",
			modulePath + "/internal/server",
		},
		// Managed provider credentials: no direct HTTP or provider adapter coupling.
		"internal/providerconfig": {
			"net/http",
			modulePath + "/internal/providers",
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
// native/static CSS (no MUI/Emotion) in the administrator dashboard.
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

	adminPkgBytes, err := os.ReadFile(filepath.Join(root, "web", "admin", "package.json"))
	if err != nil {
		t.Fatalf("read web/admin/package.json: %v", err)
	}
	var pkg struct {
		Dependencies    map[string]string `json:"dependencies"`
		DevDependencies map[string]string `json:"devDependencies"`
	}
	if err := json.Unmarshal(adminPkgBytes, &pkg); err != nil {
		t.Fatalf("parse web/admin/package.json: %v", err)
	}
	for name := range pkg.Dependencies {
		if strings.HasPrefix(name, "@mui/") || strings.HasPrefix(name, "@emotion/") {
			t.Errorf("web/admin/package.json must not depend on %q (no MUI/Emotion runtime styles)", name)
		}
	}
	for name := range pkg.DevDependencies {
		if strings.HasPrefix(name, "@mui/") || strings.HasPrefix(name, "@emotion/") {
			t.Errorf("web/admin/package.json devDependencies must not depend on %q", name)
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

	for _, top := range []string{"cmd", "internal", "tests", "scripts"} {
		base := filepath.Join(root, top)
		if _, err := os.Stat(base); err != nil {
			continue
		}
		_ = filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "testdata" || d.Name() == "vendor" {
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
			if ext == ".go" || ext == ".sh" || ext == ".py" || ext == ".mjs" || ext == ".js" || ext == ".ts" {
				checkFile(path)
			}
			return nil
		})
	}
}

// TestMigrationManifestAndNaming enforces consecutive 4-digit SQL migration
// versions and conservative ASCII identifiers (previously documented in prose).
func TestMigrationManifestAndNaming(t *testing.T) {
	root := repoRoot(t)
	migDir := filepath.Join(root, "internal", "database", "migrations")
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
		t.Fatal("no SQL migrations found in internal/database/migrations")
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
		"deploy/linux/INSTALL.md",
		"deploy/oci/QUICKSTART.md",
		"deploy/oci/README.md",
		"deploy/oci/README.amd.md",
		"deploy/oci/README.player.md",
		"deploy/oci/README.providers.md",
		"docs/development/third-party-notices-inventory.json",
		"scripts/verify-arch.sh",
		"scripts/test-env/toolchain-patches/decoder-queue-wakeup/README.md",
		"scripts/test-env/toolchain-patches/progress-copyts-nopts/README.md",
		"tools/intro-fingerprint/README.md",
		"tools/intro-fingerprint/PROTOCOL.md",
		"tools/intro-fingerprint/EXTRACTION.md",
		"tools/intro-fingerprint/GEOMETRY.md",
		"tools/intro-fingerprint/THIRD_PARTY_NOTICES.md",
		"tools/intro-fingerprint/vendor/chromaprint/LICENSE.md",
		"web/player/THIRD-PARTY.md",
	}
	for _, rel := range required {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
			t.Errorf("required release/build artifact missing: %s (%v)", rel, err)
		}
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
