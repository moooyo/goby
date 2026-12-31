package httpedge

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/kernel/httputil"
	"github.com/moooyo/goby/internal/platform/storage"
)

var (
	timeType           = reflect.TypeOf(time.Time{})
	jsonRawMessageType = reflect.TypeOf(json.RawMessage{})
	pathParamRe        = regexp.MustCompile(`\{([^}]+)\}`)
)

// APIInfo describes the top-level metadata emitted in an OpenAPI 3.1 document.
type APIInfo struct {
	Title       string
	Version     string
	Description string
}

// BinaryBody marks a response or request payload as opaque binary/stream bytes
// (application/octet-stream in OpenAPI, unknown in TypeScript).
type BinaryBody struct{}

// TextBody marks a response payload as plain/formatted text (text/plain in
// OpenAPI, string in TypeScript).
type TextBody struct{}

var (
	noBodyType     = reflect.TypeOf(NoBody{})
	binaryBodyType = reflect.TypeOf(BinaryBody{})
	textBodyType   = reflect.TypeOf(TextBody{})
)

// ParamSpec describes one path or query parameter on an HTTP operation.
type ParamSpec struct {
	Name              string
	Type              string // "string", "integer", "number", "boolean", "array"
	Format            string // e.g. "int64"
	ItemsType         string // for Type=="array", e.g. "string", "integer"
	ItemsEnumTypeName string // for Type=="array", references a named enum schema (e.g. "ItemKind")
	MultiValue        bool   // emits T | T[] in TS and oneOf [scalar, array] in OpenAPI
	Enum              []string
	EnumTypeName      string // references a named enum schema (e.g. "ItemKind", "SortField")
	Required          bool
	Description       string
}

// ResponseSpec describes one HTTP status code and response payload type.
type ResponseSpec struct {
	Status      int
	Body        any    // nil -> void, BinaryBody{} -> unknown, TextBody{} -> string, Go struct/reflect.Type -> JSON schema
	ContentType string // optional override (e.g. "text/event-stream", "application/openmetrics-text; version=1.0.0")
	Description string
}

// OpMeta declares the code-first contract metadata for one HTTP route.
type OpMeta struct {
	OperationID         string
	Method              string
	Path                string
	Summary             string
	Tags                []string
	Auth                AuthMode
	AuthQueryParam      string // optional query-parameter bearer fallback (e.g. "access_token" for SSE)
	AuditAction         string // optional structured audit action emitted automatically by HandleAudited
	DecodeErrorMessage  string // optional 400 error message override when JSON decoding fails
	MaxBodyBytes        int64  // optional JSON request body byte cap (defaults to MaxJSONBodyBytes when <= 0)
	AllowColdOrigin     bool   // true only for explicit playback routes allowed to touch cold media storage
	PathParams          []ParamSpec
	QueryParams         []ParamSpec
	RequestBody            any
	RequestBodyOptional    bool
	RequireJSONContentType bool // reject missing or non-JSON Content-Type with 415 before reading body
	RequestContentType     string
	SuccessStatus       int
	Responses           []ResponseSpec
}

// EnumSpec declares allowed string values for a named Go string type.
// When Name is non-empty, it is emitted as a top-level named schema;
// when Name is empty, the enum is inlined wherever Type appears.
type EnumSpec struct {
	Type   reflect.Type
	Name   string
	Values []string
}

// FieldOverride refines reflected schema metadata for a specific JSON field on a Go struct.
type FieldOverride struct {
	Enum        []string
	Nullable    bool
	Optional    bool
	Required    bool
	Description string
}

type fieldKey struct {
	typ   reflect.Type
	field string
}

// Registry wraps a stdlib *http.ServeMux and records code-first HTTP operation
// contracts so live routing, auth enforcement, OpenAPI 3.1 JSON, and TypeScript
// SDKs share a single source of truth.
type Registry struct {
	info           APIInfo
	mux            *http.ServeMux
	auth           Authenticator
	errorMapper    ErrorMapper
	auditor        Auditor
	ops            []OpMeta
	typeNames      map[reflect.Type]string
	enumOrder      []reflect.Type
	enums          map[reflect.Type]EnumSpec
	fieldOverrides map[fieldKey]FieldOverride
	extraSchemas   []reflect.Type
}

// NewRegistry creates a new code-first HTTP contract registry backed by a fresh ServeMux.
func NewRegistry(info APIInfo) *Registry {
	return &Registry{
		info:           info,
		mux:            http.NewServeMux(),
		typeNames:      make(map[reflect.Type]string),
		enums:          make(map[reflect.Type]EnumSpec),
		fieldOverrides: make(map[fieldKey]FieldOverride),
	}
}

// SetAuthenticator configures the Authenticator automatically enforced on all
// routes registered on r according to each route's OpMeta.Auth.
func (r *Registry) SetAuthenticator(auth Authenticator) {
	r.auth = auth
}

// SetErrorMapper configures the domain-error-to-HTTP mapper used by typed handlers.
func (r *Registry) SetErrorMapper(mapper ErrorMapper) {
	r.errorMapper = mapper
}

// SetAuditor configures the structured audit callback invoked by HandleAudited routes.
func (r *Registry) SetAuditor(auditor Auditor) {
	r.auditor = auditor
}

// Mux returns the underlying stdlib *http.ServeMux.
func (r *Registry) Mux() *http.ServeMux { return r.mux }

// Handler returns the http.Handler serving all registered routes.
func (r *Registry) Handler() http.Handler { return r.mux }

// Operations returns a copy of all registered operations in registration order.
func (r *Registry) Operations() []OpMeta {
	out := make([]OpMeta, len(r.ops))
	copy(out, r.ops)
	return out
}

// Handle registers an HTTP operation's metadata and mounts h on the underlying
// ServeMux, automatically enforcing meta.Auth via the registry's Authenticator.
// When h is nil (e.g. contract-only registration), only metadata is recorded.
func (r *Registry) Handle(meta OpMeta, h http.HandlerFunc) {
	meta.Method = strings.ToUpper(strings.TrimSpace(meta.Method))
	if meta.SuccessStatus == 0 {
		meta.SuccessStatus = http.StatusOK
	}
	if h != nil {
		allowColdOrigin := meta.AllowColdOrigin
		wrapped := r.auth.Wrap(meta.Auth, meta.AuthQueryParam, func(w http.ResponseWriter, req *http.Request, _ identity.Principal) {
			if !allowColdOrigin {
				req = req.WithContext(storage.WithColdOriginDenied(req.Context()))
			}
			h(w, req)
		})
		r.mux.HandleFunc(meta.Method+" "+meta.Path, wrapped)
	}
	r.ops = append(r.ops, meta)
}

// HandleAuthed registers an authenticated HTTP operation and mounts h wrapped
// automatically with the middleware dictated by meta.Auth.
func (r *Registry) HandleAuthed(meta OpMeta, h AuthedHandler) {
	if h == nil {
		r.handleAuthedWithMeta(meta, nil)
		return
	}
	r.handleAuthedWithMeta(meta, func(w http.ResponseWriter, req *http.Request, principal identity.Principal, _ bool) {
		h(w, req, principal)
	})
}

func (r *Registry) handleAuthedWithMeta(meta OpMeta, h authedHandlerWithMeta) {
	meta.Method = strings.ToUpper(strings.TrimSpace(meta.Method))
	if meta.SuccessStatus == 0 {
		meta.SuccessStatus = http.StatusOK
	}
	if h != nil {
		allowColdOrigin := meta.AllowColdOrigin
		handler := h
		if !allowColdOrigin {
			handler = func(w http.ResponseWriter, req *http.Request, principal identity.Principal, fromCookie bool) {
				h(w, req.WithContext(storage.WithColdOriginDenied(req.Context())), principal, fromCookie)
			}
		}
		r.mux.HandleFunc(meta.Method+" "+meta.Path, r.auth.wrapWithMeta(meta.Auth, meta.AuthQueryParam, handler))
	}
	r.ops = append(r.ops, meta)
}

// HandleRaw mounts a non-OpenAPI internal handler (such as /admin/v1/debug/pprof)
// directly on the underlying ServeMux without adding it to the OpenAPI contract.
func (r *Registry) HandleRaw(pattern string, h http.Handler) {
	if h != nil {
		r.mux.Handle(pattern, h)
	}
}

func prepareTypedMeta[Req, Resp any](meta OpMeta) (OpMeta, reflect.Type) {
	reqType := reflect.TypeOf((*Req)(nil)).Elem()
	respType := reflect.TypeOf((*Resp)(nil)).Elem()
	if meta.RequestBody == nil && reqType.Kind() == reflect.Struct && reqType.NumField() > 0 {
		meta.RequestBody = reqType
	}
	if meta.SuccessStatus == 0 {
		meta.SuccessStatus = http.StatusOK
	}
	if len(meta.Responses) == 0 {
		var body any
		if respType.Kind() != reflect.Struct || respType.NumField() > 0 {
			body = respType
		}
		meta.Responses = []ResponseSpec{{Status: meta.SuccessStatus, Body: body}}
	}
	return meta, reqType
}

func decodeOpJSONBody(w http.ResponseWriter, r *http.Request, dst any, maxBytes int64, allowEmpty, requireCT bool) error {
	if err := httputil.ValidateJSONContentType(r, requireCT); err != nil {
		return err
	}
	return httputil.DecodeJSONBody(w, r, dst, maxBytes, allowEmpty)
}

func handleTyped[Req, Resp any](
	reg *Registry,
	meta OpMeta,
	audited bool,
	fn func(w http.ResponseWriter, r *http.Request, principal identity.Principal, req Req, audit *AuditScope) (Resp, error),
) {
	meta, reqType := prepareTypedMeta[Req, Resp](meta)
	hasReqBody := reqType.Kind() == reflect.Struct &&
		reqType != noBodyType &&
		reqType != binaryBodyType &&
		reqType != textBodyType &&
		(reqType.NumField() > 0 || meta.RequestBody != nil)
	maxBytes := meta.MaxBodyBytes
	if maxBytes <= 0 {
		maxBytes = MaxJSONBodyBytes
	}
	optionalBody := meta.RequestBodyOptional
	allowEmptyBody := optionalBody || (hasReqBody && reqType.NumField() == 0)
	requireJSONCT := meta.RequireJSONContentType
	decodeErrMsg := meta.DecodeErrorMessage
	successStatus := meta.SuccessStatus
	action := meta.AuditAction
	reg.handleAuthedWithMeta(meta, func(w http.ResponseWriter, r *http.Request, principal identity.Principal, fromCookie bool) {
		emitAudit := func(target string, status int) {
			if audited && reg.auditor != nil && action != "" && status > 0 {
				reg.auditor(w, r, principal, action, target, status)
			}
		}
		var req Req
		if hasReqBody {
			requireCT := requireJSONCT || (fromCookie && !optionalBody)
			if err := decodeOpJSONBody(w, r, &req, maxBytes, allowEmptyBody, requireCT); err != nil {
				var status int
				if errors.Is(err, httputil.ErrUnsupportedMediaType) {
					WriteError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
					status = http.StatusUnsupportedMediaType
				} else {
					status = writeDecodedError(w, err, decodeErrMsg)
				}
				emitAudit("", status)
				return
			}
		} else if requireJSONCT {
			if err := httputil.ValidateJSONContentType(r, true); err != nil {
				WriteError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
				emitAudit("", http.StatusUnsupportedMediaType)
				return
			}
		}
		var scope AuditScope
		resp, err := fn(w, r, principal, req, &scope)
		if err != nil {
			status := writeMappedError(w, reg.errorMapper, err)
			emitAudit(scope.Target, status)
			return
		}
		if successStatus == http.StatusNoContent {
			w.WriteHeader(http.StatusNoContent)
		} else {
			WriteJSON(w, successStatus, resp)
		}
		emitAudit(scope.Target, successStatus)
	})
}

// HandleJSON registers a typed JSON HTTP endpoint that automatically enforces
// meta.Auth, decodes Req (when Req is a non-empty struct), maps returned errors
// through the registry's ErrorMapper / APIError, and writes Resp with meta.SuccessStatus.
func HandleJSON[Req, Resp any](
	reg *Registry,
	meta OpMeta,
	fn func(w http.ResponseWriter, r *http.Request, req Req) (Resp, error),
) {
	handleTyped(reg, meta, false, func(w http.ResponseWriter, r *http.Request, _ identity.Principal, req Req, _ *AuditScope) (Resp, error) {
		return fn(w, r, req)
	})
}

// HandleAuthed registers a typed authenticated JSON HTTP endpoint that enforces
// meta.Auth, decodes Req, passes the resolved identity.Principal to fn, maps
// returned errors, and writes Resp (or 204 No Content).
func HandleAuthed[Req, Resp any](
	reg *Registry,
	meta OpMeta,
	fn func(w http.ResponseWriter, r *http.Request, principal identity.Principal, req Req) (Resp, error),
) {
	handleTyped(reg, meta, false, func(w http.ResponseWriter, r *http.Request, principal identity.Principal, req Req, _ *AuditScope) (Resp, error) {
		return fn(w, r, principal, req)
	})
}

// HandleAudited registers a typed authenticated JSON mutation endpoint that
// enforces meta.Auth, decodes Req, passes principal and an *AuditScope to fn,
// maps returned errors, writes Resp (or 204), and automatically emits a
// structured audit record via reg's configured Auditor on both errors and success.
func HandleAudited[Req, Resp any](
	reg *Registry,
	meta OpMeta,
	fn func(w http.ResponseWriter, r *http.Request, principal identity.Principal, req Req, audit *AuditScope) (Resp, error),
) {
	handleTyped(reg, meta, true, fn)
}

// RenameType overrides the emitted OpenAPI/TypeScript schema name for sample's Go type.
func (r *Registry) RenameType(sample any, name string) {
	t := unwrapReflectType(sample)
	if t != nil {
		r.typeNames[t] = name
	}
}

// RegisterEnum associates a string enum value list with sample's Go type.
// When name is non-empty, a top-level named schema/type alias is emitted.
func (r *Registry) RegisterEnum(sample any, name string, values ...string) {
	t := unwrapReflectType(sample)
	if t == nil {
		return
	}
	if _, exists := r.enums[t]; !exists {
		r.enumOrder = append(r.enumOrder, t)
	}
	r.enums[t] = EnumSpec{
		Type:   t,
		Name:   name,
		Values: append([]string(nil), values...),
	}
	if name != "" {
		r.typeNames[t] = name
	}
}

// RegisterFieldOverride attaches OpenAPI/TypeScript schema refinements to one JSON field of sample's struct type.
func (r *Registry) RegisterFieldOverride(sample any, jsonField string, ov FieldOverride) {
	t := unwrapReflectType(sample)
	if t != nil {
		r.fieldOverrides[fieldKey{typ: t, field: jsonField}] = ov
	}
}

// RegisterSchema forces sample's Go type to be emitted in components.schemas / TypeScript exports
// even when not directly referenced by a JSON operation response (e.g. SSE event payloads).
func (r *Registry) RegisterSchema(sample any) {
	t := unwrapReflectType(sample)
	if t != nil {
		r.extraSchemas = append(r.extraSchemas, t)
	}
}

// Validate verifies contract invariants: unique OperationIDs, unique METHOD /path keys,
// and exact 1-to-1 correspondence between path template placeholders and PathParams.
func (r *Registry) Validate() error {
	seenOps := make(map[string]string, len(r.ops))
	seenRoutes := make(map[string]string, len(r.ops))
	for _, op := range r.ops {
		if strings.TrimSpace(op.OperationID) == "" {
			return fmt.Errorf("httpedge: route %s %s has empty operationId", op.Method, op.Path)
		}
		if prev, dup := seenOps[op.OperationID]; dup {
			return fmt.Errorf("httpedge: duplicate operationId %q on %s %s (previously %s)", op.OperationID, op.Method, op.Path, prev)
		}
		routeKey := op.Method + " " + op.Path
		seenOps[op.OperationID] = routeKey
		if prev, dup := seenRoutes[routeKey]; dup {
			return fmt.Errorf("httpedge: duplicate route %q (operationIds %q and %q)", routeKey, prev, op.OperationID)
		}
		seenRoutes[routeKey] = op.OperationID

		matches := pathParamRe.FindAllStringSubmatch(op.Path, -1)
		pathNames := make(map[string]bool, len(matches))
		for _, m := range matches {
			pathNames[m[1]] = true
		}
		specNames := make(map[string]bool, len(op.PathParams))
		for _, p := range op.PathParams {
			specNames[p.Name] = true
			if !pathNames[p.Name] {
				return fmt.Errorf("httpedge: operation %q declares pathParam %q absent from path %q", op.OperationID, p.Name, op.Path)
			}
		}
		for name := range pathNames {
			if !specNames[name] {
				return fmt.Errorf("httpedge: operation %q path %q placeholder {%s} missing from PathParams", op.OperationID, op.Path, name)
			}
		}
	}
	return nil
}

func unwrapReflectType(sample any) reflect.Type {
	if sample == nil {
		return nil
	}
	var t reflect.Type
	if rt, ok := sample.(reflect.Type); ok {
		t = rt
	} else {
		t = reflect.TypeOf(sample)
	}
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t
}

func (r *Registry) schemaName(t reflect.Type) string {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if name, ok := r.typeNames[t]; ok && name != "" {
		return name
	}
	name := t.Name()
	if name == "" {
		return "AnonymousObject"
	}
	return strings.ToUpper(name[:1]) + name[1:]
}

type collectedSchema struct {
	name string
	typ  reflect.Type
	enum *EnumSpec
}

// collectSchemas traverses all registered enums, extra schemas, and operation
// request/response types in deterministic order, returning every named schema once.
func (r *Registry) collectSchemas() ([]collectedSchema, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	var (
		out      []collectedSchema
		seenType = make(map[reflect.Type]bool)
		seenName = make(map[string]reflect.Type)
	)

	addName := func(name string, t reflect.Type) error {
		if prev, exists := seenName[name]; exists && prev != t {
			return fmt.Errorf("httpedge: schema name collision %q between %s and %s (use RenameType)", name, prev, t)
		}
		seenName[name] = t
		return nil
	}

	var visit func(t reflect.Type) error
	visit = func(t reflect.Type) error {
		if t == nil {
			return nil
		}
		for t.Kind() == reflect.Pointer {
			t = t.Elem()
		}
		if t == timeType || t == binaryBodyType || t == textBodyType {
			return nil
		}
		if ev, ok := r.enums[t]; ok {
			if ev.Name != "" && !seenType[t] {
				seenType[t] = true
				if err := addName(ev.Name, t); err != nil {
					return err
				}
				evCopy := ev
				out = append(out, collectedSchema{name: ev.Name, typ: t, enum: &evCopy})
			}
			return nil
		}
		switch t.Kind() {
		case reflect.Slice, reflect.Array:
			return visit(t.Elem())
		case reflect.Map:
			return visit(t.Elem())
		case reflect.Struct:
			if seenType[t] {
				return nil
			}
			seenType[t] = true
			name := r.schemaName(t)
			if err := addName(name, t); err != nil {
				return err
			}
			// Visit embedded/referenced field types first so dependencies appear before dependents.
			for i := 0; i < t.NumField(); i++ {
				f := t.Field(i)
				if !f.IsExported() && !f.Anonymous {
					continue
				}
				_, skip, _, _ := parseJSONTag(f)
				if skip {
					continue
				}
				if err := visit(f.Type); err != nil {
					return err
				}
			}
			out = append(out, collectedSchema{name: name, typ: t})
		}
		return nil
	}

	// 1. Always emit ErrorEnvelope first.
	if err := visit(reflect.TypeOf(ErrorEnvelope{})); err != nil {
		return nil, err
	}
	// 2. Named enums in registration order.
	for _, et := range r.enumOrder {
		if err := visit(et); err != nil {
			return nil, err
		}
	}
	// 3. Operation request & response bodies in registration order.
	for _, op := range r.ops {
		if op.RequestBody != nil {
			if err := visit(unwrapReflectType(op.RequestBody)); err != nil {
				return nil, err
			}
		}
		for _, resp := range op.Responses {
			if resp.Body != nil {
				if err := visit(unwrapReflectType(resp.Body)); err != nil {
					return nil, err
				}
			}
		}
	}
	// 4. Extra explicitly registered schemas (e.g. RealtimeEvent).
	for _, st := range r.extraSchemas {
		if err := visit(st); err != nil {
			return nil, err
		}
	}
	return out, nil
}

type structFieldInfo struct {
	jsonName     string
	fieldType    reflect.Type
	optional     bool
	jsonAsString bool
	override     FieldOverride
	hasOverride  bool
}

func (r *Registry) inspectStruct(t reflect.Type) (embedded []reflect.Type, fields []structFieldInfo) {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() && !f.Anonymous {
			continue
		}
		jsonName, skip, omitempty, asString := parseJSONTag(f)
		if skip {
			continue
		}
		ft := f.Type
		elem := ft
		for elem.Kind() == reflect.Pointer {
			elem = elem.Elem()
		}
		if f.Anonymous && jsonName == "" && elem.Kind() == reflect.Struct && elem != timeType {
			embedded = append(embedded, elem)
			continue
		}
		if jsonName == "" {
			jsonName = f.Name
		}
		ov, hasOv := r.fieldOverrides[fieldKey{typ: t, field: jsonName}]
		opt := omitempty
		if hasOv {
			if ov.Optional {
				opt = true
			}
			if ov.Required {
				opt = false
			}
		}
		fields = append(fields, structFieldInfo{
			jsonName:     jsonName,
			fieldType:    ft,
			optional:     opt,
			jsonAsString: asString,
			override:     ov,
			hasOverride:  hasOv,
		})
	}
	return embedded, fields
}

func parseJSONTag(f reflect.StructField) (name string, skip bool, omitempty bool, asString bool) {
	tag, ok := f.Tag.Lookup("json")
	if !ok {
		return "", false, false, false
	}
	if tag == "-" {
		return "", true, false, false
	}
	head, rest, _ := strings.Cut(tag, ",")
	for rest != "" {
		var opt string
		opt, rest, _ = strings.Cut(rest, ",")
		switch opt {
		case "omitempty":
			omitempty = true
		case "string":
			asString = true
		}
	}
	return head, false, omitempty, asString
}

func isJSONStringEncodable(t reflect.Type) bool {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.String, reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return true
	default:
		return false
	}
}
