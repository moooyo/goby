package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/library"
)

func rootRelocationRequestForTest(method, path, query, body, contentType string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.URL.RawQuery = query
	r.Header.Set("Content-Type", contentType)
	return r.WithContext(context.WithValue(r.Context(), requestIDKey, "root-binding-request-id"))
}

func TestNativeRootRelocationProjections(t *testing.T) {
	preview := library.LibraryRootRelocationPreview{
		RootID:                  "root-1",
		LibraryID:               "lib-1",
		Revision:                "9007199254740993",
		LibraryRevision:         "12",
		CurrentPath:             "/mnt/nas1/movies",
		NewPath:                 "/mnt/nas2/movies",
		NewAllowedPath:          "/mnt/nas2",
		NewRelativePath:         "movies",
		ItemCount:               10,
		ImageCount:              20,
		SubtitleCount:           5,
		DetachedSubtitleCount:   2,
		DetachedMetadataEnabled: true,
		Busy:                    false,
	}
	wantPreview := map[string]any{
		"RootId":                  "root-1",
		"LibraryId":               "lib-1",
		"Revision":                "9007199254740993",
		"LibraryRevision":         "12",
		"CurrentPath":             "/mnt/nas1/movies",
		"NewPath":                 "/mnt/nas2/movies",
		"NewAllowedPath":          "/mnt/nas2",
		"NewRelativePath":         "movies",
		"ItemCount":               float64(10),
		"ImageCount":              float64(20),
		"SubtitleCount":           float64(5),
		"DetachedSubtitleCount":   float64(2),
		"DetachedMetadataEnabled": true,
		"OverlappingLibraries":    []any{},
		"Busy":                    false,
	}
	if got := rootBindingJSONForTest(t, nativeRootRelocationPreview(preview)); !reflect.DeepEqual(got, wantPreview) {
		t.Fatalf("relocation preview DTO mismatch:\ngot:  %#v\nwant: %#v", got, wantPreview)
	}

	result := library.LibraryRootRelocationResult{
		Root: library.RegisteredRootInfo{
			RootID: "root-1", LibraryID: "lib-1", Path: "/mnt/nas2/movies",
			AllowedPath: "/mnt/nas2", RelativePath: "movies", Revision: "9007199254740994",
		},
		LibraryRevision:         "13",
		PreviousPath:            "/mnt/nas1/movies",
		RemappedItems:           10,
		PreservedItems:          10,
		DetachedMetadataEnabled: true,
	}
	wantResult := map[string]any{
		"Root": map[string]any{
			"Id": "root-1", "LibraryId": "lib-1", "Path": "/mnt/nas2/movies",
			"AllowedPath": "/mnt/nas2", "RelativePath": "movies", "Revision": "9007199254740994",
		},
		"LibraryRevision":         "13",
		"PreviousPath":            "/mnt/nas1/movies",
		"RemappedItems":           float64(10),
		"PreservedItems":          float64(10),
		"DetachedMetadataEnabled": true,
	}
	if got := rootBindingJSONForTest(t, nativeRootRelocationResult(result)); !reflect.DeepEqual(got, wantResult) {
		t.Fatalf("relocation result DTO mismatch:\ngot:  %#v\nwant: %#v", got, wantResult)
	}
}

func TestDecodeRootRelocationRequestsValidation(t *testing.T) {
	previewURL := "/admin/v1/libraries/lib/roots/root/relocate/preview"
	relocateURL := "/admin/v1/libraries/lib/roots/root/relocate"

	t.Run("preview rejects query parameters", func(t *testing.T) {
		w := httptest.NewRecorder()
		r := rootRelocationRequestForTest(http.MethodPost, previewURL, "extra=1", `{"Path":"/mnt/nas2"}`, "application/json")
		if _, ok := decodeRootRelocationPreview(w, r); ok {
			t.Fatal("expected query parameter rejection")
		}
		assertRootBindingHTTPError(t, w, http.StatusBadRequest, "invalid_input")
	})

	t.Run("preview rejects non-json content type", func(t *testing.T) {
		w := httptest.NewRecorder()
		r := rootRelocationRequestForTest(http.MethodPost, previewURL, "", `{"Path":"/mnt/nas2"}`, "text/plain")
		if _, ok := decodeRootRelocationPreview(w, r); ok {
			t.Fatal("expected unsupported media type rejection")
		}
		assertRootBindingHTTPError(t, w, http.StatusUnsupportedMediaType, "unsupported_media_type")
	})

	t.Run("preview rejects unknown fields", func(t *testing.T) {
		w := httptest.NewRecorder()
		r := rootRelocationRequestForTest(http.MethodPost, previewURL, "", `{"Path":"/mnt/nas2","Extra":true}`, "application/json")
		if _, ok := decodeRootRelocationPreview(w, r); ok {
			t.Fatal("expected unknown field rejection")
		}
		assertRootBindingHTTPError(t, w, http.StatusBadRequest, "invalid_input")
	})

	t.Run("relocate accepts valid payload without optional Scan", func(t *testing.T) {
		w := httptest.NewRecorder()
		r := rootRelocationRequestForTest(http.MethodPost, relocateURL, "", `{"Revision":"2","NewPath":"/mnt/nas2/movies"}`, "application/json")
		input, scan, ok := decodeRootRelocationInput(w, r)
		if !ok || scan || input.Revision != "2" || input.NewPath != "/mnt/nas2/movies" {
			t.Fatalf("unexpected decoded relocation input without Scan: %+v scan=%t ok=%t", input, scan, ok)
		}
	})

	t.Run("relocate accepts valid payload with optional Scan", func(t *testing.T) {
		w := httptest.NewRecorder()
		r := rootRelocationRequestForTest(http.MethodPost, relocateURL, "", `{"Revision":"2","NewPath":"/mnt/nas2/movies","Scan":true}`, "application/json")
		input, scan, ok := decodeRootRelocationInput(w, r)
		if !ok || !scan || input.Revision != "2" || input.NewPath != "/mnt/nas2/movies" {
			t.Fatalf("unexpected decoded relocation input: %+v scan=%t ok=%t", input, scan, ok)
		}
	})

	t.Run("relocate rejects missing fields", func(t *testing.T) {
		w := httptest.NewRecorder()
		r := rootRelocationRequestForTest(http.MethodPost, relocateURL, "", `{"Revision":"","NewPath":""}`, "application/json")
		if _, _, ok := decodeRootRelocationInput(w, r); ok {
			t.Fatal("expected missing fields rejection")
		}
		assertRootBindingHTTPError(t, w, http.StatusBadRequest, "invalid_input")
	})
}
