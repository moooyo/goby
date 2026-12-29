package archlint_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/archlint"
)

// TestGeneratedAPIContractsInSync regenerates both OpenAPI 3.1.0 JSON specs and
// both TypeScript SDK files in memory directly from the live Go route registries,
// verifying contract invariants (unique operationIds, unique METHOD /path keys,
// path parameter consistency), byte-for-byte determinism, and zero drift with disk.
func TestGeneratedAPIContractsInSync(t *testing.T) {
	root := repoRoot(t)

	for _, target := range archlint.DefaultContractTargets() {
		t.Run(target.Name, func(t *testing.T) {
			reg := target.Registry()
			if err := reg.Validate(); err != nil {
				t.Fatalf("contract validation failed: %v", err)
			}
			if len(reg.Operations()) == 0 {
				t.Fatalf("contract registry %s registered 0 operations", target.Name)
			}

			// 1. OpenAPI 3.1.0 JSON determinism & disk parity.
			oa1, err := reg.EmitOpenAPIJSON()
			if err != nil {
				t.Fatalf("EmitOpenAPIJSON: %v", err)
			}
			oa2, err := reg.EmitOpenAPIJSON()
			if err != nil {
				t.Fatalf("EmitOpenAPIJSON second run: %v", err)
			}
			if !bytes.Equal(oa1, oa2) {
				t.Fatal("EmitOpenAPIJSON is not byte-for-byte deterministic")
			}
			var parsed map[string]any
			if err := json.Unmarshal(oa1, &parsed); err != nil {
				t.Fatalf("generated OpenAPI JSON invalid: %v", err)
			}
			if parsed["openapi"] != "3.1.0" {
				t.Fatalf("openapi version = %v, want 3.1.0", parsed["openapi"])
			}

			oaPath := filepath.Join(root, filepath.FromSlash(target.OpenAPIRelPath))
			actualOA, err := os.ReadFile(oaPath)
			if err != nil {
				t.Fatalf("read %s: %v (run: go run ./scripts/gen-openapi-ts.go)", target.OpenAPIRelPath, err)
			}
			if !bytes.Equal(actualOA, oa1) {
				t.Errorf("%s is out of sync with live Go registry (%s); run: go run ./scripts/gen-openapi-ts.go",
					target.OpenAPIRelPath, firstLineDiff(actualOA, oa1))
			}

			// 2. TypeScript SDK determinism & disk parity.
			ts1, err := reg.EmitTypeScriptSDK(target.Prefix, target.OpenAPIRelPath)
			if err != nil {
				t.Fatalf("EmitTypeScriptSDK: %v", err)
			}
			ts2, err := reg.EmitTypeScriptSDK(target.Prefix, target.OpenAPIRelPath)
			if err != nil {
				t.Fatalf("EmitTypeScriptSDK second run: %v", err)
			}
			if !bytes.Equal(ts1, ts2) {
				t.Fatal("EmitTypeScriptSDK is not byte-for-byte deterministic")
			}

			tsPath := filepath.Join(root, filepath.FromSlash(target.TSRelPath))
			actualTS, err := os.ReadFile(tsPath)
			if err != nil {
				t.Fatalf("read %s: %v (run: go run ./scripts/gen-openapi-ts.go)", target.TSRelPath, err)
			}
			if !bytes.Equal(actualTS, ts1) {
				t.Errorf("%s is out of sync with live Go registry (%s); run: go run ./scripts/gen-openapi-ts.go",
					target.TSRelPath, firstLineDiff(actualTS, ts1))
			}
		})
	}
}

func TestOpenAPIGeneratedAdminContractsCoverCriticalOps(t *testing.T) {
	root := repoRoot(t)
	adminTS, err := os.ReadFile(filepath.Join(root, "web", "shared", "generated", "adminV1Types.ts"))
	if err != nil {
		t.Fatalf("read adminV1Types.ts: %v", err)
	}
	text := string(adminTS)
	criticalSnippets := []string{
		"export interface MergeItemsRequest {",
		"export interface MergeItemsResult {",
		"export interface SplitVersionRequest {",
		"export interface SplitVersionResult {",
		"export interface WebhookIngestRequest {",
		"export interface WebhookIngestResponse {",
		"'POST /admin/v1/users/{userId}/enable': AdminV1Operations['enableUser'];",
		"'POST /admin/v1/items/merge': AdminV1Operations['mergeCatalogItems'];",
		"'POST /admin/v1/items/{itemId}/split': AdminV1Operations['splitCatalogItemVersion'];",
		"'POST /admin/v1/webhooks/ingest': AdminV1Operations['webhookIngest'];",
		"export const ADMIN_V1_OPERATION_SPECS = {",
		"enableUser: { method: 'POST', path: '/admin/v1/users/{userId}/enable' },",
		"mergeCatalogItems: { method: 'POST', path: '/admin/v1/items/merge' },",
		"splitCatalogItemVersion: { method: 'POST', path: '/admin/v1/items/{itemId}/split' },",
		"webhookIngest: { method: 'POST', path: '/admin/v1/webhooks/ingest' },",
	}
	for _, snippet := range criticalSnippets {
		if !strings.Contains(text, snippet) {
			t.Errorf("adminV1Types.ts missing critical contract %q", snippet)
		}
	}

	enableIdx := strings.Index(text, "enableUser: {")
	if enableIdx < 0 {
		t.Fatal("adminV1Types.ts missing enableUser operation")
	}
	enableBlock := text[enableIdx : enableIdx+260]
	if !strings.Contains(enableBlock, "204: void;") {
		t.Errorf("enableUser operation must type 204 as void; got:\n%s", enableBlock)
	}
}

func TestOpenAPIGeneratedV1ContractsResolveAllOf(t *testing.T) {
	root := repoRoot(t)
	v1TS, err := os.ReadFile(filepath.Join(root, "web", "shared", "generated", "v1Types.ts"))
	if err != nil {
		t.Fatalf("read v1Types.ts: %v", err)
	}
	text := string(v1TS)
	if strings.Contains(text, "export type CollectionDetail = unknown;") {
		t.Fatal("v1Types.ts degraded CollectionDetail allOf schema to unknown")
	}
	if !strings.Contains(text, "export type CollectionDetail = Collection & {") {
		t.Fatal("v1Types.ts missing intersection type for CollectionDetail")
	}
	for _, needle := range []string{
		"export const V1_OPERATION_SPECS = {",
		"loginNative: { method: 'POST', path: '/api/v1/auth/login' },",
		"browseLibrary: { method: 'GET', path: '/api/v1/libraries/{libraryId}/items' },",
		"createPlaybackSession: { method: 'POST', path: '/api/v1/playback/sessions' },",
	} {
		if !strings.Contains(text, needle) {
			t.Errorf("v1Types.ts missing expected operation spec snippet %q", needle)
		}
	}
}

// TestColdOriginRouteAllowlist ensures every /api/v1 and /admin/v1 route runs
// with storage.WithColdOriginDenied by default, and only explicitly reviewed
// playback-boundary operations may set OpMeta.AllowColdOrigin = true.
func TestColdOriginRouteAllowlist(t *testing.T) {
	allowed := map[string]bool{
		"v1:createPlaybackSession": true,
	}
	seen := make(map[string]bool)
	for _, target := range archlint.DefaultContractTargets() {
		reg := target.Registry()
		for _, op := range reg.Operations() {
			if !op.AllowColdOrigin {
				continue
			}
			key := target.Name + ":" + op.OperationID
			seen[key] = true
			if !allowed[key] {
				t.Errorf("route %s (%s %s) sets AllowColdOrigin=true outside the cold-origin allowlist", key, op.Method, op.Path)
			}
		}
	}
	for key := range allowed {
		if !seen[key] {
			t.Errorf("expected allowlisted playback route %s to set AllowColdOrigin=true", key)
		}
	}
}

func firstLineDiff(actual, expected []byte) string {
	aLines := strings.Split(string(actual), "\n")
	eLines := strings.Split(string(expected), "\n")
	maxLines := max(len(aLines), len(eLines))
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
