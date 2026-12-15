package archlint_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/archlint"
)

type goStructRef struct {
	pkg  string
	name string
}

type parsedPkgStructs struct {
	structs map[string]parsedStructDecl
}

type parsedStructDecl struct {
	st      *ast.StructType
	imports map[string]string // local import name -> repo-relative internal/... pkg path
}

// TestOpenAPIGoSchemaParity parses Go DTO structs across internal/api/v1,
// internal/api/admin, and their serialized domain models via go/ast and enforces
// exact bidirectional JSON field-name parity against docs/api/v1-openapi.yaml
// and docs/api/admin-v1-openapi.yaml, plus zero cross-spec drift for shared schemas.
func TestOpenAPIGoSchemaParity(t *testing.T) {
	root := repoRoot(t)

	v1Map := map[string]goStructRef{
		"ErrorEnvelope":                 {"internal/api/httpedge", "ErrorEnvelope"},
		"User":                          {"internal/core/identity", "User"},
		"LoginRequest":                  {"internal/api/v1", "LoginRequest"},
		"LoginResponse":                 {"internal/api/v1", "LoginResponse"},
		"MeResponse":                    {"internal/api/v1", "MeResponse"},
		"UserItemSummary":               {"internal/core/catalog", "UserItemSummary"},
		"ItemSummary":                   {"internal/core/catalog", "ItemSummary"},
		"MediaStream":                   {"internal/core/catalog", "MediaStream"},
		"MediaAttachment":               {"internal/core/catalog", "MediaAttachment"},
		"MediaAsset":                    {"internal/core/catalog", "MediaAsset"},
		"PlayableSegment":               {"internal/core/catalog", "PlayableSegment"},
		"MediaVersion":                  {"internal/core/catalog", "MediaVersion"},
		"EntityCredit":                  {"internal/core/catalog", "EntityCredit"},
		"MediaMarker":                   {"internal/core/catalog", "MediaMarker"},
		"ItemDetail":                    {"internal/core/catalog", "ItemDetail"},
		"LibraryView":                   {"internal/core/catalog", "LibraryView"},
		"HomeResponse":                  {"internal/core/catalog", "HomeResult"},
		"ItemPageResponse":              {"internal/api/v1", "ItemPageResponse"},
		"ItemListResponse":              {"internal/api/v1", "ItemListResponse"},
		"RenditionInfo":                 {"internal/api/v1", "RenditionInfo"},
		"CapabilityFeatures":            {"internal/api/v1", "CapabilityFeatures"},
		"CapabilitiesResponse":          {"internal/api/v1", "CapabilitiesResponse"},
		"PlaybackClientCapability":      {"internal/api/v1", "ClientCapability"},
		"PlaybackSessionRequest":        {"internal/api/v1", "CreatePlaybackSessionRequest"},
		"PlaybackAudioTrack":            {"internal/api/v1", "AudioTrackDTO"},
		"PlaybackSubtitleTrack":         {"internal/api/v1", "SubtitleTrackDTO"},
		"PlaybackMarker":                {"internal/api/v1", "MarkerDTO"},
		"NativeStreamTrackDTO":          {"internal/api/v1", "NativeStreamTrackDTO"},
		"NativeStreamVideoVariantDTO":   {"internal/api/v1", "NativeStreamVideoVariantDTO"},
		"NativeStreamAudioTrackDTO":     {"internal/api/v1", "NativeStreamAudioTrackDTO"},
		"NativeStreamManifestDTO":       {"internal/api/v1", "NativeStreamManifestDTO"},
		"PlaybackSessionResponse":       {"internal/api/v1", "PlaybackSessionResponse"},
		"WatchedRequest":                {"internal/api/v1", "WatchedRequest"},
		"FavoriteRequest":               {"internal/api/v1", "FavoriteRequest"},
		"PlaystateResponse":             {"internal/api/v1", "PlaystateResponse"},
		"PlaybackProgressRequest":       {"internal/api/v1", "PlaybackProgressRequest"},
		"PlaybackStopRequest":           {"internal/api/v1", "PlaybackStopRequest"},
		"Collection":                    {"internal/core/collections", "Collection"},
		"CollectionEntry":               {"internal/api/v1", "CollectionEntryResponse"},
		"CollectionShare":               {"internal/core/collections", "Share"},
		"CollectionDetail":              {"internal/api/v1", "CollectionDetailResponse"},
		"CollectionListResponse":        {"internal/api/v1", "CollectionListResponse"},
		"CollectionCreateRequest":       {"internal/core/collections", "CreateInput"},
		"CollectionUpdateRequest":       {"internal/core/collections", "UpdateInput"},
		"CollectionItemsRequest":        {"internal/api/v1", "collectionItemsRequest"},
		"CollectionShareRequest":        {"internal/api/v1", "collectionShareRequest"},
		"RealtimeEvent":                 {"internal/api/v1", "RealtimeEvent"},
		"ChangePasswordRequest":         {"internal/api/v1", "ChangePasswordRequest"},
		"UpdatePreferencesRequest":      {"internal/api/v1", "UpdatePreferencesRequest"},
		"UserSessionItem":               {"internal/api/v1", "UserSessionItem"},
		"UserSessionsResponse":          {"internal/api/v1", "UserSessionsResponse"},
		"ItemDownloadResponse":          {"internal/api/v1", "ItemDownloadResponse"},
		"UpsertMarkerRequest":           {"internal/api/v1", "UpsertMarkerRequest"},
		"UploadExternalSubtitleRequest": {"internal/api/v1", "UploadExternalSubtitleRequest"},
	}

	adminMap := map[string]goStructRef{
		"ErrorEnvelope":               {"internal/api/httpedge", "ErrorEnvelope"},
		"HealthResponse":              {"internal/api/admin", "HealthResponse"},
		"SetupStatusResponse":         {"internal/api/admin", "SetupStatusResponse"},
		"InitializeSetupRequest":      {"internal/api/admin", "InitializeSetupRequest"},
		"InitializeSetupResponse":     {"internal/api/admin", "InitializeSetupResponse"},
		"User":                        {"internal/core/identity", "User"},
		"UsersResponse":               {"internal/api/admin", "UsersResponse"},
		"CreateUserRequest":           {"internal/api/admin", "CreateUserRequest"},
		"UpdatePolicyRequest":         {"internal/api/admin", "UpdatePolicyRequest"},
		"ResetPasswordRequest":        {"internal/api/admin", "ResetPasswordRequest"},
		"UserSessionSummary":          {"internal/api/admin", "UserSessionSummary"},
		"UserSessionsResponse":        {"internal/api/admin", "UserSessionsResponse"},
		"LibrarySummary":              {"internal/api/admin", "LibrarySummary"},
		"LibrariesResponse":           {"internal/api/admin", "LibrariesResponse"},
		"CreateLibraryInput":          {"internal/api/admin", "CreateLibraryInput"},
		"UpdateLibraryInput":          {"internal/api/admin", "UpdateLibraryInput"},
		"ScanLibraryRequest":          {"internal/api/admin", "ScanLibraryRequest"},
		"ScanLibraryResponse":         {"internal/api/admin", "ScanLibraryResponse"},
		"JobSummary":                  {"internal/api/admin", "JobSummary"},
		"JobsResponse":                {"internal/api/admin", "JobsResponse"},
		"ActiveStream":                {"internal/core/playstate", "ActiveStream"},
		"ActivePlaybackResponse":      {"internal/api/admin", "ActivePlaybackResponse"},
		"PlaybackDecisionSummary":     {"internal/core/playback", "DecisionSummary"},
		"PlaybackDecisionTrace":       {"internal/core/playback", "DecisionTrace"},
		"PlaybackDiagnosticsResponse": {"internal/api/admin", "PlaybackDiagnosticsResponse"},
		"MetadataOrdering":            {"internal/kernel/metacodec", "Ordering"},
		"MetadataEntityRef":           {"internal/kernel/metacodec", "EntityRef"},
		"CanonicalMetadata":           {"internal/kernel/metacodec", "CanonicalMetadata"},
		"MetadataDocument":            {"internal/api/admin", "MetadataDocument"},
		"UpdateMetadataRequest":       {"internal/api/admin", "UpdateMetadataRequest"},
		"MetadataProvidersResponse":   {"internal/api/admin", "MetadataProvidersResponse"},
		"MetadataCandidate":           {"internal/api/admin", "MetadataCandidate"},
		"MetadataSearchResponse":      {"internal/api/admin", "MetadataSearchResponse"},
		"ScrapeMetadataRequest":       {"internal/api/admin", "ScrapeMetadataRequest"},
		"UnlockMetadataFieldsRequest": {"internal/api/admin", "UnlockMetadataFieldsRequest"},
		"MergeItemsRequest":           {"internal/api/admin", "MergeItemsRequest"},
		"MergeItemsResult":            {"internal/api/admin", "MergeItemsResult"},
		"EditionState":                {"internal/core/catalog", "EditionState"},
		"EditionUpdate":               {"internal/api/admin", "EditionUpdateRequest"},
		"SplitVersionRequest":         {"internal/api/admin", "SplitVersionRequest"},
		"SplitVersionResult":          {"internal/api/admin", "SplitVersionResult"},
		"WebhookFolderRef":            {"internal/api/admin", "webhookFolderRef"},
		"WebhookPathRef":              {"internal/api/admin", "webhookPathRef"},
		"WebhookFileRef":              {"internal/api/admin", "webhookFileRef"},
		"WebhookIngestRequest":        {"internal/api/admin", "WebhookIngestRequest"},
		"WebhookIngestResponse":       {"internal/api/admin", "WebhookIngestResponse"},
		"MediaDiagnosticsSummary":     {"internal/core/catalog/diagnostics", "MediaDiagnosticsSummary"},
		"MediaDiagnosticEntry":        {"internal/core/catalog/diagnostics", "MediaDiagnosticEntry"},
		"MediaDuplicateItem":          {"internal/core/catalog/diagnostics", "MediaDuplicateItem"},
		"MediaDuplicateGroup":         {"internal/core/catalog/diagnostics", "MediaDuplicateGroup"},
		"MediaDiagnosticsReport":      {"internal/core/catalog/diagnostics", "MediaDiagnosticsReport"},
		"ReprobeAssetResponse":        {"internal/api/admin", "ReprobeAssetResponse"},
		"ReprobeLibraryRequest":       {"internal/api/admin", "ReprobeLibraryRequest"},
		"ReprobeLibraryResponse":      {"internal/api/admin", "ReprobeLibraryResponse"},
		"RescrapeItemResponse":        {"internal/api/admin", "RescrapeItemResponse"},
		"ReimportSidecarsResponse":    {"internal/api/admin", "ReimportSidecarsResponse"},
	}

	pkgCache := make(map[string]*parsedPkgStructs)
	loadPkg := func(pkgRel string) *parsedPkgStructs {
		if p, ok := pkgCache[pkgRel]; ok {
			return p
		}
		p := parseGoPackageStructs(t, filepath.Join(root, filepath.FromSlash(pkgRel)))
		pkgCache[pkgRel] = p
		return p
	}

	specs := []struct {
		name      string
		specPath  string
		apiPkg    string
		mapping   map[string]goStructRef
		skipGoDTO map[string]bool
	}{
		{
			name:     "v1",
			specPath: "docs/api/v1-openapi.yaml",
			apiPkg:   "internal/api/v1",
			mapping:  v1Map,
			skipGoDTO: map[string]bool{
				// Internal service interface parameter (decoded from UploadExternalSubtitleRequest).
				"ExternalSubtitleUpload": true,
			},
		},
		{
			name:      "admin_v1",
			specPath:  "docs/api/admin-v1-openapi.yaml",
			apiPkg:    "internal/api/admin",
			mapping:   adminMap,
			skipGoDTO: map[string]bool{},
		},
	}

	parsedSpecs := make(map[string]map[string]archlint.OpenAPISchemaInfo, len(specs))

	for _, sp := range specs {
		raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(sp.specPath)))
		if err != nil {
			t.Fatalf("read %s: %v", sp.specPath, err)
		}
		schemas, err := archlint.ParseOpenAPISchemas(raw)
		if err != nil {
			t.Fatalf("parse %s: %v", sp.specPath, err)
		}
		parsedSpecs[sp.name] = schemas

		t.Run(sp.name, func(t *testing.T) {
			// 1. Every OpenAPI object schema must have a Go DTO mapping.
			schemaNames := make([]string, 0, len(schemas))
			for name := range schemas {
				schemaNames = append(schemaNames, name)
			}
			sort.Strings(schemaNames)

			mappedAPIStructs := make(map[string]bool)
			for _, ref := range sp.mapping {
				if ref.pkg == sp.apiPkg {
					mappedAPIStructs[ref.name] = true
				}
			}

			for _, schemaName := range schemaNames {
				info := schemas[schemaName]
				if !info.IsObject {
					continue
				}
				ref, ok := sp.mapping[schemaName]
				if !ok {
					t.Errorf("%s: OpenAPI object schema %q is not mapped in TestOpenAPIGoSchemaParity", sp.specPath, schemaName)
					continue
				}
				goFields := extractStructJSONFields(t, loadPkg, ref.pkg, ref.name, 0)
				if len(goFields) == 0 {
					t.Errorf("%s: Go struct %s.%s for OpenAPI schema %q produced 0 JSON fields", sp.specPath, ref.pkg, ref.name, schemaName)
					continue
				}
				for f := range goFields {
					if !info.Properties[f] {
						t.Errorf("%s: schema %q is missing JSON field %q present on Go struct %s.%s", sp.specPath, schemaName, f, ref.pkg, ref.name)
					}
				}
				for prop := range info.Properties {
					if !goFields[prop] {
						t.Errorf("%s: schema %q documents extra property %q absent from Go struct %s.%s", sp.specPath, schemaName, prop, ref.pkg, ref.name)
					}
				}
			}

			// 2. Every mapped schema must exist in the OpenAPI spec.
			for schemaName := range sp.mapping {
				if _, ok := schemas[schemaName]; !ok {
					t.Errorf("%s: mapped schema %q does not exist in components.schemas", sp.specPath, schemaName)
				}
			}

			// 3. Every JSON-tagged DTO struct declared in internal/api/{v1,admin} must be covered.
			apiPkg := loadPkg(sp.apiPkg)
			apiStructNames := make([]string, 0, len(apiPkg.structs))
			for name := range apiPkg.structs {
				apiStructNames = append(apiStructNames, name)
			}
			sort.Strings(apiStructNames)
			for _, name := range apiStructNames {
				if sp.skipGoDTO[name] || mappedAPIStructs[name] {
					continue
				}
				if hasExplicitJSONTag(apiPkg.structs[name].st) {
					t.Errorf("%s: JSON-tagged DTO struct %s.%s is not mapped to any OpenAPI schema in %s", sp.specPath, sp.apiPkg, name, sp.specPath)
				}
			}
		})
	}

	// 4. Shared component schemas present in both v1 and admin-v1 must stay aligned.
	t.Run("cross_spec_shared_schemas", func(t *testing.T) {
		v1Schemas := parsedSpecs["v1"]
		adminSchemas := parsedSpecs["admin_v1"]
		sharedNames := []string{"ErrorEnvelope", "User"}
		for _, name := range sharedNames {
			a, okA := v1Schemas[name]
			b, okB := adminSchemas[name]
			if !okA || !okB {
				t.Errorf("shared schema %q missing from v1 (%v) or admin_v1 (%v)", name, okA, okB)
				continue
			}
			if !mapsEqualBool(a.Properties, b.Properties) {
				t.Errorf("shared schema %q properties drifted between v1 (%v) and admin_v1 (%v)", name, sortedKeys(a.Properties), sortedKeys(b.Properties))
			}
			if !mapsEqualBool(a.Required, b.Required) {
				t.Errorf("shared schema %q required fields drifted between v1 (%v) and admin_v1 (%v)", name, sortedKeys(a.Required), sortedKeys(b.Required))
			}
		}
	})
}

func parseGoPackageStructs(t *testing.T, dir string) *parsedPkgStructs {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir %s: %v", dir, err)
	}
	res := &parsedPkgStructs{
		structs: make(map[string]parsedStructDecl),
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		filePath := filepath.Join(dir, entry.Name())
		file, err := parser.ParseFile(fset, filePath, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", filePath, err)
		}
		imports := make(map[string]string, len(file.Imports))
		for _, imp := range file.Imports {
			impPath := strings.Trim(imp.Path.Value, `"`)
			if !strings.HasPrefix(impPath, modulePath+"/") {
				continue
			}
			relPkg := strings.TrimPrefix(impPath, modulePath+"/")
			alias := filepath.Base(relPkg)
			if imp.Name != nil {
				alias = imp.Name.Name
			}
			imports[alias] = relPkg
		}
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.TYPE {
				continue
			}
			for _, spec := range gen.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok {
					continue
				}
				if st, ok := ts.Type.(*ast.StructType); ok {
					res.structs[ts.Name.Name] = parsedStructDecl{
						st:      st,
						imports: imports,
					}
				}
			}
		}
	}
	return res
}

func extractStructJSONFields(
	t *testing.T,
	loadPkg func(pkgRel string) *parsedPkgStructs,
	pkgRel, structName string,
	depth int,
) map[string]bool {
	t.Helper()
	if depth > 8 {
		return nil
	}
	pkg := loadPkg(pkgRel)
	decl, ok := pkg.structs[structName]
	if !ok {
		t.Errorf("Go struct %s.%s not found", pkgRel, structName)
		return nil
	}
	fields := make(map[string]bool)
	if decl.st.Fields == nil {
		return fields
	}
	for _, f := range decl.st.Fields.List {
		tagName, skip, hasTag := parseJSONTagName(f.Tag)
		if skip {
			continue
		}
		// Embedded field
		if len(f.Names) == 0 {
			if hasTag && tagName != "" {
				fields[tagName] = true
				continue
			}
			embPkg, embName, ok := resolveEmbeddedStruct(pkgRel, decl.imports, f.Type)
			if ok {
				for subField := range extractStructJSONFields(t, loadPkg, embPkg, embName, depth+1) {
					fields[subField] = true
				}
			}
			continue
		}
		for _, ident := range f.Names {
			if !ast.IsExported(ident.Name) {
				continue
			}
			if hasTag && tagName != "" {
				fields[tagName] = true
			} else {
				fields[ident.Name] = true
			}
		}
	}
	return fields
}

func resolveEmbeddedStruct(curPkg string, imports map[string]string, expr ast.Expr) (string, string, bool) {
	if star, ok := expr.(*ast.StarExpr); ok {
		expr = star.X
	}
	switch x := expr.(type) {
	case *ast.Ident:
		return curPkg, x.Name, true
	case *ast.SelectorExpr:
		if pkgIdent, ok := x.X.(*ast.Ident); ok {
			if relPkg, ok := imports[pkgIdent.Name]; ok {
				return relPkg, x.Sel.Name, true
			}
		}
	}
	return "", "", false
}

func parseJSONTagName(tagLit *ast.BasicLit) (name string, skip bool, hasTag bool) {
	if tagLit == nil {
		return "", false, false
	}
	raw := strings.Trim(tagLit.Value, "`")
	st := reflect.StructTag(raw)
	tagVal, ok := st.Lookup("json")
	if !ok {
		return "", false, false
	}
	if tagVal == "-" {
		return "", true, true
	}
	head, _, _ := strings.Cut(tagVal, ",")
	return head, false, true
}

func hasExplicitJSONTag(st *ast.StructType) bool {
	if st == nil || st.Fields == nil {
		return false
	}
	for _, f := range st.Fields.List {
		_, skip, hasTag := parseJSONTagName(f.Tag)
		if hasTag && !skip {
			return true
		}
	}
	return false
}

func mapsEqualBool(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
