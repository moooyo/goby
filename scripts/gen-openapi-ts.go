//go:build ignore

// Zero-dependency OpenAPI 3.1 -> TypeScript SDK generator.
// Run from anywhere inside the repository:
//
//	go run ./scripts/gen-openapi-ts.go
package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/moooyo/goby/internal/archlint"
)

func main() {
	root, err := findRepoRoot()
	if err != nil {
		fmt.Fprintf(os.Stderr, "gen-openapi-ts: %v\n", err)
		os.Exit(1)
	}

	for _, target := range archlint.DefaultOpenAPITargets() {
		specPath := filepath.Join(root, filepath.FromSlash(target.SpecRelPath))
		raw, err := os.ReadFile(specPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "gen-openapi-ts: read %s: %v\n", target.SpecRelPath, err)
			os.Exit(1)
		}

		out, err := archlint.GenerateTypeScriptFromOpenAPI(target.SpecRelPath, raw, target.Prefix)
		if err != nil {
			fmt.Fprintf(os.Stderr, "gen-openapi-ts: generate %s: %v\n", target.OutRelPath, err)
			os.Exit(1)
		}

		outPath := filepath.Join(root, filepath.FromSlash(target.OutRelPath))
		if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
			fmt.Fprintf(os.Stderr, "gen-openapi-ts: mkdir %s: %v\n", filepath.Dir(target.OutRelPath), err)
			os.Exit(1)
		}
		if err := os.WriteFile(outPath, out, 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "gen-openapi-ts: write %s: %v\n", target.OutRelPath, err)
			os.Exit(1)
		}
		fmt.Printf("generated %s (%d bytes)\n", target.OutRelPath, len(out))
	}
}

func findRepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("could not locate repository root containing go.mod")
		}
		dir = parent
	}
}
