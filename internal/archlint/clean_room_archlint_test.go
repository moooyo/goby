package archlint_test

import (
	"go/ast"
	"strings"
	"testing"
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
	"internal/webui",
}

func isCleanRoomPkg(pkg string) bool {
	for _, prefix := range cleanRoomTopDirs {
		if pkg == prefix || strings.HasPrefix(pkg, prefix+"/") {
			return true
		}
	}
	return false
}

func isCmdGobyPkg(pkg string) bool {
	return pkg == "cmd/goby" || strings.HasPrefix(pkg, "cmd/goby/")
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

// TestCleanRoomArchitectureGuardrails enforces the RFC v1.2 clean-room rules
// using the shared cached AST scan (loadProdGoFiles):
//   - Pure stdlib-only internal/kernel/*
//   - Edge (api, compat, mediaplane, webui) cannot import SQL/PG
//   - Acyclic core package boundaries (playback pure, playstate != ingest, ingest != metadata scrapers)
//   - Composition root cmd/goby and cmd/goby/internal/... SQL/pgx-free & LOC cap (<=2,000 non-test LOC per package)
//   - Package cohesion budgets (<=40 non-test files, <=12,000 non-test LOC per package)
func TestCleanRoomArchitectureGuardrails(t *testing.T) {
	type pkgStats struct {
		files int
		loc   int
	}
	statsByPkg := make(map[string]*pkgStats)

	for _, pf := range loadProdGoFiles(t) {
		if !isCleanRoomPkg(pf.pkgDir) && !isCmdGobyPkg(pf.pkgDir) {
			continue
		}
		st := statsByPkg[pf.pkgDir]
		if st == nil {
			st = &pkgStats{}
			statsByPkg[pf.pkgDir] = st
		}
		st.files++
		st.loc += pf.lineCount

		for _, spec := range pf.file.Imports {
			imp := strings.Trim(spec.Path.Value, `"`)

			// 1. internal/kernel/* must be pure Go stdlib (+ other internal/kernel/* packages).
			if pf.pkgDir == "internal/kernel" || strings.HasPrefix(pf.pkgDir, "internal/kernel/") {
				if !isStdlibImport(imp) && !strings.HasPrefix(imp, modulePath+"/internal/kernel") {
					t.Errorf("%s (kernel) imports non-stdlib package %q; internal/kernel/* must remain stdlib-only", pf.relPath, imp)
				}
			}

			// 2. Edge layers (api, compat, mediaplane, webui) must never touch SQL or PG drivers.
			if strings.HasPrefix(pf.pkgDir, "internal/api") ||
				strings.HasPrefix(pf.pkgDir, "internal/compat") ||
				pf.pkgDir == "internal/mediaplane" ||
				strings.HasPrefix(pf.pkgDir, "internal/mediaplane/") ||
				pf.pkgDir == "internal/webui" ||
				strings.HasPrefix(pf.pkgDir, "internal/webui/") {
				if imp == "database/sql" ||
					strings.HasPrefix(imp, "github.com/jackc/pgx") ||
					imp == modulePath+"/internal/platform/pg" ||
					strings.HasPrefix(imp, modulePath+"/internal/platform/pg/") {
					t.Errorf("%s (edge) imports database package %q; edge layers must not execute SQL", pf.relPath, imp)
				}
			}

			// 3. Core DAG & hot-plane cold-origin constraints.
			if pf.pkgDir == "internal/core/catalog" || strings.HasPrefix(pf.pkgDir, "internal/core/catalog/") ||
				pf.pkgDir == "internal/core/playstate" || strings.HasPrefix(pf.pkgDir, "internal/core/playstate/") ||
				pf.pkgDir == "internal/core/collections" || strings.HasPrefix(pf.pkgDir, "internal/core/collections/") ||
				pf.pkgDir == "internal/core/identity" || strings.HasPrefix(pf.pkgDir, "internal/core/identity/") ||
				pf.pkgDir == "internal/core/playback" || strings.HasPrefix(pf.pkgDir, "internal/core/playback/") ||
				pf.pkgDir == "internal/api/v1" || strings.HasPrefix(pf.pkgDir, "internal/api/v1/") ||
				pf.pkgDir == "internal/compat/emby" || strings.HasPrefix(pf.pkgDir, "internal/compat/emby/") ||
				pf.relPath == "internal/mediaplane/stage_preview.go" {
				if strings.HasPrefix(imp, modulePath+"/internal/platform/storage") {
					t.Errorf("%s (hot-plane package) imports %q; hot-plane read/control packages must never touch media storage", pf.relPath, imp)
				}
			}
			if pf.pkgDir == "internal/core/playback" || strings.HasPrefix(pf.pkgDir, "internal/core/playback/") {
				if imp == "database/sql" ||
					strings.HasPrefix(imp, "github.com/jackc/pgx") ||
					strings.HasPrefix(imp, modulePath+"/internal/platform/pg") {
					t.Errorf("%s (core/playback) imports DB package %q; core/playback must remain pure decision logic", pf.relPath, imp)
				}
			}
			if pf.pkgDir == "internal/core/playstate" || strings.HasPrefix(pf.pkgDir, "internal/core/playstate/") {
				if strings.HasPrefix(imp, modulePath+"/internal/core/ingest") {
					t.Errorf("%s (core/playstate) imports %q; violates acyclic core DAG", pf.relPath, imp)
				}
			}
			if pf.pkgDir == "internal/core/ingest" || strings.HasPrefix(pf.pkgDir, "internal/core/ingest/") {
				if strings.HasPrefix(imp, modulePath+"/internal/core/metadata") {
					t.Errorf("%s (core/ingest) imports %q; fast scan ingest must remain decoupled from metadata enrichment", pf.relPath, imp)
				}
			}

			// 4a. Composition root cmd/goby and its internal subpackages must never import SQL or pgx drivers directly.
			if isCmdGobyPkg(pf.pkgDir) {
				if imp == "database/sql" || imp == "github.com/jackc/pgx" || strings.HasPrefix(imp, "github.com/jackc/pgx/") {
					t.Errorf("%s (%s) imports %q; composition root must remain SQL/pgx-free", pf.relPath, pf.pkgDir, imp)
				}
			}
		}

		// 4b. Composition root cmd/goby and its internal subpackages must not invoke raw SQL query/exec methods indirectly (e.g. via pg.Pools).
		if isCmdGobyPkg(pf.pkgDir) {
			ast.Inspect(pf.file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || !forbiddenCmdGobySQLCalls[sel.Sel.Name] {
					return true
				}
				pos := pf.fset.Position(sel.Sel.Pos())
				t.Errorf("%s:%d (%s) calls .%s(...); move SQL execution into owning internal/* store packages", pf.relPath, pos.Line, pf.pkgDir, sel.Sel.Name)
				return true
			})
		}
	}

	// 5. Cohesion budgets per clean-room package.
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

	// 6. Permanent composition-root file and LOC caps for cmd/goby and cmd/goby/internal/... subpackages.
	if statsByPkg["cmd/goby"] == nil {
		t.Fatalf("cmd/goby package stats missing from clean-room walk")
	}
	for pkg, st := range statsByPkg {
		if !isCmdGobyPkg(pkg) {
			continue
		}
		if st.files > cleanRoomMaxFilesPerPkg {
			t.Errorf("package %s has %d non-test Go files (max %d); keep cmd/goby packages focused", pkg, st.files, cleanRoomMaxFilesPerPkg)
		}
		if st.loc > cmdGobyMaxLOC {
			t.Errorf("package %s has %d non-test LOC (max %d); keep cmd/goby and its internal subpackages thin", pkg, st.loc, cmdGobyMaxLOC)
		}
	}
}


