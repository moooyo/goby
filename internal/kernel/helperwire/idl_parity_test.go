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

// TestGeneratedHelperWireIDLInSync verifies that both Go (wire_types_gen.go)
// and Rust (wire_types_gen.rs) wire files are byte-for-byte up-to-date with
// internal/kernel/helperwire/schema.json and that live Go struct JSON tags
// match the schema verbatim.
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
	var schema struct {
		MessageFields   []struct{ Go, JSON string } `json:"message_fields"`
		ReadyPayload    []struct{ Go, JSON string } `json:"ready_payload"`
		SegmentWindow   []struct{ Go, JSON string } `json:"segment_window"`
		JobStartPayload []struct{ Go, JSON string } `json:"job_start_payload"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatalf("unmarshal schema.json: %v", err)
	}

	assertStructTags := func(name string, rt reflect.Type, expected []struct{ Go, JSON string }) {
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
}
