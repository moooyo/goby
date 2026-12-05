package backuppg

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestManagedMetadataAndHostStatusCatalogPreservesSchema92AndExtendsRuntimeConstraint(t *testing.T) {
	previous, prefix, err := loadCatalog(92, "managed_metadata_host_status_catalog")
	if err != nil {
		t.Fatal("load the published schema92 catalog", err)
	}
	current, migrations, err := loadCatalog(93, "managed_metadata_host_status_catalog")
	if err != nil {
		t.Fatal("load the observed schema93 catalog", err)
	}
	if len(prefix) != 92 || len(migrations) != 93 ||
		prefix[91].Name != "0092_detached_subtitles.sql" ||
		!equalJSON(prefix, migrations[:92]) || migrations[92].Name != "0093_managed_metadata_and_host_status.sql" ||
		previous.SHA256 == current.SHA256 || !equalJSON(previous.Tables, current.Tables) ||
		!equalJSON(previous.Sequences, current.Sequences) || !equalJSON(previous.Constraints, current.Constraints) {
		t.Fatal("schema93 changed the published schema92 witness, migration prefix, row shapes, or sequence/foreign-key ownership")
	}

	previousGroups := []string{
		"Network", "Hardware", "Threads", "H264", "HEVC", "SoftwareToneMapping", "VulkanToneMapping",
		"Transcoding", "TranscodingTempPath", "SoftwareToneMapOptions", "CodecConfigurations",
		"EnableThrottling", "ExtractionThreadCount", "CodecProfileLimits", "SubtitleOptions",
		"GeneratedHLSWindows", "EnableVideoPlaybackTranscoding", "EnableAudioPlaybackTranscoding", "EnablePlaybackRemuxing",
	}
	addedGroups := []string{"MetadataDir", "HostStatusEnabled", "HostStatusMediaStorage"}
	allGroups := append(append([]string{}, previousGroups...), addedGroups...)

	before := backendReviewCatalogObjects(t, 92)
	after := backendReviewCatalogObjects(t, 93)
	if len(before) != len(after) {
		t.Fatal("schema93 changed the schema object inventory")
	}
	changed := make(map[string]int)
	for index, object := range after {
		prior := before[index]
		if object.Kind != prior.Kind || object.Name != prior.Name {
			t.Fatalf("schema93 omitted or reordered an object: %s %s", object.Kind, object.Name)
		}
		if equalJSON(object, prior) {
			continue
		}
		var previousValue, currentValue map[string]json.RawMessage
		if json.Unmarshal(prior.Value, &previousValue) != nil || json.Unmarshal(object.Value, &currentValue) != nil {
			t.Fatal("decode catalog object")
		}
		switch {
		case object.Kind == "column" && object.Name == "managed_settings.00013":
			assertManagedTranscodingCatalogDefault(t, previousValue["default"], previousGroups)
			assertManagedTranscodingCatalogDefault(t, currentValue["default"], allGroups)
			currentValue["default"] = previousValue["default"]
		case object.Kind == "constraint" && object.Name == "managed_settings.managed_runtime_overrides_shape":
			var legacy, extended string
			if json.Unmarshal(previousValue["definition"], &legacy) != nil ||
				json.Unmarshal(currentValue["definition"], &extended) != nil ||
				!strings.HasPrefix(legacy, "CHECK (") || !strings.HasSuffix(legacy, ")") ||
				!strings.Contains(extended, strings.TrimSuffix(strings.TrimPrefix(legacy, "CHECK ("), ")")) {
				t.Fatal("schema93 lost the exact published schema92 runtime branches")
			}
			for _, group := range addedGroups {
				if strings.Contains(legacy, "'"+group+"'::text") {
					t.Fatalf("schema92 unexpectedly contained %s", group)
				}
			}
			inventory := "ARRAY['" + strings.Join(allGroups, "'::text, '") + "'::text]"
			if !strings.Contains(extended, "runtime_overrides ?& "+inventory) ||
				!strings.Contains(extended, "(runtime_overrides - "+inventory+") = '{}'::jsonb") ||
				!strings.Contains(extended, "'MetadataDir'::text") ||
				!strings.Contains(extended, "'HostStatusEnabled'::text") ||
				!strings.Contains(extended, "'HostStatusMediaStorage'::text") {
				t.Fatal("schema93 omitted its complete bounded 22-group contract")
			}
			currentValue["definition"] = previousValue["definition"]
		default:
			t.Fatalf("schema93 changed an unrelated object: %s %s", object.Kind, object.Name)
		}
		if !equalJSON(previousValue, currentValue) {
			t.Fatalf("schema93 changed runtime object metadata beyond its default or check: %s", object.Name)
		}
		changed[object.Name]++
	}
	if len(changed) != 2 || changed["managed_settings.00013"] != 1 ||
		changed["managed_settings.managed_runtime_overrides_shape"] != 1 {
		t.Fatal("schema93 omitted or duplicated its runtime default and constraint changes")
	}
	previousPlan, err := compiledRecoveryDropPlan(92)
	if err != nil {
		t.Fatal("load the published schema92 recovery drop plan", err)
	}
	currentPlan, err := compiledRecoveryDropPlan(93)
	if err != nil || !reflect.DeepEqual(previousPlan, currentPlan) {
		t.Fatal("schema93 changed the authenticated recovery object plan", err)
	}
}
