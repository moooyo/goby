package backuppg

import (
	"encoding/binary"
	"encoding/json"
	"testing"

	"github.com/moooyo/goby/internal/introskipper"
	"github.com/moooyo/goby/internal/library"
)

func TestAnalysisArchiveIntroSkipperFormatsRespectSchemaBoundary(t *testing.T) {
	for _, execution := range []int{1, 2, 3, 4, 5, 6, 7} {
		raw, _ := json.Marshal(struct{ Version int }{execution})
		if validAnalysisStateExecutionVersion(raw, 1) != (execution == 6) {
			t.Fatalf("changed execution version boundary for %d", execution)
		}
	}
	if !validAnalysisStateResultVersion(introskipper.Version, 1) {
		t.Fatal("rejected native intro skipper result version")
	}
	if validAnalysisStateResultVersion("introdetect-v5", 1) {
		t.Fatal("admitted retired v5 result format")
	}
	for codec := uint16(1); codec <= 5; codec++ {
		payload := make([]byte, 72)
		copy(payload, "GAFB")
		binary.LittleEndian.PutUint16(payload[4:6], codec)
		if validAnalysisStateFeatureVersion(payload, 1) != (codec == 4) {
			t.Fatalf("changed feature codec boundary for %d", codec)
		}
	}
	for _, raw := range []string{"", "null", `{}`, `{"Version":0}`, `{"Version":-1}`, `{"Version":"6"}`} {
		if validAnalysisStateExecutionVersion([]byte(raw), 1) {
			t.Fatalf("invalid execution version was accepted: %s", raw)
		}
	}
	if validAnalysisStateFeatureVersion([]byte("GAFB"), 1) {
		t.Fatal("an incomplete feature header was accepted")
	}
}

func TestAnalysisArchiveIntroSkipperSettingsRequireExactFields(t *testing.T) {
	current := library.DefaultAnalysisProfile()
	legacy := current
	legacy.IntroSkipper = introskipper.Options{}
	options, err := json.Marshal(current.IntroSkipper)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateAnalysisStateProfile(legacy, options, 1); err != nil {
		t.Fatalf("rejected a complete explicit profile: %v", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(options, &fields); err != nil {
		t.Fatal(err)
	}
	for field := range fields {
		original := fields[field]
		delete(fields, field)
		raw, _ := json.Marshal(fields)
		if validateAnalysisStateProfile(legacy, raw, 1) == nil {
			t.Fatalf("invented a default for missing %s", field)
		}
		fields[field] = original
	}
	for _, raw := range [][]byte{nil, []byte("null"), []byte("{}"), append(append([]byte(nil), options[:len(options)-1]...), []byte(`,"Unknown":1}`)...)} {
		if validateAnalysisStateProfile(legacy, raw, 1) == nil {
			t.Fatalf("accepted malformed options: %s", raw)
		}
	}
	legacy.PreviewIntervalSeconds = 1
	if validateAnalysisStateProfile(legacy, options, 54) == nil {
		t.Fatal("new options bypassed existing profile bounds")
	}
}
