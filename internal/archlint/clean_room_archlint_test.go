package archlint_test

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/archlint"
)

const (
	cleanRoomMaxFilesPerPkg = 40
	cleanRoomMaxLOCPerPkg   = 12000
	cmdGobyMaxLOC           = 2000
)

var forbiddenCmdGobySQLCalls = map[string]bool{
	"Query":     true,
	"QueryRow":  true,
	"Exec":      true,
	"SendBatch": true,
	"Begin":     true,
}

var cleanRoomTopDirs = []string{
	"internal/kernel",
	"internal/platform",
	"internal/core",
	"internal/mediaplane",
	"internal/api",
	"internal/compat",
}

var legacyMonolithPrefixes = []string{
	modulePath + "/internal/library",
	modulePath + "/internal/server",
	modulePath + "/internal/identity",
	modulePath + "/internal/transcode",
	modulePath + "/internal/media",
	modulePath + "/internal/playback",
	modulePath + "/internal/database",
	modulePath + "/internal/tasks",
	modulePath + "/internal/settings",
	modulePath + "/internal/embydto",
	modulePath + "/internal/catalogindex",
	modulePath + "/internal/catalogowner",
	modulePath + "/internal/cachebus",
	modulePath + "/internal/hlsruntime",
	modulePath + "/internal/hlsmanifest",
	modulePath + "/internal/fmp4",
	modulePath + "/internal/mediaticket",
	modulePath + "/internal/httperr",
	modulePath + "/internal/httpcore",
	modulePath + "/internal/streamhttp",
	modulePath + "/internal/workerruntime",
	modulePath + "/internal/workerproto",
	modulePath + "/internal/logicalbackup",
}

func isCleanRoomPkg(pkg string) bool {
	for _, prefix := range cleanRoomTopDirs {
		if pkg == prefix || strings.HasPrefix(pkg, prefix+"/") {
			return true
		}
	}
	return false
}

func isStdlibImport(imp string) bool {
	if imp == "" {
		return true
	}
	first := imp
	if idx := strings.IndexByte(imp, '/'); idx >= 0 {
		first = imp[:idx]
	}
	return !strings.Contains(first, ".")
}

// TestCleanRoomArchitectureGuardrails enforces the RFC v1.2 clean-room rules:
//   - Zero imports from legacy monolith packages
//   - Pure stdlib-only internal/kernel/*
//   - Edge (api, compat, mediaplane) cannot import SQL/PG
//   - Core/API/MediaPlane/Platform/Kernel cannot import compat/*
//   - Compat adapters cannot import each other
//   - Acyclic core package boundaries (playback pure, playstate != ingest, ingest != metadata scrapers)
//   - Package cohesion budgets (<=40 non-test files, <=12,000 non-test LOC per package)
func TestCleanRoomArchitectureGuardrails(t *testing.T) {
	root := repoRoot(t)

	type pkgStats struct {
		files int
		loc   int
	}
	statsByPkg := make(map[string]*pkgStats)

	walkCleanRoomGoFiles(t, root, func(relPath string, fset *token.FileSet, file *ast.File, lineCount int) {
		pkgDir := filepath.ToSlash(filepath.Dir(relPath))
		st := statsByPkg[pkgDir]
		if st == nil {
			st = &pkgStats{}
			statsByPkg[pkgDir] = st
		}
		st.files++
		st.loc += lineCount

		for _, spec := range file.Imports {
			imp := strings.Trim(spec.Path.Value, `"`)

			// 1. Clean-room packages must never import legacy monolith packages.
			for _, legacy := range legacyMonolithPrefixes {
				if imp == legacy || strings.HasPrefix(imp, legacy+"/") {
					t.Errorf("%s imports legacy monolith package %q; clean-room packages must remain isolated", relPath, imp)
				}
			}

			// 2. internal/kernel/* must be pure Go stdlib (+ other internal/kernel/* packages).
			if pkgDir == "internal/kernel" || strings.HasPrefix(pkgDir, "internal/kernel/") {
				if !isStdlibImport(imp) && !strings.HasPrefix(imp, modulePath+"/internal/kernel") {
					t.Errorf("%s (kernel) imports non-stdlib package %q; internal/kernel/* must remain stdlib-only", relPath, imp)
				}
			}

			// 3. Edge layers (api, compat, mediaplane) must never touch SQL or PG drivers.
			if strings.HasPrefix(pkgDir, "internal/api") ||
				strings.HasPrefix(pkgDir, "internal/compat") ||
				pkgDir == "internal/mediaplane" ||
				strings.HasPrefix(pkgDir, "internal/mediaplane/") {
				if imp == "database/sql" ||
					strings.HasPrefix(imp, "github.com/jackc/pgx") ||
					imp == modulePath+"/internal/platform/pg" ||
					strings.HasPrefix(imp, modulePath+"/internal/platform/pg/") {
					t.Errorf("%s (edge) imports database package %q; edge layers must not execute SQL", relPath, imp)
				}
			}

			// 4. Zero compat leakage: nothing outside internal/compat/* (and cmd/*) may import compat/*.
			if !strings.HasPrefix(pkgDir, "internal/compat") && !strings.HasPrefix(pkgDir, "cmd/") {
				if imp == modulePath+"/internal/compat" || strings.HasPrefix(imp, modulePath+"/internal/compat/") {
					t.Errorf("%s imports compat package %q; compat adapters must never leak into core/api/mediaplane/platform/kernel", relPath, imp)
				}
			}

			// 5. Compat adapters must never import each other.
			if strings.HasPrefix(pkgDir, "internal/compat/") {
				adapterName := strings.Split(strings.TrimPrefix(pkgDir, "internal/compat/"), "/")[0]
				if strings.HasPrefix(imp, modulePath+"/internal/compat/") {
					targetAdapter := strings.Split(strings.TrimPrefix(imp, modulePath+"/internal/compat/"), "/")[0]
					if targetAdapter != adapterName {
						t.Errorf("%s (compat/%s) imports sibling compat adapter %q", relPath, adapterName, imp)
					}
				}
			}

			// 6. Core DAG & hot-plane cold-origin constraints.
			if pkgDir == "internal/core/catalog" || strings.HasPrefix(pkgDir, "internal/core/catalog/") ||
				pkgDir == "internal/core/playstate" || strings.HasPrefix(pkgDir, "internal/core/playstate/") ||
				pkgDir == "internal/core/collections" || strings.HasPrefix(pkgDir, "internal/core/collections/") ||
				pkgDir == "internal/core/identity" || strings.HasPrefix(pkgDir, "internal/core/identity/") ||
				pkgDir == "internal/core/playback" || strings.HasPrefix(pkgDir, "internal/core/playback/") ||
				pkgDir == "internal/platform/backup" || strings.HasPrefix(pkgDir, "internal/platform/backup/") {
				if strings.HasPrefix(imp, modulePath+"/internal/platform/storage") {
					t.Errorf("%s (hot-plane package) imports %q; hot-plane read/control packages must never touch media storage", relPath, imp)
				}
			}
			if pkgDir == "internal/core/playback" || strings.HasPrefix(pkgDir, "internal/core/playback/") {
				if imp == "database/sql" ||
					strings.HasPrefix(imp, "github.com/jackc/pgx") ||
					strings.HasPrefix(imp, modulePath+"/internal/platform/pg") {
					t.Errorf("%s (core/playback) imports DB package %q; core/playback must remain pure decision logic", relPath, imp)
				}
			}
			if pkgDir == "internal/core/playstate" || strings.HasPrefix(pkgDir, "internal/core/playstate/") {
				if strings.HasPrefix(imp, modulePath+"/internal/core/ingest") {
					t.Errorf("%s (core/playstate) imports %q; violates acyclic core DAG", relPath, imp)
				}
			}
			if pkgDir == "internal/core/ingest" || strings.HasPrefix(pkgDir, "internal/core/ingest/") {
				if strings.HasPrefix(imp, modulePath+"/internal/core/metadata") {
					t.Errorf("%s (core/ingest) imports %q; fast scan ingest must remain decoupled from metadata enrichment", relPath, imp)
				}
			}

			// 7a. Composition root cmd/goby must never import SQL or pgx drivers directly.
			if pkgDir == "cmd/goby" {
				if imp == "database/sql" || imp == "github.com/jackc/pgx" || strings.HasPrefix(imp, "github.com/jackc/pgx/") {
					t.Errorf("%s (cmd/goby) imports %q; composition root must remain SQL/pgx-free", relPath, imp)
				}
			}
		}

		// 7b. Composition root cmd/goby must not invoke raw SQL query/exec methods indirectly (e.g. via pg.Pools).
		if pkgDir == "cmd/goby" {
			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || !forbiddenCmdGobySQLCalls[sel.Sel.Name] {
					return true
				}
				pos := fset.Position(sel.Sel.Pos())
				t.Errorf("%s:%d (cmd/goby) calls .%s(...); move SQL execution into owning internal/* store packages", relPath, pos.Line, sel.Sel.Name)
				return true
			})
		}
	})

	// 8. Cohesion budgets per clean-room package.
	for pkg, st := range statsByPkg {
		if !isCleanRoomPkg(pkg) {
			continue
		}
		if st.files > cleanRoomMaxFilesPerPkg {
			t.Errorf("package %s has %d non-test Go files (max %d); split by subdomain", pkg, st.files, cleanRoomMaxFilesPerPkg)
		}
		if st.loc > cleanRoomMaxLOCPerPkg {
			t.Errorf("package %s has %d non-test LOC (max %d); split by subdomain", pkg, st.loc, cleanRoomMaxLOCPerPkg)
		}
	}

	// 9. Permanent composition-root LOC cap for cmd/goby.
	cmdGobyStats := statsByPkg["cmd/goby"]
	if cmdGobyStats == nil {
		t.Fatalf("cmd/goby package stats missing from clean-room walk")
	}
	if cmdGobyStats.loc > cmdGobyMaxLOC {
		t.Errorf("package cmd/goby has %d non-test LOC (max %d); keep cmd/goby a thin composition root", cmdGobyStats.loc, cmdGobyMaxLOC)
	}
}

func walkCleanRoomGoFiles(t *testing.T, root string, fn func(relPath string, fset *token.FileSet, file *ast.File, lineCount int)) {
	t.Helper()
	roots := append([]string{}, cleanRoomTopDirs...)
	roots = append(roots, "cmd/goby", "cmd/goby-worker")
	for _, relDir := range roots {
		base := filepath.Join(root, relDir)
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
				t.Errorf("read %s: %v", path, err)
				return nil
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
				t.Errorf("parse %s: %v", path, err)
				return nil
			}
			rel, _ := filepath.Rel(root, path)
			fn(filepath.ToSlash(rel), fset, parsed, lineCount)
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", base, err)
		}
	}
}

// TestOpenAPIRouteCoverage parses every registered mux.HandleFunc("METHOD /path", ...)
// in internal/api/v1/handler.go, internal/mediaplane/http.go, and
// internal/api/admin/handler.go and fails CI if any implemented route is missing
// from (or undocumented drift exists against) docs/api/v1-openapi.yaml or
// docs/api/admin-v1-openapi.yaml.
func TestOpenAPIRouteCoverage(t *testing.T) {
	root := repoRoot(t)

	contracts := []struct {
		name        string
		goFiles     []string
		openAPIPath string
	}{
		{
			name: "v1_and_mediaplane",
			goFiles: []string{
				"internal/api/v1/handler.go",
				"internal/mediaplane/http.go",
			},
			openAPIPath: "docs/api/v1-openapi.yaml",
		},
		{
			name: "admin_v1",
			goFiles: []string{
				"internal/api/admin/handler.go",
			},
			openAPIPath: "docs/api/admin-v1-openapi.yaml",
		},
	}

	for _, c := range contracts {
		t.Run(c.name, func(t *testing.T) {
			implemented := make(map[string]string) // "METHOD /path" -> source file
			for _, relGo := range c.goFiles {
				routes := parseMuxHandleFuncRoutes(t, filepath.Join(root, filepath.FromSlash(relGo)))
				if len(routes) == 0 {
					t.Fatalf("no mux.HandleFunc routes parsed from %s", relGo)
				}
				for _, route := range routes {
					implemented[route] = relGo
				}
			}

			documented := parseOpenAPIRoutes(t, filepath.Join(root, filepath.FromSlash(c.openAPIPath)))
			if len(documented) == 0 {
				t.Fatalf("no routes parsed from %s", c.openAPIPath)
			}

			implKeys := make([]string, 0, len(implemented))
			for k := range implemented {
				implKeys = append(implKeys, k)
			}
			sort.Strings(implKeys)
			for _, route := range implKeys {
				if !documented[route] {
					t.Errorf("route %q registered in %s is missing from %s", route, implemented[route], c.openAPIPath)
				}
			}

			docKeys := make([]string, 0, len(documented))
			for k := range documented {
				docKeys = append(docKeys, k)
			}
			sort.Strings(docKeys)
			for _, route := range docKeys {
				if _, ok := implemented[route]; !ok {
					t.Errorf("route %q documented in %s is not registered in %v", route, c.openAPIPath, c.goFiles)
				}
			}
		})
	}
}

func parseMuxHandleFuncRoutes(t *testing.T, goPath string) []string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, goPath, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", goPath, err)
	}
	var routes []string
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) < 2 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "HandleFunc" {
			return true
		}
		lit, ok := call.Args[0].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		pattern, err := strconv.Unquote(lit.Value)
		if err != nil {
			t.Errorf("unquote %s: %v", lit.Value, err)
			return true
		}
		fields := strings.Fields(pattern)
		if len(fields) == 2 && strings.HasPrefix(fields[1], "/") {
			routes = append(routes, strings.ToUpper(fields[0])+" "+fields[1])
		}
		return true
	})
	return routes
}

func parseOpenAPIRoutes(t *testing.T, yamlPath string) map[string]bool {
	t.Helper()
	raw, err := os.ReadFile(yamlPath)
	if err != nil {
		t.Fatalf("read %s: %v", yamlPath, err)
	}
	validMethods := map[string]bool{
		"get": true, "post": true, "put": true, "patch": true,
		"delete": true, "head": true, "options": true,
	}

	routes := make(map[string]bool)
	inPaths := false
	pathIndent := -1
	methodIndent := -1
	currentPath := ""

	for _, rawLine := range strings.Split(string(raw), "\n") {
		line := strings.TrimRight(rawLine, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if indent == 0 {
			if trimmed == "paths:" {
				inPaths = true
				pathIndent = -1
				methodIndent = -1
				currentPath = ""
				continue
			}
			if inPaths {
				break
			}
			continue
		}
		if !inPaths {
			continue
		}
		if pathIndent == -1 {
			pathIndent = indent
		}
		if indent == pathIndent && strings.HasSuffix(trimmed, ":") {
			key := strings.TrimSpace(strings.TrimSuffix(trimmed, ":"))
			key = strings.Trim(key, `"'`)
			if strings.HasPrefix(key, "/") {
				currentPath = key
				methodIndent = -1
			}
			continue
		}
		if currentPath != "" && indent > pathIndent && strings.HasSuffix(trimmed, ":") {
			if methodIndent == -1 {
				methodIndent = indent
			}
			if indent == methodIndent {
				method := strings.ToLower(strings.TrimSpace(strings.TrimSuffix(trimmed, ":")))
				if validMethods[method] {
					routes[strings.ToUpper(method)+" "+currentPath] = true
				}
			}
		}
	}
	return routes
}

// TestOpenAPIGeneratedSDKInSync enforces zero drift between docs/api/*.yaml and
// the generated TypeScript SDK contracts in web/shared/generated/*.ts.
func TestOpenAPIGeneratedSDKInSync(t *testing.T) {
	root := repoRoot(t)

	for _, target := range archlint.DefaultOpenAPITargets() {
		t.Run(target.Prefix, func(t *testing.T) {
			specPath := filepath.Join(root, filepath.FromSlash(target.SpecRelPath))
			rawSpec, err := os.ReadFile(specPath)
			if err != nil {
				t.Fatalf("read %s: %v", target.SpecRelPath, err)
			}

			expected, err := archlint.GenerateTypeScriptFromOpenAPI(target.SpecRelPath, rawSpec, target.Prefix)
			if err != nil {
				t.Fatalf("generate TypeScript from %s: %v", target.SpecRelPath, err)
			}

			outPath := filepath.Join(root, filepath.FromSlash(target.OutRelPath))
			actual, err := os.ReadFile(outPath)
			if err != nil {
				t.Fatalf("read generated SDK %s: %v (run: go run ./scripts/gen-openapi-ts.go)", target.OutRelPath, err)
			}

			if !bytes.Equal(actual, expected) {
				t.Errorf("%s is out of sync with %s (%s); run: go run ./scripts/gen-openapi-ts.go",
					target.OutRelPath, target.SpecRelPath, firstLineDiff(actual, expected))
			}
		})
	}
}

func firstLineDiff(actual, expected []byte) string {
	aLines := strings.Split(string(actual), "\n")
	eLines := strings.Split(string(expected), "\n")
	maxLines := len(aLines)
	if len(eLines) > maxLines {
		maxLines = len(eLines)
	}
	for i := 0; i < maxLines; i++ {
		var a, e string
		if i < len(aLines) {
			a = aLines[i]
		}
		if i < len(eLines) {
			e = eLines[i]
		}
		if a != e {
			return "first diff at line " + strconv.Itoa(i+1) + ": got " + strconv.Quote(a) + ", want " + strconv.Quote(e)
		}
	}
	return "byte length mismatch"
}

// TestOutboxWriteBoundaryAndZeroTriggersGuardrail enforces the Wave 2
// application-boundary outbox architecture:
//  1. 0001_baseline.sql must contain zero CREATE TRIGGER statements.
//  2. Production Go code outside blessed write-boundary packages must never
//     issue direct SQL writes (INSERT INTO / UPDATE / DELETE FROM) against the
//     10 Tantivy search-projected tables, preventing silent search_outbox or
//     library_item_counts drift.
func TestOutboxWriteBoundaryAndZeroTriggersGuardrail(t *testing.T) {
	root := repoRoot(t)

	// 1. Baseline migration must contain zero PostgreSQL triggers.
	baselinePath := filepath.Join(root, "internal", "platform", "pg", "migrations", "0001_baseline.sql")
	baselineBytes, err := os.ReadFile(baselinePath)
	if err != nil {
		t.Fatalf("read baseline migration: %v", err)
	}
	createTriggerRe := regexp.MustCompile(`(?i)\bCREATE\s+TRIGGER\b`)
	if loc := createTriggerRe.FindIndex(baselineBytes); loc != nil {
		t.Errorf("internal/platform/pg/migrations/0001_baseline.sql contains CREATE TRIGGER; all triggers must remain replaced by Go transactional outbox helpers")
	}

	// 2. Restrict direct SQL writes to the 10 search-projected tables strictly
	//    to the blessed Go write-boundary packages.
	blessedWriterPkgs := map[string]bool{
		"internal/core/ingest":    true,
		"internal/core/metadata":  true,
		"internal/core/catalog":   true,
		"internal/core/media":     true,
		"internal/platform/backup": true,
		"internal/platform/pg":    true,
	}

	projectedWriteRe := regexp.MustCompile(
		`(?i)\b(?:INSERT\s+INTO|UPDATE|DELETE\s+FROM)\s+(catalog_items|catalog_metadata|catalog_orderings|media_versions|playable_segments|media_assets|media_streams|item_entities|entities|libraries)\b`,
	)

	walkProductionGoFiles(t, root, func(relPath string, fset *token.FileSet, file *ast.File) {
		pkgDir := filepath.ToSlash(filepath.Dir(relPath))
		if blessedWriterPkgs[pkgDir] {
			return
		}

		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			s, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			m := projectedWriteRe.FindStringSubmatch(s)
			if m == nil {
				return true
			}
			// Allow internal/core/catalog/diagnostics strictly for non-projected
			// media_assets.probe_source resets (never version_id/status/duration_ms).
			if pkgDir == "internal/core/catalog/diagnostics" &&
				strings.EqualFold(m[1], "media_assets") &&
				strings.Contains(s, "probe_source") {
				return true
			}
			pos := fset.Position(lit.Pos())
			t.Errorf("%s:%d (%s) writes directly to search-projected table %q outside blessed writer packages; route mutations through blessed transactional outbox repositories",
				relPath, pos.Line, pkgDir, m[1])
			return true
		})
	})

	// 3. Enforce single catalog change stream & single search engine:
	//    TopicCatalogDelta and GOBY_SEARCH_BACKEND dual-engine toggle are retired.
	walkProductionGoFiles(t, root, func(relPath string, fset *token.FileSet, file *ast.File) {
		ast.Inspect(file, func(n ast.Node) bool {
			if ident, ok := n.(*ast.Ident); ok && ident.Name == "TopicCatalogDelta" {
				pos := fset.Position(ident.Pos())
				t.Errorf("%s:%d references retired TopicCatalogDelta; catalog mutations must flow exclusively through search_outbox + TopicCatalogWakeup", relPath, pos.Line)
			}
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				if s, err := strconv.Unquote(lit.Value); err == nil && s == "GOBY_SEARCH_BACKEND" {
					pos := fset.Position(lit.Pos())
					t.Errorf("%s:%d references retired GOBY_SEARCH_BACKEND; Tantivy is the sole production search & multi-facet engine", relPath, pos.Line)
				}
			}
			return true
		})
	})
}

