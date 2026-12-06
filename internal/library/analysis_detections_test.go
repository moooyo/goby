package library

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
)

func analysisDetectionTestJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestStoredAnalysisAuditPointerBranchesAndDecisionBounds(t *testing.T) {
	for _, action := range []string{"accept", "reject", "reset"} {
		decision := AnalysisDecision{Revision: "0", ManualRevision: "0", SourceRevision: "source-revision", Action: action}
		evidence := AnalysisAuditEvidence{Decision: &decision}
		raw := analysisDetectionTestJSON(t, evidence)
		if err := ValidateStoredAnalysisAudit(raw, action); err != nil {
			t.Fatalf("decision with null result was rejected: %v", err)
		}
		for _, malformed := range [][]byte{
			[]byte(`{"Result":null,"Decision":null}`), []byte(`{"Decision":null}`), []byte(`{"Result":null}`),
			append([]byte(`{"Unknown":0,`), raw[1:]...),
			bytes.Replace(raw, []byte(`"Result":null`), []byte(`"Result":null,"Result":null`), 1),
			bytes.Replace(raw, []byte(`"Decision":{`), []byte(`"Decision":{"Unknown":0,`), 1),
			bytes.Replace(raw, []byte(`"ManualRevision":"0"`), []byte(`"ManualRevision":"0","ManualRevision":"0"`), 1),
			bytes.Replace(raw, []byte(`"ManualRevision":"0"`), []byte(`"ManualRevision":null`), 1),
			bytes.Replace(raw, []byte(`"SourceRevision":"source-revision"`), []byte(`"SourceRevision":""`), 1),
			bytes.Replace(raw, []byte(`"SourceRevision":"source-revision"`), []byte(`"sourceRevision":"source-revision"`), 1),
		} {
			if err := ValidateStoredAnalysisAudit(malformed, action); !errors.Is(err, ErrInvalidInput) {
				t.Fatal("ambiguous audit branch JSON was admitted")
			}
		}
		for _, revision := range []string{"", "-1", "01", "-0", "9223372036854775808"} {
			invalid := decision
			invalid.Revision = revision
			if err := ValidateStoredAnalysisAudit(analysisDetectionTestJSON(t, AnalysisAuditEvidence{Decision: &invalid}), action); !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("invalid decision revision %q was admitted", revision)
			}
			invalid = decision
			invalid.ManualRevision = revision
			if err := ValidateStoredAnalysisAudit(analysisDetectionTestJSON(t, AnalysisAuditEvidence{Decision: &invalid}), action); !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("invalid manual CAS revision %q was admitted", revision)
			}
		}
		decision.Action = "different-action"
		if err := ValidateStoredAnalysisAudit(analysisDetectionTestJSON(t, AnalysisAuditEvidence{Decision: &decision}), action); !errors.Is(err, ErrInvalidInput) {
			t.Fatal("audit action differs from its decision")
		}
	}
	work, result := analysisIntroSkipperTestWork()
	values, err := validateAnalysisIntroSkipperResultForWork(work, result)
	if err != nil {
		t.Fatal(err)
	}
	value := values[work.Sources[0].ItemID]
	decision := AnalysisDecision{Revision: "1", ManualRevision: "0", SourceRevision: "source-revision", Action: "accept"}
	if err := ValidateStoredAnalysisAudit(analysisDetectionTestJSON(t, AnalysisAuditEvidence{Result: &value, Decision: &decision}), "qualified"); !errors.Is(err, ErrInvalidInput) {
		t.Fatal("result audit contains an unrelated decision branch")
	}
	if err := ValidateStoredAnalysisAudit(analysisDetectionTestJSON(t, AnalysisAuditEvidence{}), "qualified"); !errors.Is(err, ErrInvalidInput) {
		t.Fatal("result audit omitted its result evidence")
	}
	if err := ValidateStoredAnalysisAudit(analysisDetectionTestJSON(t, AnalysisAuditEvidence{Result: &value}), "no_result"); !errors.Is(err, ErrInvalidInput) {
		t.Fatal("result audit action differs from its stored state")
	}
	value.Episode.Reasons = nil
	if err := ValidateStoredAnalysisAudit(analysisDetectionTestJSON(t, AnalysisAuditEvidence{Result: &value, Decision: &decision}), "accept"); !errors.Is(err, ErrInvalidInput) {
		t.Fatal("a decision audit bypassed validation of its present result")
	}
	if err := ValidateStoredAnalysisAudit(analysisDetectionTestJSON(t, AnalysisAuditEvidence{Decision: &decision}), "unknown"); !errors.Is(err, ErrInvalidInput) {
		t.Fatal("unknown audit action was admitted")
	}
}
