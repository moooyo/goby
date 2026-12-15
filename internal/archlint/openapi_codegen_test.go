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
        - $ref: '#/components/parameters/RequestIdHeader'
        - $ref: '#/components/parameters/SessionCookie'
      responses:
        '204':
          description: Enabled
        '404':
          $ref: '#/components/responses/NotFoundError'
  /sample/items:
    post:
      operationId: createSampleItem
      requestBody:
        $ref: '#/components/requestBodies/CreateSampleItemBody'
      responses:
        '201':
          description: Created
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/SampleItem'
components:
  parameters:
    RequestIdHeader:
      name: X-Request-Id
      in: header
      required: true
      schema:
        type: string
    SessionCookie:
      name: goby_sid
      in: cookie
      schema:
        type: string
  requestBodies:
    CreateSampleItemBody:
      required: true
      content:
        application/json:
          schema:
            $ref: '#/components/schemas/SampleItem'
  responses:
    NotFoundError:
      description: Missing
      content:
        application/json:
          schema:
            $ref: '#/components/schemas/ErrBody'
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
        strictEmpty:
          type: object
          additionalProperties: false
        extra:
          type: object
        multiScalar:
          type: [string, integer]
        nullableMultiScalar:
          type: [string, integer, "null"]
    ExtendedItem:
      allOf:
        - $ref: '#/components/schemas/SampleItem'
        - type: object
          required: [extended]
          properties:
            extended:
              type: boolean
    ChoicePayload:
      oneOf:
        - $ref: '#/components/schemas/SampleItem'
        - $ref: '#/components/schemas/ErrBody'
    FlexiblePayload:
      anyOf:
        - type: string
        - type: integer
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
		"strictEmpty?: Record<string, never>;",
		"extra?: Record<string, unknown>;",
		"multiScalar?: string | number;",
		"nullableMultiScalar?: string | number | null;",
		"export type ExtendedItem = SampleItem & {\n  extended: boolean;\n};",
		"export type ChoicePayload = SampleItem | ErrBody;",
		"export type FlexiblePayload = string | number;",
		"export interface SampleOperations {",
		"enableSampleUser: {",
		"method: 'POST';",
		"path: '/sample/users/{userId}/enable';",
		"userId: number;",
		"dry_run?: boolean;",
		"headerParams: {\n      'X-Request-Id': string;\n    };",
		"cookieParams: {\n      goby_sid?: string;\n    };",
		"204: void;",
		"404: ErrBody;",
		"requestBody: SampleItem;",
		"export interface SampleRoutes {",
		"'POST /sample/users/{userId}/enable': SampleOperations['enableSampleUser'];",
		"'POST /sample/items': SampleOperations['createSampleItem'];",
		"export const SAMPLE_OPERATION_SPECS = {",
		"enableSampleUser: { method: 'POST', path: '/sample/users/{userId}/enable' },",
		"createSampleItem: { method: 'POST', path: '/sample/items' },",
		"} as const;",
	}
	for _, needle := range mustContain {
		if !strings.Contains(got, needle) {
			t.Errorf("generated output missing expected snippet %q\n--- output ---\n%s", needle, got)
		}
	}
	if strings.Contains(got, "strictEmpty?: Record<string, unknown>;") {
		t.Errorf("additionalProperties: false must not emit Record<string, unknown>\n--- output ---\n%s", got)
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
