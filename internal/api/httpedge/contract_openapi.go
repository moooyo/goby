package httpedge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
)

// orderedKV preserves deterministic JSON object key ordering in emitted OpenAPI 3.1 documents.
type orderedKV struct {
	Key string
	Val any
}

type orderedObj []orderedKV

func (o orderedObj) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, kv := range o {
		if i > 0 {
			buf.WriteByte(',')
		}
		kb, err := json.Marshal(kv.Key)
		if err != nil {
			return nil, err
		}
		vb, err := json.Marshal(kv.Val)
		if err != nil {
			return nil, err
		}
		buf.Write(kb)
		buf.WriteByte(':')
		buf.Write(vb)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// EmitOpenAPIJSON reflects all registered operations and Go DTO types into a
// deterministic, indented OpenAPI 3.1.0 JSON document.
func (r *Registry) EmitOpenAPIJSON() ([]byte, error) {
	schemas, err := r.collectSchemas()
	if err != nil {
		return nil, err
	}

	// Build components.schemas in deterministic order.
	schemaObj := make(orderedObj, 0, len(schemas))
	for _, sc := range schemas {
		if sc.enum != nil {
			schemaObj = append(schemaObj, orderedKV{
				Key: sc.name,
				Val: orderedObj{
					{Key: "type", Val: "string"},
					{Key: "enum", Val: sc.enum.Values},
				},
			})
			continue
		}
		schemaObj = append(schemaObj, orderedKV{
			Key: sc.name,
			Val: r.openAPIStructSchema(sc.typ),
		})
	}

	// Group operations by path while preserving first-seen path order.
	var pathOrder []string
	opsByPath := make(map[string][]OpMeta)
	for _, op := range r.ops {
		if _, exists := opsByPath[op.Path]; !exists {
			pathOrder = append(pathOrder, op.Path)
		}
		opsByPath[op.Path] = append(opsByPath[op.Path], op)
	}

	pathsObj := make(orderedObj, 0, len(pathOrder))
	for _, p := range pathOrder {
		methodObj := make(orderedObj, 0, len(opsByPath[p]))
		for _, op := range opsByPath[p] {
			methodObj = append(methodObj, orderedKV{
				Key: strings.ToLower(op.Method),
				Val: r.openAPIOperation(op),
			})
		}
		pathsObj = append(pathsObj, orderedKV{Key: p, Val: methodObj})
	}

	infoObj := orderedObj{
		{Key: "title", Val: r.info.Title},
		{Key: "version", Val: r.info.Version},
	}
	if r.info.Description != "" {
		infoObj = append(infoObj, orderedKV{Key: "description", Val: r.info.Description})
	}

	securitySchemes := orderedObj{
		{Key: "bearerAuth", Val: orderedObj{
			{Key: "type", Val: "http"},
			{Key: "scheme", Val: "bearer"},
		}},
		{Key: "mediaTicket", Val: orderedObj{
			{Key: "type", Val: "apiKey"},
			{Key: "in", Val: "query"},
			{Key: "name", Val: "ticket"},
		}},
	}

	doc := orderedObj{
		{Key: "openapi", Val: "3.1.0"},
		{Key: "info", Val: infoObj},
		{Key: "paths", Val: pathsObj},
		{Key: "components", Val: orderedObj{
			{Key: "securitySchemes", Val: securitySchemes},
			{Key: "schemas", Val: schemaObj},
		}},
	}

	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("httpedge: marshal openapi json: %w", err)
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, raw, "", "  "); err != nil {
		return nil, fmt.Errorf("httpedge: indent openapi json: %w", err)
	}
	pretty.WriteByte('\n')
	return pretty.Bytes(), nil
}

func (r *Registry) openAPIOperation(op OpMeta) orderedObj {
	obj := orderedObj{
		{Key: "operationId", Val: op.OperationID},
	}
	if op.Summary != "" {
		obj = append(obj, orderedKV{Key: "summary", Val: op.Summary})
	}
	if len(op.Tags) > 0 {
		obj = append(obj, orderedKV{Key: "tags", Val: op.Tags})
	}
	if sec := openAPISecurity(op.Auth); sec != nil {
		obj = append(obj, orderedKV{Key: "security", Val: sec})
	}

	var params []orderedObj
	for _, p := range op.PathParams {
		params = append(params, r.openAPIParam("path", p))
	}
	for _, q := range op.QueryParams {
		params = append(params, r.openAPIParam("query", q))
	}
	if len(params) > 0 {
		obj = append(obj, orderedKV{Key: "parameters", Val: params})
	}

	if op.RequestBody != nil {
		bt := unwrapReflectType(op.RequestBody)
		ct := op.RequestContentType
		var schema any
		switch bt {
		case binaryBodyType:
			if ct == "" {
				ct = "application/octet-stream"
			}
			schema = orderedObj{{Key: "type", Val: "string"}, {Key: "format", Val: "binary"}}
		case textBodyType:
			if ct == "" {
				ct = "text/plain"
			}
			schema = orderedObj{{Key: "type", Val: "string"}}
		default:
			if ct == "" {
				ct = "application/json"
			}
			schema = r.openAPITypeRef(bt, FieldOverride{})
		}
		rb := orderedObj{
			{Key: "required", Val: !op.RequestBodyOptional},
			{Key: "content", Val: orderedObj{
				{Key: ct, Val: orderedObj{
					{Key: "schema", Val: schema},
				}},
			}},
		}
		obj = append(obj, orderedKV{Key: "requestBody", Val: rb})
	}

	resps := make(orderedObj, 0, len(op.Responses))
	for _, resp := range op.Responses {
		desc := resp.Description
		if desc == "" {
			desc = http.StatusText(resp.Status)
			if desc == "" {
				desc = "Response"
			}
		}
		rObj := orderedObj{{Key: "description", Val: desc}}
		if resp.Body != nil {
			bt := unwrapReflectType(resp.Body)
			ct := resp.ContentType
			var schema any
			switch bt {
			case binaryBodyType:
				if ct == "" {
					ct = "application/octet-stream"
				}
				schema = orderedObj{{Key: "type", Val: "string"}, {Key: "format", Val: "binary"}}
			case textBodyType:
				if ct == "" {
					ct = "text/plain"
				}
				schema = orderedObj{{Key: "type", Val: "string"}}
			default:
				if ct == "" {
					ct = "application/json"
				}
				schema = r.openAPITypeRef(bt, FieldOverride{})
			}
			rObj = append(rObj, orderedKV{
				Key: "content",
				Val: orderedObj{
					{Key: ct, Val: orderedObj{{Key: "schema", Val: schema}}},
				},
			})
		}
		resps = append(resps, orderedKV{Key: strconv.Itoa(resp.Status), Val: rObj})
	}
	obj = append(obj, orderedKV{Key: "responses", Val: resps})
	return obj
}

func openAPISecurity(auth AuthMode) any {
	switch auth {
	case AuthPublic:
		return []any{}
	case AuthBearer, AuthAdmin, AuthAdminOrMetricsToken, AuthAdminOrWebhookToken:
		return []orderedObj{{{Key: "bearerAuth", Val: []string{}}}}
	case AuthMediaTicket:
		return []orderedObj{{{Key: "mediaTicket", Val: []string{}}}}
	default:
		return nil
	}
}

func (r *Registry) openAPIParam(in string, p ParamSpec) orderedObj {
	obj := orderedObj{
		{Key: "name", Val: p.Name},
		{Key: "in", Val: in},
	}
	if in == "path" || p.Required {
		obj = append(obj, orderedKV{Key: "required", Val: true})
	}
	if p.Description != "" {
		obj = append(obj, orderedKV{Key: "description", Val: p.Description})
	}
	obj = append(obj, orderedKV{Key: "schema", Val: openAPIParamSchema(p)})
	return obj
}

func openAPIParamSchema(p ParamSpec) any {
	if p.EnumTypeName != "" {
		ref := orderedObj{{Key: "$ref", Val: "#/components/schemas/" + p.EnumTypeName}}
		if p.MultiValue {
			return orderedObj{{Key: "oneOf", Val: []any{ref, orderedObj{{Key: "type", Val: "array"}, {Key: "items", Val: ref}}}}}
		}
		return ref
	}
	if p.Type == "array" {
		var items any
		if p.ItemsEnumTypeName != "" {
			items = orderedObj{{Key: "$ref", Val: "#/components/schemas/" + p.ItemsEnumTypeName}}
		} else {
			it := p.ItemsType
			if it == "" {
				it = "string"
			}
			items = orderedObj{{Key: "type", Val: it}}
		}
		return orderedObj{
			{Key: "type", Val: "array"},
			{Key: "items", Val: items},
		}
	}
	typ := p.Type
	if typ == "" {
		typ = "string"
	}
	scalar := orderedObj{{Key: "type", Val: typ}}
	if p.Format != "" {
		scalar = append(scalar, orderedKV{Key: "format", Val: p.Format})
	}
	if len(p.Enum) > 0 {
		scalar = append(scalar, orderedKV{Key: "enum", Val: p.Enum})
	}
	if p.MultiValue {
		return orderedObj{{Key: "oneOf", Val: []any{scalar, orderedObj{{Key: "type", Val: "array"}, {Key: "items", Val: scalar}}}}}
	}
	return scalar
}

func (r *Registry) openAPIStructSchema(t reflect.Type) orderedObj {
	embedded, fields := r.inspectStruct(t)

	props := make(orderedObj, 0, len(fields))
	var required []string
	for _, f := range fields {
		val := r.openAPITypeRef(f.fieldType, f.override)
		if f.jsonAsString && isJSONStringEncodable(f.fieldType) {
			val = openAPIStringEncodedRef(f.override)
		}
		props = append(props, orderedKV{
			Key: f.jsonName,
			Val: val,
		})
		if !f.optional {
			required = append(required, f.jsonName)
		}
	}

	ownObj := orderedObj{{Key: "type", Val: "object"}}
	if len(required) > 0 {
		ownObj = append(ownObj, orderedKV{Key: "required", Val: required})
	}
	ownObj = append(ownObj, orderedKV{Key: "properties", Val: props})

	if len(embedded) == 0 {
		return ownObj
	}
	parts := make([]any, 0, len(embedded)+1)
	for _, emb := range embedded {
		parts = append(parts, orderedObj{{Key: "$ref", Val: "#/components/schemas/" + r.schemaName(emb)}})
	}
	if len(fields) > 0 {
		parts = append(parts, ownObj)
	}
	return orderedObj{{Key: "allOf", Val: parts}}
}

func openAPIStringEncodedRef(ov FieldOverride) orderedObj {
	var obj orderedObj
	if ov.Nullable {
		obj = orderedObj{{Key: "type", Val: []string{"string", "null"}}}
	} else {
		obj = orderedObj{{Key: "type", Val: "string"}}
	}
	if len(ov.Enum) > 0 {
		obj = append(obj, orderedKV{Key: "enum", Val: ov.Enum})
	}
	if ov.Description != "" {
		obj = append(obj, orderedKV{Key: "description", Val: ov.Description})
	}
	return obj
}

func (r *Registry) openAPITypeRef(t reflect.Type, ov FieldOverride) any {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	withMeta := func(obj orderedObj) orderedObj {
		if ov.Description != "" {
			obj = append(obj, orderedKV{Key: "description", Val: ov.Description})
		}
		return obj
	}

	nullableType := func(typ string) any {
		if ov.Nullable {
			return []string{typ, "null"}
		}
		return typ
	}
	nullableRef := func(name string) orderedObj {
		ref := orderedObj{{Key: "$ref", Val: "#/components/schemas/" + name}}
		if ov.Nullable {
			return withMeta(orderedObj{{Key: "anyOf", Val: []any{ref, orderedObj{{Key: "type", Val: "null"}}}}})
		}
		return withMeta(ref)
	}

	if len(ov.Enum) > 0 {
		return withMeta(orderedObj{{Key: "type", Val: nullableType("string")}, {Key: "enum", Val: ov.Enum}})
	}

	if ev, ok := r.enums[t]; ok {
		if ev.Name != "" {
			return nullableRef(ev.Name)
		}
		return withMeta(orderedObj{{Key: "type", Val: nullableType("string")}, {Key: "enum", Val: ev.Values}})
	}

	scalar := func(typ, format string) orderedObj {
		obj := orderedObj{{Key: "type", Val: nullableType(typ)}}
		if format != "" {
			obj = append(obj, orderedKV{Key: "format", Val: format})
		}
		return withMeta(obj)
	}

	if t == timeType {
		return scalar("string", "date-time")
	}
	if t == jsonRawMessageType {
		return withMeta(orderedObj{{Key: "type", Val: nullableType("object")}, {Key: "additionalProperties", Val: true}})
	}

	switch t.Kind() {
	case reflect.String:
		return scalar("string", "")
	case reflect.Bool:
		return scalar("boolean", "")
	case reflect.Int64, reflect.Uint64:
		return scalar("integer", "int64")
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32:
		return scalar("integer", "")
	case reflect.Float32, reflect.Float64:
		return scalar("number", "")
	case reflect.Slice, reflect.Array:
		return withMeta(orderedObj{
			{Key: "type", Val: nullableType("array")},
			{Key: "items", Val: r.openAPITypeRef(t.Elem(), FieldOverride{})},
		})
	case reflect.Map:
		if t.Elem().Kind() == reflect.Interface {
			return withMeta(orderedObj{{Key: "type", Val: nullableType("object")}, {Key: "additionalProperties", Val: true}})
		}
		return withMeta(orderedObj{
			{Key: "type", Val: nullableType("object")},
			{Key: "additionalProperties", Val: r.openAPITypeRef(t.Elem(), FieldOverride{})},
		})
	case reflect.Struct:
		return nullableRef(r.schemaName(t))
	case reflect.Interface:
		return orderedObj{}
	default:
		return orderedObj{}
	}
}
