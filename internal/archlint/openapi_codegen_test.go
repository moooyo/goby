package archlint_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/archlint"
)

func TestOpenAPICodegenFeaturesAndDeterminism(t *testing.T) {
	sample := []byte(`openapi: 3.1.0
info:
  title: Sample API
  version: 1.0.0
  description: |
    Multi-line block scalar description
    with # hash inside text
paths:
  /sample/users/{userId}/enable:
    post:
      operationId: enableSampleUser
      summary: Re-enable user with 204 void response
      parameters:
        - name: userId
          in: path
          required: true
          schema:
            type: integer
            format: int64
        - name: dry_run
          in: query
          schema:
            type: boolean
      responses:
        '204':
          description: Enabled
        '404':
          description: Missing
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/ErrBody'
  /sample/items:
    post:
      operationId: createSampleItem
      requestBody:
        required: true
        content:
          application/json:
            schema:
              $ref: '#/components/schemas/SampleItem'
      responses:
        '201':
          description: Created
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/SampleItem'
components:
  schemas:
    ErrBody:
      type: object
      required: [error]
      properties:
        error:
          type: object
          required: [code, message]
          properties:
            code:
              type: string
            message:
              type: string
    SampleItem:
      type: object
      required: [id, role]
      properties:
        id:
          type: integer
          format: int64
        role:
          type: string
          enum: [admin, user, ""]
        rating:
          type: integer
          nullable: true
        tags:
          type: array
          items:
            type: string
        labels:
          type: object
          additionalProperties:
            type: string
        extra:
          type: object
`)

	first, err := archlint.GenerateTypeScriptFromOpenAPI("sample.yaml", sample, "Sample")
	if err != nil {
		t.Fatalf("GenerateTypeScriptFromOpenAPI: %v", err)
	}
	second, err := archlint.GenerateTypeScriptFromOpenAPI("sample.yaml", sample, "Sample")
	if err != nil {
		t.Fatalf("GenerateTypeScriptFromOpenAPI second run: %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("generator output is not byte-for-byte deterministic")
	}

	got := string(first)
	mustContain := []string{
		"export interface ErrBody {",
		"code: string;",
		"message: string;",
		"export interface SampleItem {",
		"id: number;",
		"role: 'admin' | 'user' | '';",
		"rating?: number | null;",
		"tags?: string[];",
		"labels?: Record<string, string>;",
		"extra?: Record<string, unknown>;",
		"export interface SampleOperations {",
		"enableSampleUser: {",
		"method: 'POST';",
		"path: '/sample/users/{userId}/enable';",
		"userId: number;",
		"dry_run?: boolean;",
		"204: void;",
		"404: ErrBody;",
		"export interface SampleRoutes {",
		"'POST /sample/users/{userId}/enable': SampleOperations['enableSampleUser'];",
		"'POST /sample/items': SampleOperations['createSampleItem'];",
	}
	for _, needle := range mustContain {
		if !strings.Contains(got, needle) {
			t.Errorf("generated output missing expected snippet %q\n--- output ---\n%s", needle, got)
		}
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
	}
	for _, snippet := range criticalSnippets {
		if !strings.Contains(text, snippet) {
			t.Errorf("adminV1Types.ts missing critical contract %q", snippet)
		}
	}

	// Verify enableUser specifically maps 204 to void so 204-handling regressions cannot recur.
	enableIdx := strings.Index(text, "enableUser: {")
	if enableIdx < 0 {
		t.Fatal("adminV1Types.ts missing enableUser operation")
	}
	enableBlock := text[enableIdx : enableIdx+260]
	if !strings.Contains(enableBlock, "204: void;") {
		t.Errorf("enableUser operation must type 204 as void; got:\n%s", enableBlock)
	}
}
