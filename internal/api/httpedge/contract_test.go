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
