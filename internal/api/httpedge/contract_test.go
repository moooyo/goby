package httpedge

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type sampleRole string

type sampleBase struct {
	ID        int64      `json:"id"`
	Role      sampleRole `json:"role"`
	Rating    *int       `json:"rating,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
}

type sampleDetail struct {
	sampleBase
	Tags   []string       `json:"tags,omitempty"`
	Labels map[string]any `json:"labels,omitempty"`
}

type sampleCreateReq struct {
	Title string `json:"title"`
}

func TestRegistryOpenAPIAndTypeScriptDeterminism(t *testing.T) {
	reg := NewRegistry(APIInfo{
		Title:       "Sample API",
		Version:     "1.0.0",
		Description: "Test API",
	})
	reg.RenameType(sampleBase{}, "SampleBase")
	reg.RenameType(sampleDetail{}, "SampleDetail")
	reg.RenameType(sampleCreateReq{}, "SampleCreateRequest")
	reg.RegisterEnum(sampleRole(""), "SampleRole", "admin", "user")
	reg.RegisterFieldOverride(sampleBase{}, "rating", FieldOverride{Nullable: true})

	HandleJSON(reg, OpMeta{
		OperationID:   "createSample",
		Method:        http.MethodPost,
		Path:          "/sample/items/{itemId}",
		Summary:       "Create sample item",
		Auth:          AuthBearer,
		PathParams:    []ParamSpec{{Name: "itemId", Type: "integer", Format: "int64", Required: true}},
		QueryParams:   []ParamSpec{{Name: "tag", Type: "string", MultiValue: true}},
		SuccessStatus: http.StatusCreated,
	}, func(_ http.ResponseWriter, _ *http.Request, req sampleCreateReq) (sampleDetail, error) {
		return sampleDetail{
			sampleBase: sampleBase{ID: 7, Role: "admin"},
			Tags:       []string{req.Title},
		}, nil
	})
	reg.Handle(OpMeta{
		OperationID: "deleteSample",
		Method:      http.MethodDelete,
		Path:        "/sample/items/{itemId}",
		Auth:        AuthAdmin,
		PathParams:  []ParamSpec{{Name: "itemId", Type: "integer", Format: "int64", Required: true}},
		Responses: []ResponseSpec{
			{Status: http.StatusNoContent},
			{Status: http.StatusNotFound, Body: ErrorEnvelope{}},
		},
	}, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	// Verify OpMeta.Auth is automatically enforced on registered routes when no
	// valid identity/token is provided, and that AuthPublic routes execute directly.
	unauthRec := httptest.NewRecorder()
	unauthReq := httptest.NewRequest(http.MethodPost, "/sample/items/7", strings.NewReader(`{"title":"hello"}`))
	reg.Handler().ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("AuthBearer without identity status=%d, want 503", unauthRec.Code)
	}

	HandleJSON(reg, OpMeta{
		OperationID:   "createPublicSample",
		Method:        http.MethodPost,
		Path:          "/sample/public/{itemId}",
		Summary:       "Create public sample item",
		Auth:          AuthPublic,
		PathParams:    []ParamSpec{{Name: "itemId", Type: "integer", Format: "int64", Required: true}},
		SuccessStatus: http.StatusCreated,
	}, func(_ http.ResponseWriter, _ *http.Request, req sampleCreateReq) (sampleDetail, error) {
		return sampleDetail{
			sampleBase: sampleBase{ID: 7, Role: "admin"},
			Tags:       []string{req.Title},
		}, nil
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/sample/public/7", strings.NewReader(`{"title":"hello"}`))
	reg.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("HandleJSON status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Verify deterministic OpenAPI 3.1 JSON emission.
	oa1, err := reg.EmitOpenAPIJSON()
	if err != nil {
		t.Fatalf("EmitOpenAPIJSON: %v", err)
	}
	oa2, err := reg.EmitOpenAPIJSON()
	if err != nil {
		t.Fatalf("EmitOpenAPIJSON second run: %v", err)
	}
	if !bytes.Equal(oa1, oa2) {
		t.Fatal("EmitOpenAPIJSON output is not deterministic")
	}
	var parsed map[string]any
	if err := json.Unmarshal(oa1, &parsed); err != nil {
		t.Fatalf("OpenAPI JSON invalid: %v", err)
	}
	if parsed["openapi"] != "3.1.0" {
		t.Fatalf("openapi version = %v, want 3.1.0", parsed["openapi"])
	}

	// Verify deterministic TypeScript SDK emission.
	ts1, err := reg.EmitTypeScriptSDK("Sample", "test")
	if err != nil {
		t.Fatalf("EmitTypeScriptSDK: %v", err)
	}
	ts2, err := reg.EmitTypeScriptSDK("Sample", "test")
	if err != nil {
		t.Fatalf("EmitTypeScriptSDK second run: %v", err)
	}
	if !bytes.Equal(ts1, ts2) {
		t.Fatal("EmitTypeScriptSDK output is not deterministic")
	}
	got := string(ts1)
	for _, want := range []string{
		"export type SampleRole = 'admin' | 'user';",
		"export interface SampleBase {",
		"rating?: number | null;",
		"export type SampleDetail = SampleBase & {",
		"tag?: string | string[];",
		"201: SampleDetail;",
		"204: void;",
		"404: ErrorEnvelope;",
		"export const SAMPLE_OPERATION_SPECS = {",
		"createSample: { method: 'POST', path: '/sample/items/{itemId}' },",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("TypeScript output missing %q\n%s", want, got)
		}
	}
}

func TestRegistryValidateCatchesErrors(t *testing.T) {
	reg := NewRegistry(APIInfo{Title: "Bad", Version: "1.0.0"})
	reg.Handle(OpMeta{
		OperationID: "missingParam",
		Method:      http.MethodGet,
		Path:        "/items/{itemId}",
	}, nil)
	if err := reg.Validate(); err == nil {
		t.Fatal("expected Validate error for missing pathParam")
	}
}

func TestOpMetaMaxBodyBytesAndBinaryRequestBody(t *testing.T) {
	reg := NewRegistry(APIInfo{Title: "Limit Test", Version: "1.0.0"})
	HandleJSON(reg, OpMeta{
		OperationID:  "uploadSmall",
		Method:       http.MethodPost,
		Path:         "/upload",
		Auth:         AuthPublic,
		MaxBodyBytes: 64,
	}, func(_ http.ResponseWriter, _ *http.Request, req sampleCreateReq) (sampleCreateReq, error) {
		return req, nil
	})
	reg.Handle(OpMeta{
		OperationID:        "importXml",
		Method:             http.MethodPost,
		Path:               "/import",
		Auth:               AuthPublic,
		RequestBody:        BinaryBody{},
		RequestContentType: "application/xml",
		Responses:          []ResponseSpec{{Status: http.StatusOK, Body: sampleCreateReq{}}},
	}, nil)

	// Within custom MaxBodyBytes -> 200 OK.
	okRec := httptest.NewRecorder()
	okReq := httptest.NewRequest(http.MethodPost, "/upload", strings.NewReader(`{"title":"ok"}`))
	reg.Handler().ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("within limit status=%d, want 200", okRec.Code)
	}

	// Exceeding custom MaxBodyBytes -> 413 Request Entity Too Large.
	bigBody := `{"title":"` + strings.Repeat("a", 128) + `"}`
	bigRec := httptest.NewRecorder()
	bigReq := httptest.NewRequest(http.MethodPost, "/upload", strings.NewReader(bigBody))
	reg.Handler().ServeHTTP(bigRec, bigReq)
	if bigRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("over limit status=%d, want 413", bigRec.Code)
	}

	oa, err := reg.EmitOpenAPIJSON()
	if err != nil {
		t.Fatalf("EmitOpenAPIJSON: %v", err)
	}
	if !strings.Contains(string(oa), `"application/xml"`) || !strings.Contains(string(oa), `"format": "binary"`) {
		t.Fatalf("expected binary application/xml requestBody in OpenAPI:\n%s", oa)
	}
	ts, err := reg.EmitTypeScriptSDK("Limit", "test")
	if err != nil {
		t.Fatalf("EmitTypeScriptSDK: %v", err)
	}
	if !strings.Contains(string(ts), "requestBody: unknown;") {
		t.Fatalf("expected requestBody: unknown in TS SDK:\n%s", ts)
	}
}

func TestJSONStringTagEmitsStringSchemaAndTypeScript(t *testing.T) {
	type stringEncodedDTO struct {
		PlaybackID int64  `json:"playback_id,string,omitempty"`
		Count      int    `json:"count,string"`
		PlainID    int64  `json:"plain_id"`
		Flag       *bool  `json:"flag,string,omitempty"`
	}
	reg := NewRegistry(APIInfo{Title: "String Tag Test", Version: "1.0.0"})
	reg.RenameType(stringEncodedDTO{}, "StringEncodedDTO")
	reg.RegisterFieldOverride(stringEncodedDTO{}, "flag", FieldOverride{Nullable: true})
	reg.RegisterSchema(stringEncodedDTO{})

	oaBytes, err := reg.EmitOpenAPIJSON()
	if err != nil {
		t.Fatalf("EmitOpenAPIJSON: %v", err)
	}
	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]map[string]any `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(oaBytes, &doc); err != nil {
		t.Fatalf("unmarshal OpenAPI: %v", err)
	}
	props := doc.Components.Schemas["StringEncodedDTO"].Properties
	if got := props["playback_id"]["type"]; got != "string" {
		t.Fatalf("playback_id OpenAPI type = %v, want string", got)
	}
	if _, hasFormat := props["playback_id"]["format"]; hasFormat {
		t.Fatalf("playback_id should not have int64 format when ,string encoded: %v", props["playback_id"])
	}
	if got := props["count"]["type"]; got != "string" {
		t.Fatalf("count OpenAPI type = %v, want string", got)
	}
	if got := props["plain_id"]["type"]; got != "integer" {
		t.Fatalf("plain_id OpenAPI type = %v, want integer", got)
	}

	tsBytes, err := reg.EmitTypeScriptSDK("StrTag", "test")
	if err != nil {
		t.Fatalf("EmitTypeScriptSDK: %v", err)
	}
	tsStr := string(tsBytes)
	for _, want := range []string{
		"playback_id?: string;",
		"count: string;",
		"plain_id: number;",
		"flag?: string | null;",
	} {
		if !strings.Contains(tsStr, want) {
			t.Errorf("TypeScript output missing %q:\n%s", want, tsStr)
		}
	}
}

func TestOpenAPIFieldOverrideNullableAllTypes(t *testing.T) {
	type inlineStatus string
	type nestedStruct struct {
		Value string `json:"value"`
	}
	type nullableAllDTO struct {
		NamedEnum   sampleRole        `json:"named_enum,omitempty"`
		InlineEnum  inlineStatus      `json:"inline_enum,omitempty"`
		When        *time.Time        `json:"when,omitempty"`
		Raw         json.RawMessage   `json:"raw,omitempty"`
		Tags        []string          `json:"tags,omitempty"`
		AnyMap      map[string]any    `json:"any_map,omitempty"`
		TypedMap    map[string]int    `json:"typed_map,omitempty"`
		Nested      *nestedStruct     `json:"nested,omitempty"`
	}

	reg := NewRegistry(APIInfo{Title: "Nullable Test", Version: "1.0.0"})
	reg.RenameType(nestedStruct{}, "NestedStruct")
	reg.RenameType(nullableAllDTO{}, "NullableAllDTO")
	reg.RegisterEnum(sampleRole(""), "SampleRole", "admin", "user")
	reg.RegisterEnum(inlineStatus(""), "", "open", "closed")
	for _, field := range []string{"named_enum", "inline_enum", "when", "raw", "tags", "any_map", "typed_map", "nested"} {
		reg.RegisterFieldOverride(nullableAllDTO{}, field, FieldOverride{Nullable: true})
	}
	reg.RegisterSchema(nullableAllDTO{})

	oaBytes, err := reg.EmitOpenAPIJSON()
	if err != nil {
		t.Fatalf("EmitOpenAPIJSON: %v", err)
	}
	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]map[string]any `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(oaBytes, &doc); err != nil {
		t.Fatalf("unmarshal OpenAPI: %v", err)
	}
	props := doc.Components.Schemas["NullableAllDTO"].Properties

	checkTypePair := func(field, wantBase string) {
		t.Helper()
		rawType, ok := props[field]["type"].([]any)
		if !ok || len(rawType) != 2 || rawType[0] != wantBase || rawType[1] != "null" {
			t.Errorf("%s type = %#v, want [%q, \"null\"]", field, props[field]["type"], wantBase)
		}
	}
	checkAnyOfRef := func(field, wantRef string) {
		t.Helper()
		anyOf, ok := props[field]["anyOf"].([]any)
		if !ok || len(anyOf) != 2 {
			t.Fatalf("%s anyOf = %#v, want 2-element [$ref, null]", field, props[field]["anyOf"])
		}
		first, _ := anyOf[0].(map[string]any)
		second, _ := anyOf[1].(map[string]any)
		if first["$ref"] != wantRef || second["type"] != "null" {
			t.Errorf("%s anyOf = %#v, want [$ref=%q, type=null]", field, anyOf, wantRef)
		}
	}

	checkAnyOfRef("named_enum", "#/components/schemas/SampleRole")
	checkTypePair("inline_enum", "string")
	checkTypePair("when", "string")
	if props["when"]["format"] != "date-time" {
		t.Errorf("when format = %#v, want date-time", props["when"]["format"])
	}
	checkTypePair("raw", "object")
	checkTypePair("tags", "array")
	checkTypePair("any_map", "object")
	checkTypePair("typed_map", "object")
	checkAnyOfRef("nested", "#/components/schemas/NestedStruct")

	tsBytes, err := reg.EmitTypeScriptSDK("Nullable", "test")
	if err != nil {
		t.Fatalf("EmitTypeScriptSDK: %v", err)
	}
	tsStr := string(tsBytes)
	for _, want := range []string{
		"named_enum?: SampleRole | null;",
		"inline_enum?: 'open' | 'closed' | null;",
		"when?: string | null;",
		"raw?: Record<string, unknown> | null;",
		"tags?: string[] | null;",
		"any_map?: Record<string, unknown> | null;",
		"typed_map?: Record<string, number> | null;",
		"nested?: NestedStruct | null;",
	} {
		if !strings.Contains(tsStr, want) {
			t.Errorf("TypeScript output missing %q:\n%s", want, tsStr)
		}
	}
}

