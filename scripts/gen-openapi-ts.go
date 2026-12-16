//go:build ignore

// Code-first Go Registry -> OpenAPI 3.1.0 JSON + TypeScript SDK generator.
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

	for _, target := range archlint.DefaultContractTargets() {
		reg := target.Registry()
		if err := reg.Validate(); err != nil {
			fmt.Fprintf(os.Stderr, "gen-openapi-ts: validate %s: %v\n", target.Name, err)
			os.Exit(1)
		}

		openAPIBytes, err := reg.EmitOpenAPIJSON()
		if err != nil {
			fmt.Fprintf(os.Stderr, "gen-openapi-ts: emit %s: %v\n", target.OpenAPIRelPath, err)
			os.Exit(1)
		}
		writeGenerated(root, target.OpenAPIRelPath, openAPIBytes)

		tsBytes, err := reg.EmitTypeScriptSDK(target.Prefix, target.OpenAPIRelPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "gen-openapi-ts: emit %s: %v\n", target.TSRelPath, err)
			os.Exit(1)
		}
		writeGenerated(root, target.TSRelPath, tsBytes)
	}
}

func writeGenerated(root, relPath string, data []byte) {
	outPath := filepath.Join(root, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "gen-openapi-ts: mkdir %s: %v\n", filepath.Dir(relPath), err)
		os.Exit(1)
	}
	if err := os.WriteFile(outPath, data, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "gen-openapi-ts: write %s: %v\n", relPath, err)
		os.Exit(1)
	}
	fmt.Printf("generated %s (%d bytes)\n", relPath, len(data))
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
