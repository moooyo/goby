package transcode

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestExecutionOptionsValidateClosedControls(t *testing.T) {
	for name, mutate := range map[string]func(*ExecutionOptions){
		"zero threads":                  func(v *ExecutionOptions) { v.Threads = 0 },
		"excess threads":                func(v *ExecutionOptions) { v.Threads = 65 },
		"preset fragment":               func(v *ExecutionOptions) { v.H264.Preset = "fast -f null" },
		"unselected preset":             func(v *ExecutionOptions) { v.HEVC.Preset = "unknown" },
		"unbounded CRF mode":            func(v *ExecutionOptions) { v.H264.RateControl = "crf" },
		"low CRF":                       func(v *ExecutionOptions) { v.H264.CRF = 0 },
		"high CRF":                      func(v *ExecutionOptions) { v.HEVC.CRF = 52 },
		"negative codec threads":        func(v *ExecutionOptions) { v.H264.ThreadCount, v.H264.ThreadCountSet = -1, true },
		"excess codec threads":          func(v *ExecutionOptions) { v.HEVC.ThreadCount, v.HEVC.ThreadCountSet = 17, true },
		"missing codec thread presence": func(v *ExecutionOptions) { v.H264.ThreadCount = 1 },
		"x264 file access":              func(v *ExecutionOptions) { v.H264.X264Options = "stats=/tmp/secret" },
		"x264 on hevc":                  func(v *ExecutionOptions) { v.HEVC.X264Options = "subme=0" },
	} {
		t.Run(name, func(t *testing.T) {
			value := DefaultExecutionOptions(2)
			mutate(&value)
			if err := ValidateExecutionOptions(value); !errors.Is(err, ErrInvalidExecution) {
				t.Fatalf("unsupported execution value accepted: %v", err)
			}
		})
	}
	for _, threads := range []int{1, 64} {
		for _, preset := range []string{"veryfast", "fast", "medium", "slow"} {
			for _, crf := range []int{18, 35} {
				value := DefaultExecutionOptions(threads)
				value.H264, value.HEVC = CPUQuality{Preset: preset, RateControl: "capped_crf", CRF: crf}, CPUQuality{Preset: preset, RateControl: "bitrate", CRF: crf}
				if err := ValidateExecutionOptions(value); err != nil {
					t.Fatalf("closed boundary rejected: %v", err)
				}
			}
		}
	}
}

func TestExecutionCaptureKeepsOnlyOutputAffectingIdentity(t *testing.T) {
	plan := commandPlan()
	baseline, err := CaptureExecution(plan, DefaultExecutionOptions(2))
	if err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*ExecutionOptions){
		"other codec":                   func(v *ExecutionOptions) { v.HEVC = CPUQuality{Preset: "slow", RateControl: "capped_crf", CRF: 18} },
		"dormant CRF":                   func(v *ExecutionOptions) { v.H264.CRF = 35 },
		"inactive software tone gate":   func(v *ExecutionOptions) { v.SoftwareToneMapping = false },
		"inactive Vulkan tone gate":     func(v *ExecutionOptions) { v.VulkanToneMapping = false },
		"inactive tone algorithm":       func(v *ExecutionOptions) { v.SoftwareToneMapOptions.SoftwareToneMapAlgorithm = "Reinhard" },
		"equivalent codec thread count": func(v *ExecutionOptions) { v.H264.ThreadCount, v.H264.ThreadCountSet = 2, true },
		"other codec thread count":      func(v *ExecutionOptions) { v.HEVC.ThreadCount, v.HEVC.ThreadCountSet = 1, true },
		"inactive boost":                func(v *ExecutionOptions) { v.DownMixAudioBoost = 2 },
	} {
		t.Run(name, func(t *testing.T) {
			options := DefaultExecutionOptions(2)
			change(&options)
			captured, err := CaptureExecution(plan, options)
			if err != nil || captured != baseline {
				t.Fatalf("inactive preference split output identity: %v", err)
			}
		})
	}
	for name, change := range map[string]func(*ExecutionOptions){
		"threads":                 func(v *ExecutionOptions) { v.Threads = 3 },
		"preset":                  func(v *ExecutionOptions) { v.H264.Preset = "fast" },
		"active CRF":              func(v *ExecutionOptions) { v.H264.RateControl = "capped_crf" },
		"codec threads":           func(v *ExecutionOptions) { v.H264.ThreadCount, v.H264.ThreadCountSet = 1, true },
		"automatic codec threads": func(v *ExecutionOptions) { v.H264.ThreadCountSet = true },
		"x264 options":            func(v *ExecutionOptions) { v.H264.X264Options = "subme=0" },
	} {
		t.Run(name, func(t *testing.T) {
			options := DefaultExecutionOptions(2)
			change(&options)
			captured, err := CaptureExecution(plan, options)
			if err != nil || captured == baseline {
				t.Fatalf("active preference failed to change output identity: %v", err)
			}
		})
	}
}

func TestExecutionCaptureGatesActualToneMapBackend(t *testing.T) {
	for _, backend := range []string{"", "vulkan"} {
		t.Run("backend="+backend, func(t *testing.T) {
			plan := commandPlan()
			plan.VideoFilters = VideoFilters{Backend: backend, ToneMap: "hdr10", SourceTransfer: "smpte2084", SourcePrimaries: "bt2020", SourceMatrix: "bt2020nc", SourceRange: "tv"}
			options := DefaultExecutionOptions(2)
			if backend == "" {
				options.SoftwareToneMapping = false
			} else {
				options.VulkanToneMapping = false
			}
			if got, err := CaptureExecution(plan, options); !errors.Is(err, ErrToneMappingDisabled) || got != plan {
				t.Fatal("disabled filter was admitted or changed the rejected plan")
			}
			options.SoftwareToneMapping, options.VulkanToneMapping = !options.SoftwareToneMapping, !options.VulkanToneMapping
			if _, err := CaptureExecution(plan, options); err != nil {
				t.Fatalf("unrelated tone backend disabled an admitted graph: %v", err)
			}
		})
	}
}

func TestExecutionRequiresCurrentExecutionVersion(t *testing.T) {
	plan := commandPlan()
	encoded, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Plan
	if err := json.Unmarshal(encoded, &decoded); err != nil || decoded != plan {
		t.Fatal("captured plan did not round trip unchanged")
	}
	for _, version := range []int{-1, 0, 1, 3} {
		invalid := plan
		invalid.ExecutionVersion = version
		if version == 0 {
			invalid.Execution = ExecutionOptions{}
		}
		if err := ValidatePlan(invalid); !errors.Is(err, ErrInvalidPlan) {
			t.Fatalf("unsupported execution version %d accepted", version)
		}
	}
	unversioned := plan
	unversioned.ExecutionVersion = 0
	if err := ValidatePlan(unversioned); !errors.Is(err, ErrInvalidPlan) {
		t.Fatal("unversioned execution context accepted")
	}
}

func TestExecutionPlanRejectsHiddenInactiveIdentityAndUsesCapturedThreads(t *testing.T) {
	plan, err := CaptureExecution(commandPlan(), DefaultExecutionOptions(3))
	if err != nil {
		t.Fatal(err)
	}
	threads, err := ExecutionThreads(plan)
	if err != nil || threads != 3 {
		t.Fatalf("ExecutionThreads = %d, %v; want 3", threads, err)
	}
	plan.Execution.HEVC.Preset = "slow"
	if err := ValidatePlan(plan); !errors.Is(err, ErrInvalidPlan) {
		t.Fatal("noncanonical inactive preference entered job identity")
	}
}
