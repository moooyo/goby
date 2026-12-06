package library

import (
	"bytes"
	"encoding/json"
	"io"
	"reflect"

	"github.com/moooyo/goby/internal/introskipper"
)

type AnalysisStoredIntervalFacts struct {
	StartTicks int64
	EndTicks   int64
}

type AnalysisStoredSupportFacts struct {
	EpisodeKey, SourceKey, ContentIdentity string
	Interval                               AnalysisStoredIntervalFacts
}

type AnalysisStoredCandidateFacts struct {
	Interval AnalysisStoredIntervalFacts
	GroupID  string
	Status   string
	Reasons  []string
	Support  []AnalysisStoredSupportFacts
}

type AnalysisStoredEpisodeFacts struct {
	EpisodeKey, SourceKey, ContentIdentity string
	Status                                 string
	Reasons                                []string
	Candidates                             []AnalysisStoredCandidateFacts
}

type AnalysisStoredResultFacts struct {
	Version string
	Episode AnalysisStoredEpisodeFacts
	Reason  string
}

type AnalysisStoredAuditFacts struct {
	Result   *AnalysisStoredResultFacts
	Decision *AnalysisDecision
}

func decodeAnalysisStoredResultWithNative(raw []byte) (AnalysisStoredResultFacts, *introskipper.Candidate, error) {
	if len(raw) > 131072 {
		return AnalysisStoredResultFacts{}, nil, ErrInvalidInput
	}
	var value AnalysisStoredIntroSkipperResult
	if analysisStrictJSON(raw, &value) != nil || validateAnalysisStoredIntroSkipperResult(value) != nil {
		return AnalysisStoredResultFacts{}, nil, ErrInvalidInput
	}
	return analysisIntroSkipperResultFacts(value), value.Episode.Candidate, nil
}

func analysisStoredFactsMatch(value AnalysisStoredResultFacts, status string, start, end *int64) bool {
	if value.Episode.Status != status {
		return false
	}
	var expectedStart, expectedEnd *int64
	if len(value.Episode.Candidates) != 0 {
		interval := value.Episode.Candidates[0].Interval
		expectedStart, expectedEnd = &interval.StartTicks, &interval.EndTicks
	}
	return reflect.DeepEqual(start, expectedStart) && reflect.DeepEqual(end, expectedEnd)
}

// ReadStoredAnalysisResult validates a stored intro-skipper detection record.
func ReadStoredAnalysisResult(raw []byte, status string, start, end *int64) (AnalysisStoredResultFacts, error) {
	value, _, err := decodeAnalysisStoredResultWithNative(raw)
	if err != nil || !analysisStoredFactsMatch(value, status, start, end) {
		return AnalysisStoredResultFacts{}, ErrInvalidInput
	}
	return value, nil
}

func analysisStoredAuditObject(raw []byte) (map[string]json.RawMessage, error) {
	if len(raw) > 131072 {
		return nil, ErrInvalidInput
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil, ErrInvalidInput
	}
	fields := make(map[string]json.RawMessage, 2)
	for decoder.More() {
		token, err := decoder.Token()
		key, valid := token.(string)
		if err != nil || !valid || key != "Result" && key != "Decision" || fields[key] != nil {
			return nil, ErrInvalidInput
		}
		var value json.RawMessage
		if decoder.Decode(&value) != nil {
			return nil, ErrInvalidInput
		}
		fields[key] = value
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') || len(fields) != 2 {
		return nil, ErrInvalidInput
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, ErrInvalidInput
	}
	return fields, nil
}

// ReadStoredAnalysisAudit validates a stored detection or decision audit record.
func ReadStoredAnalysisAudit(raw []byte, action string) (AnalysisStoredAuditFacts, error) {
	fields, err := analysisStoredAuditObject(raw)
	if err != nil {
		return AnalysisStoredAuditFacts{}, err
	}
	var value AnalysisStoredAuditFacts
	if !bytes.Equal(bytes.TrimSpace(fields["Result"]), []byte("null")) {
		result, _, err := decodeAnalysisStoredResultWithNative(fields["Result"])
		if err != nil {
			return AnalysisStoredAuditFacts{}, err
		}
		value.Result = &result
	}
	if !bytes.Equal(bytes.TrimSpace(fields["Decision"]), []byte("null")) {
		var decision AnalysisDecision
		if analysisStrictJSON(fields["Decision"], &decision) != nil {
			return AnalysisStoredAuditFacts{}, ErrInvalidInput
		}
		value.Decision = &decision
	}
	switch action {
	case "qualified", "review", "no_result":
		if value.Result == nil || value.Decision != nil || value.Result.Episode.Status != action {
			return AnalysisStoredAuditFacts{}, ErrInvalidInput
		}
	case "accept", "reject", "reset":
		if value.Decision == nil || value.Decision.Action != action || !analysisOpaque(value.Decision.SourceRevision, 256) {
			return AnalysisStoredAuditFacts{}, ErrInvalidInput
		}
		if _, err := analysisRevision(value.Decision.Revision); err != nil {
			return AnalysisStoredAuditFacts{}, ErrInvalidInput
		}
		if _, err := analysisRevision(value.Decision.ManualRevision); err != nil {
			return AnalysisStoredAuditFacts{}, ErrInvalidInput
		}
	default:
		return AnalysisStoredAuditFacts{}, ErrInvalidInput
	}
	return value, nil
}
