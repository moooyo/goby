package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/moooyo/goby/internal/diagnostics"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/providerext"
)

const maxProviderExtensionBodyBytes = 64 << 10

type providerExtensionHandlers struct {
	registry   *providerext.Registry
	checkAdmin func(context.Context, identity.Principal) error
}

func newProviderExtensionHandlers(registry *providerext.Registry, checkAdmin func(context.Context, identity.Principal) error) *providerExtensionHandlers {
	if registry == nil {
		registry = providerext.NewRegistry()
	}
	return &providerExtensionHandlers{
		registry:   registry,
		checkAdmin: checkAdmin,
	}
}

func registerProviderExtensionMux(mux *http.ServeMux, wrap func(http.HandlerFunc) http.HandlerFunc, h *providerExtensionHandlers) {
	apply := func(handler http.HandlerFunc) http.HandlerFunc {
		if wrap != nil {
			handler = wrap(handler)
		}
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Pragma", "no-cache")
			handler(w, r)
		}
	}
	mux.HandleFunc("GET /admin/v1/providers/extensions", apply(h.listExtensions))
	mux.HandleFunc("POST /admin/v1/providers/extensions/validate", apply(h.validateExtension))
	mux.HandleFunc("POST /admin/v1/providers/extensions", apply(h.createExtension))
	mux.HandleFunc("DELETE /admin/v1/providers/extensions/{id}", apply(h.deleteExtension))
}

func (s *Server) registerProviderExtensionRoutes(mux *http.ServeMux, registry *providerext.Registry) {
	h := newProviderExtensionHandlers(registry, func(ctx context.Context, principal identity.Principal) error {
		return s.checkObservabilityAdministrator(ctx, principal, identity.AdministratorNative)
	})
	registerProviderExtensionMux(mux, s.requireAdmin, h)
}

type providerExtensionListResponse struct {
	Items         []providerext.ManifestSummary `json:"Items"`
	MaxExtensions int                           `json:"MaxExtensions"`
}

type providerExtensionValidateResponse struct {
	Valid   bool                        `json:"Valid"`
	Summary providerext.ManifestSummary `json:"Summary"`
}

type providerExtensionCreateRequest struct {
	Manifest json.RawMessage   `json:"Manifest"`
	Secrets  map[string]string `json:"Secrets,omitempty"`
}

func (h *providerExtensionHandlers) authorize(w http.ResponseWriter, r *http.Request) bool {
	principal, ok := r.Context().Value(principalKey).(identity.Principal)
	if !ok || principal.User.ID == "" {
		apiError(w, r, http.StatusUnauthorized, "authentication_required", "Sign in as an administrator.")
		return false
	}
	if !principal.User.IsAdministrator {
		apiError(w, r, http.StatusForbidden, "administrator_required", "Administrator access is required.")
		return false
	}
	if h.checkAdmin != nil {
		if err := h.checkAdmin(r.Context(), principal); err != nil {
			writeProviderExtensionAuthError(w, r, err)
			return false
		}
	}
	return true
}

func writeProviderExtensionAuthError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case isRequestCanceled(r, err):
	case isIdentityAuthError(err):
		apiError(w, r, http.StatusUnauthorized, "invalid_credentials", "The credentials are invalid or no longer active.")
	case errors.Is(err, identity.ErrClientSessionForbidden):
		apiError(w, r, http.StatusForbidden, "administrator_required", "Administrator access is required.")
	case errors.Is(err, diagnostics.ErrUnavailable), errors.Is(err, identity.ErrAdministratorReadUnavailable), errors.Is(err, context.DeadlineExceeded):
		apiError(w, r, http.StatusServiceUnavailable, "provider_extensions_unavailable", "Administrator authority could not be verified.")
	default:
		apiError(w, r, http.StatusInternalServerError, "internal_error", "Administrator authority could not be verified.")
	}
}

func (h *providerExtensionHandlers) listExtensions(w http.ResponseWriter, r *http.Request) {
	if !adminMetadataNoQuery(w, r) || !h.authorize(w, r) {
		return
	}
	jsonResponse(w, http.StatusOK, providerExtensionListResponse{
		Items:         h.registry.List(),
		MaxExtensions: providerext.MaxRegisteredExtensions,
	})
}

func (h *providerExtensionHandlers) validateExtension(w http.ResponseWriter, r *http.Request) {
	if !adminMetadataNoQuery(w, r) || !h.authorize(w, r) {
		return
	}
	data, ok := readStrictProviderExtensionJSON(w, r)
	if !ok {
		return
	}

	rawManifest := data
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(data, &probe); err == nil {
		if _, hasEnvelope := probe["Manifest"]; hasEnvelope {
			var envelope struct {
				Manifest json.RawMessage `json:"Manifest"`
			}
			dec := json.NewDecoder(bytes.NewReader(data))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&envelope); err != nil {
				apiError(w, r, http.StatusBadRequest, "invalid_input", "Check the provider extension validation payload.")
				return
			}
			trimmed := bytes.TrimSpace(envelope.Manifest)
			if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
				writeInvalidManifestError(w, r, &providerext.ValidationError{Field: "manifest", Message: "manifest payload is required"})
				return
			}
			rawManifest = trimmed
		}
	}

	manifest, err := providerext.ParseManifest(rawManifest)
	if err != nil {
		writeInvalidManifestError(w, r, err)
		return
	}

	jsonResponse(w, http.StatusOK, providerExtensionValidateResponse{
		Valid:   true,
		Summary: providerext.SummarizeManifest(manifest, nil),
	})
}

func (h *providerExtensionHandlers) createExtension(w http.ResponseWriter, r *http.Request) {
	if !adminMetadataNoQuery(w, r) || !h.authorize(w, r) {
		return
	}
	data, ok := readStrictProviderExtensionJSON(w, r)
	if !ok {
		return
	}

	var input providerExtensionCreateRequest
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&input); err != nil {
		apiError(w, r, http.StatusBadRequest, "invalid_input", "Check the provider extension request fields.")
		return
	}
	trimmedManifest := bytes.TrimSpace(input.Manifest)
	if len(trimmedManifest) == 0 || bytes.Equal(trimmedManifest, []byte("null")) {
		writeInvalidManifestError(w, r, &providerext.ValidationError{Field: "manifest", Message: "manifest payload is required"})
		return
	}

	summary, err := h.registry.Register(trimmedManifest, input.Secrets)
	if err != nil {
		switch {
		case errors.Is(err, providerext.ErrRegistryFull):
			apiError(w, r, http.StatusConflict, "extension_limit_reached", "The maximum number of registered provider extensions has been reached.")
		case errors.Is(err, providerext.ErrInvalidManifest):
			writeInvalidManifestError(w, r, err)
		default:
			apiError(w, r, http.StatusInternalServerError, "internal_error", "The provider extension could not be registered.")
		}
		return
	}

	jsonResponse(w, http.StatusCreated, summary)
}

func (h *providerExtensionHandlers) deleteExtension(w http.ResponseWriter, r *http.Request) {
	if !adminMetadataNoQuery(w, r) || !h.authorize(w, r) {
		return
	}
	id := r.PathValue("id")
	if id == "" || len(id) > providerext.MaxIDLength || !utf8.ValidString(id) ||
		strings.ContainsAny(id, "/\\\x00") || strings.IndexFunc(id, unicode.IsControl) >= 0 {
		apiError(w, r, http.StatusBadRequest, "invalid_input", "Supply a valid provider extension identifier.")
		return
	}
	if !h.registry.Remove(id) {
		apiError(w, r, http.StatusNotFound, "not_found", "The requested provider extension was not found.")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func readStrictProviderExtensionJSON(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	if len(r.Header.Values("Content-Type")) != 1 {
		apiError(w, r, http.StatusUnsupportedMediaType, "unsupported_media_type", "Use application/json for this request.")
		return nil, false
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		apiError(w, r, http.StatusUnsupportedMediaType, "unsupported_media_type", "Use application/json for this request.")
		return nil, false
	}

	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxProviderExtensionBodyBytes))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			apiError(w, r, http.StatusRequestEntityTooLarge, "payload_too_large", "The request body must not exceed 64 KiB.")
			return nil, false
		}
		if errors.Is(err, context.DeadlineExceeded) {
			apiError(w, r, http.StatusRequestTimeout, "request_timeout", "The request body was not received within its time limit.")
			return nil, false
		}
		apiError(w, r, http.StatusBadRequest, "invalid_input", "Supply one bounded UTF-8 JSON object without duplicate fields.")
		return nil, false
	}

	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' || !utf8.Valid(trimmed) || !adminSettingsUnicode(trimmed) || !metadataUniqueJSON(trimmed) {
		apiError(w, r, http.StatusBadRequest, "invalid_input", "Supply one bounded UTF-8 JSON object without duplicate fields.")
		return nil, false
	}
	return trimmed, true
}

func writeInvalidManifestError(w http.ResponseWriter, r *http.Request, err error) {
	requestID, _ := r.Context().Value(requestIDKey).(string)
	errBody := map[string]any{
		"Code":    "invalid_manifest",
		"Message": "The provider extension manifest failed validation.",
	}
	var valErr *providerext.ValidationError
	if errors.As(err, &valErr) {
		errBody["Message"] = valErr.Error()
		if valErr.Field != "" {
			errBody["Field"] = valErr.Field
			errBody["Fields"] = map[string]string{valErr.Field: valErr.Message}
		}
	}
	jsonResponse(w, http.StatusBadRequest, map[string]any{
		"Error":     errBody,
		"RequestId": requestID,
	})
}
