package backuppg

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/introskipper"
	"github.com/moooyo/goby/internal/library"
)

func TestAnalysisCreditsArchiveGatePreservesContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := validateAnalysisCreditsState(ctx, nil, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("lost cancellation: %v", err)
	}
	if err := validateAnalysisCreditsState(context.Background(), nil, 1); !errors.Is(err, ErrDatabase) {
		t.Fatalf("expected ErrDatabase for nil tx: %v", err)
	}
}

func creditsArchiveAdmission(t *testing.T, execution library.AnalysisExecutionProfile) ([]byte, []byte, string) {
	t.Helper()
	profile := library.DefaultAnalysisProfile()
	profileRaw, err := json.Marshal(profile)
	if err != nil {
		t.Fatal(err)
	}
	executionRaw, err := json.Marshal(execution)
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := json.Marshal(struct {
		Version         int
		Revision, Epoch int64
		Profile         library.AnalysisProfile
		Execution       library.AnalysisExecutionProfile
	}{6, 1, 1, profile, execution})
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(canonical)
	return profileRaw, executionRaw, hex.EncodeToString(digest[:])
}

func creditsArchiveExecution() library.AnalysisExecutionProfile {
	return library.AnalysisExecutionProfile{Version: 6, Available: true,
		FFmpegSHA256: strings.Repeat("a", 64), FFprobeSHA256: strings.Repeat("b", 64), FingerprintSHA256: strings.Repeat("c", 64),
		DetectorVersion: introskipper.CreditsVersion, IntroProfile: "archive-credits-tools-v1", IntroSkipperOptions: library.DefaultAnalysisProfile().IntroSkipper}
}

func TestAnalysisCreditsArchiveKeepsV6TaskBoundaries(t *testing.T) {
	credits := creditsArchiveExecution()
	intro := credits
	intro.FFprobeSHA256, intro.FingerprintSHA256, intro.DetectorVersion = "", intro.FFmpegSHA256, introskipper.Version
	unavailable := library.AnalysisExecutionProfile{Version: 6, UnavailableReason: "dependencies_unavailable"}
	for _, value := range []struct {
		name, key string
		execution library.AnalysisExecutionProfile
		valid     bool
	}{
		{"credits", library.TaskCreditsAnalysisKey, credits, true},
		{"intro", library.TaskIntroAnalysisKey, intro, true},
		{"credits_as_intro", library.TaskIntroAnalysisKey, credits, false},
		{"intro_as_credits", library.TaskCreditsAnalysisKey, intro, false},
		{"credits_as_preview", library.TaskPreviewGenerationKey, credits, false},
		{"unavailable_credits", library.TaskCreditsAnalysisKey, unavailable, true},
		{"unavailable_intro", library.TaskIntroAnalysisKey, unavailable, true},
	} {
		profile, execution, fingerprint := creditsArchiveAdmission(t, value.execution)
		if validAnalysisStateAdmission(value.key, profile, execution, 1, 1, fingerprint, 1) != value.valid {
			t.Fatalf("reinterpreted %s admission", value.name)
		}
	}
	for _, resultVersion := range []string{introskipper.CreditsVersion, library.AnalysisCreditsResultVersion} {
		if !validAnalysisStateResultVersion(resultVersion, 1) {
			t.Fatalf("rejected credits result format %s", resultVersion)
		}
	}
}

func TestAnalysisCreditsArchiveRequiresTheEntireExplicitV6WireShape(t *testing.T) {
	for _, execution := range []library.AnalysisExecutionProfile{creditsArchiveExecution(), {Version: 6, UnavailableReason: "dependencies_unavailable"}} {
		profile, raw, fingerprint := creditsArchiveAdmission(t, execution)
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil {
			t.Fatal("decode v6 execution fixture")
		}
		for field, original := range fields {
			delete(fields, field)
			missing, _ := json.Marshal(fields)
			if validAnalysisStateAdmission(library.TaskCreditsAnalysisKey, profile, missing, 1, 1, fingerprint, 59) {
				t.Fatalf("credits archive silently defaulted missing v6 field %s", field)
			}
			fields[field] = original
		}
	}
}
