package helperwire

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not find repo root containing go.mod")
		}
		dir = parent
	}
}

// TestGeneratedHelperWireIDLInSync verifies that both Go (wire_types_gen.go,
// job_specs_gen.go) and Rust (wire_types_gen.rs, job_specs_gen.rs) wire files
// are byte-for-byte up-to-date with internal/kernel/helperwire/schema.json and
// that live Go struct JSON tags match the schema verbatim.
func TestGeneratedHelperWireIDLInSync(t *testing.T) {
	root := repoRoot(t)

	cmd := exec.Command("go", "run", "./scripts/gen-helperwire.go", "--check")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("wire IDL drift detected (run: go run ./scripts/gen-helperwire.go): %v\n%s", err, string(out))
	}

	raw, err := os.ReadFile(filepath.Join(root, "internal", "kernel", "helperwire", "schema.json"))
	if err != nil {
		t.Fatalf("read schema.json: %v", err)
	}
	type schemaField struct {
		Go   string `json:"go"`
		JSON string `json:"json"`
	}
	type schemaStruct struct {
		GoName string        `json:"go_name"`
		Fields []schemaField `json:"fields"`
	}
	var schema struct {
		MessageFields   []schemaField  `json:"message_fields"`
		ReadyPayload    []schemaField  `json:"ready_payload"`
		SegmentWindow   []schemaField  `json:"segment_window"`
		JobStartPayload []schemaField  `json:"job_start_payload"`
		JobSpecs        []schemaStruct `json:"job_specs"`
		JobResults      []schemaStruct `json:"job_results"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatalf("unmarshal schema.json: %v", err)
	}

	assertStructTags := func(name string, rt reflect.Type, expected []schemaField) {
		t.Helper()
		if rt.NumField() != len(expected) {
			t.Fatalf("%s field count = %d, schema has %d", name, rt.NumField(), len(expected))
		}
		for i, want := range expected {
			sf := rt.Field(i)
			if sf.Name != want.Go {
				t.Errorf("%s field %d name = %q, want %q", name, i, sf.Name, want.Go)
			}
			tagName := strings.Split(sf.Tag.Get("json"), ",")[0]
			if tagName != want.JSON {
				t.Errorf("%s.%s json tag = %q, want %q", name, sf.Name, tagName, want.JSON)
			}
		}
	}

	assertStructTags("Message", reflect.TypeOf(Message{}), schema.MessageFields)
	assertStructTags("ReadyPayload", reflect.TypeOf(ReadyPayload{}), schema.ReadyPayload)
	assertStructTags("SegmentWindow", reflect.TypeOf(SegmentWindow{}), schema.SegmentWindow)
	assertStructTags("JobStartPayload", reflect.TypeOf(JobStartPayload{}), schema.JobStartPayload)

	jobTypes := map[string]reflect.Type{
		// Job specs
		"ProbeSpec":            reflect.TypeOf(ProbeSpec{}),
		"ExtractSubsSpec":      reflect.TypeOf(ExtractSubsSpec{}),
		"BuildBIFSpec":         reflect.TypeOf(BuildBIFSpec{}),
		"DetectMarkersSpec":    reflect.TypeOf(DetectMarkersSpec{}),
		"AnalyzeVideoSpec":     reflect.TypeOf(AnalyzeVideoSpec{}),
		"AnalyzeTimelineSpec":  reflect.TypeOf(AnalyzeTimelineSpec{}),
		"ResizeImageSpec":      reflect.TypeOf(ResizeImageSpec{}),
		"SubsetFontSpec":       reflect.TypeOf(SubsetFontSpec{}),
		"ScanFontNamesSpec":    reflect.TypeOf(ScanFontNamesSpec{}),
		"BuildIndexSpec":       reflect.TypeOf(BuildIndexSpec{}),
		"RemuxInitSpec":        reflect.TypeOf(RemuxInitSpec{}),
		"RemuxSegmentSpec":     reflect.TypeOf(RemuxSegmentSpec{}),
		"RemuxRawAudioSpec":    reflect.TypeOf(RemuxRawAudioSpec{}),
		"ExtractTextSubsSpec":  reflect.TypeOf(ExtractTextSubsSpec{}),
		"ExtractPGSWindowSpec": reflect.TypeOf(ExtractPGSWindowSpec{}),
		"SeekSpec":             reflect.TypeOf(SeekSpec{}),
		"CapturePosterSpec":    reflect.TypeOf(CapturePosterSpec{}),
		"BuildPreviewClipSpec": reflect.TypeOf(BuildPreviewClipSpec{}),
		// Job results
		"ProbeStreamFact":        reflect.TypeOf(ProbeStreamFact{}),
		"ProbeChapterFact":       reflect.TypeOf(ProbeChapterFact{}),
		"ProbeResult":            reflect.TypeOf(ProbeResult{}),
		"DetectedMarker":         reflect.TypeOf(DetectedMarker{}),
		"DetectMarkersOutput":    reflect.TypeOf(DetectMarkersOutput{}),
		"AnalyzeVideoOutput":     reflect.TypeOf(AnalyzeVideoOutput{}),
		"SubsetFontOutput":       reflect.TypeOf(SubsetFontOutput{}),
		"ScannedFontFace":        reflect.TypeOf(ScannedFontFace{}),
		"ScanFontNamesOutput":    reflect.TypeOf(ScanFontNamesOutput{}),
		"IndexColorInfo":         reflect.TypeOf(IndexColorInfo{}),
		"IndexVideoTrack":        reflect.TypeOf(IndexVideoTrack{}),
		"IndexAudioTrack":        reflect.TypeOf(IndexAudioTrack{}),
		"IndexSubtitleTrack":     reflect.TypeOf(IndexSubtitleTrack{}),
		"IndexKeyframe":          reflect.TypeOf(IndexKeyframe{}),
		"IndexSegmentSpec":       reflect.TypeOf(IndexSegmentSpec{}),
		"BuildIndexResult":       reflect.TypeOf(BuildIndexResult{}),
		"RemuxInitResult":        reflect.TypeOf(RemuxInitResult{}),
		"RemuxSegmentResult":     reflect.TypeOf(RemuxSegmentResult{}),
		"RemuxRawAudioResult":    reflect.TypeOf(RemuxRawAudioResult{}),
		"ExtractTextSubsResult":  reflect.TypeOf(ExtractTextSubsResult{}),
		"ExtractPGSWindowResult": reflect.TypeOf(ExtractPGSWindowResult{}),
		"CapturePosterOutput":    reflect.TypeOf(CapturePosterOutput{}),
		"BuildPreviewClipOutput": reflect.TypeOf(BuildPreviewClipOutput{}),
	}

	seen := make(map[string]bool, len(jobTypes))
	for _, st := range append(append([]schemaStruct(nil), schema.JobSpecs...), schema.JobResults...) {
		rt, ok := jobTypes[st.GoName]
		if !ok {
			t.Fatalf("schema defines %q which is missing from TestGeneratedHelperWireIDLInSync jobTypes map", st.GoName)
		}
		seen[st.GoName] = true
		assertStructTags(st.GoName, rt, st.Fields)
	}
	for name := range jobTypes {
		if !seen[name] {
			t.Errorf("jobTypes map includes %q which is not present in schema.json", name)
		}
	}
}
