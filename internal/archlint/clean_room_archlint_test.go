package archlint_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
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
	roots = append(roots, "cmd/goby")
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


