package config

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/transcode"
)

func transcodingConfigEnvironment(t *testing.T) {
	t.Helper()
	startupConfigEnvironment(t)
	for _, name := range []string{
		"GOBY_STARTUP_TIMEOUT", "GOBY_TRANSCODING_ENABLED", "GOBY_NATIVE_HLS_3S_PILOT", "GOBY_GENERATED_HLS_WINDOWS",
		"GOBY_ENABLE_VIDEO_PLAYBACK_TRANSCODING", "GOBY_ENABLE_AUDIO_PLAYBACK_TRANSCODING", "GOBY_ENABLE_PLAYBACK_REMUXING", "GOBY_TRANSCODE_CACHE",
		"GOBY_TRANSCODE_THREADS", "GOBY_TRANSCODE_MAX_JOBS", "GOBY_TRANSCODE_MAX_USER_JOBS",
		"GOBY_TRANSCODE_MAX_SESSION_JOBS", "GOBY_TRANSCODE_MAX_REMUX_JOBS", "GOBY_TRANSCODE_MAX_REMUX_USER_JOBS",
		"GOBY_TRANSCODE_MAX_REMUX_SESSION_JOBS", "GOBY_TRANSCODE_MAX_QUEUE_JOBS", "GOBY_TRANSCODE_MAX_RETAINED_JOBS",
		"GOBY_TRANSCODE_MAX_CACHE_BYTES", "GOBY_TRANSCODE_MAX_JOB_BYTES", "GOBY_TRANSCODE_MIN_FREE_BYTES",
		"GOBY_TRANSCODE_MAX_BITRATE", "GOBY_TRANSCODE_MAX_WIDTH", "GOBY_TRANSCODE_MAX_HEIGHT",
		"GOBY_TRANSCODE_MAX_AUDIO_CHANNELS", "GOBY_HW_DECODER", "GOBY_HW_ENCODER", "GOBY_HW_DEVICE", "GOBY_ALLOWED_AMD_DEVICES",
	} {
		t.Setenv(name, "")
	}
}

func TestTranscodingEnvironmentDefaultsAndExplicitDisable(t *testing.T) {
	transcodingConfigEnvironment(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	c := cfg.Transcoding
	if !c.Enabled || c.NativeHLS3SPilot || c.GeneratedHLSWindows || c.CacheDirectory != "/var/cache/goby/transcodes" ||
		c.Threads != 2 || c.MaxJobs != 2 || c.MaxUserJobs != 1 || c.MaxSessionJobs != 1 ||
		c.MaxRemuxJobs != 8 || c.MaxRemuxUserJobs != 4 || c.MaxRemuxSessionJobs != 2 ||
		c.MaxQueueJobs != 16 || c.MaxRetainedJobs != 128 || c.MaxCacheBytes != 20<<30 ||
		c.MaxJobBytes != 8<<30 || c.MinFreeBytes != 512<<20 || c.MaxBitrate != 20_000_000 ||
		c.MaxWidth != 1920 || c.MaxHeight != 1080 || c.MaxAudioChannels != 8 ||
		c.Hardware != (transcode.Hardware{Decode: "software", Encode: "software"}) {
		t.Fatalf("unexpected defaults: %+v", c)
	}
	t.Setenv("GOBY_TRANSCODING_ENABLED", "false")
	disabled, err := Load()
	if err != nil || disabled.Transcoding.Enabled || !disabled.Transcoding.ExplicitlyDisabled {
		t.Fatalf("disable conversion: enabled=%v, explicitlyDisabled=%v, error=%v", disabled.Transcoding.Enabled, disabled.Transcoding.ExplicitlyDisabled, err)
	}
	disabled.Transcoding.Enabled = true
	disabled.Transcoding.ExplicitlyDisabled = false
	if disabled.Transcoding != c {
		t.Fatal("disabling conversion discarded configured limits")
	}
	base := Config{
		DatabaseURL: "postgres://goby:fixture@localhost:5432/goby", PublicURL: "http://localhost:8096",
		ServerName: "Goby", StartupTimeout: time.Minute,
	}
	if err := base.Validate(); err != nil || base.Transcoding.Enabled {
		t.Fatalf("direct configuration must retain opt-in behavior: %v", err)
	}
	base.Transcoding.Enabled = true
	if err := base.Validate(); err == nil {
		t.Fatal("direct enabled configuration accepted missing resource limits")
	}
}

func TestTranscodingEnvironmentEnablesNativeHLS3SPilotExplicitly(t *testing.T) {
	transcodingConfigEnvironment(t)
	t.Setenv("GOBY_NATIVE_HLS_3S_PILOT", "true")
	cfg, err := Load()
	if err != nil || !cfg.Transcoding.NativeHLS3SPilot {
		t.Fatalf("explicit native HLS pilot: enabled=%v, error=%v", cfg.Transcoding.NativeHLS3SPilot, err)
	}
}

func TestTranscodingEnvironmentEnablesGeneratedHLSWindowsExplicitly(t *testing.T) {
	transcodingConfigEnvironment(t)
	t.Setenv("GOBY_GENERATED_HLS_WINDOWS", "true")
	cfg, err := Load()
	if err != nil || !cfg.Transcoding.GeneratedHLSWindows {
		t.Fatalf("explicit generated HLS windows: enabled=%v, error=%v", cfg.Transcoding.GeneratedHLSWindows, err)
	}
}

func TestTranscodingEnvironmentRejectsMalformedAndOutOfRangeSettings(t *testing.T) {
	transcodingConfigEnvironment(t)
	for _, test := range []struct {
		name   string
		values []string
	}{
		{"GOBY_TRANSCODING_ENABLED", []string{"yes", "enabled", " true "}},
		{"GOBY_NATIVE_HLS_3S_PILOT", []string{"yes", "3", " true "}},
		{"GOBY_GENERATED_HLS_WINDOWS", []string{"yes", "3", " true "}},
		{"GOBY_TRANSCODE_CACHE", []string{".", "relative/cache", "/", "/var/cache/../transcodes", "/cache/", "//cache", `C:\cache`, "/cache\\child", "/cache\nchild", strings.Repeat("/a", 2049)}},
		{"GOBY_TRANSCODE_THREADS", []string{"0", "-1", "65", "2.0", " 2 ", "9223372036854775808"}},
		{"GOBY_TRANSCODE_MAX_JOBS", []string{"0", "65"}},
		{"GOBY_TRANSCODE_MAX_USER_JOBS", []string{"0", "3"}},
		{"GOBY_TRANSCODE_MAX_SESSION_JOBS", []string{"0", "3"}},
		{"GOBY_TRANSCODE_MAX_REMUX_JOBS", []string{"-1", "65"}},
		{"GOBY_TRANSCODE_MAX_REMUX_USER_JOBS", []string{"0", "9"}},
		{"GOBY_TRANSCODE_MAX_REMUX_SESSION_JOBS", []string{"0", "9"}},
		{"GOBY_TRANSCODE_MAX_QUEUE_JOBS", []string{"0", "1025"}},
		{"GOBY_TRANSCODE_MAX_RETAINED_JOBS", []string{"1", "4097"}},
		{"GOBY_TRANSCODE_MAX_CACHE_BYTES", []string{"0", "-1", "8GiB", "1125899906842625", "9223372036854775808"}},
		{"GOBY_TRANSCODE_MAX_JOB_BYTES", []string{"0", "21474836481"}},
		{"GOBY_TRANSCODE_MIN_FREE_BYTES", []string{"0", "-1", "1125899906842625"}},
		{"GOBY_TRANSCODE_MAX_BITRATE", []string{"0", "1000000001"}},
		{"GOBY_TRANSCODE_MAX_WIDTH", []string{"0", "8193"}},
		{"GOBY_TRANSCODE_MAX_HEIGHT", []string{"0", "8193"}},
		{"GOBY_TRANSCODE_MAX_AUDIO_CHANNELS", []string{"0", "9"}},
	} {
		for index, value := range test.values {
			t.Run(fmt.Sprintf("%s/%d", test.name, index), func(t *testing.T) {
				t.Setenv(test.name, value)
				if _, err := Load(); err == nil || !strings.Contains(err.Error(), test.name) {
					t.Fatalf("configuration error = %v, want named setting %s", err, test.name)
				}
			})
		}
	}
	t.Run("implicit remux pool caps to retained budget while explicit stays strict", func(t *testing.T) {
		t.Setenv("GOBY_TRANSCODE_MAX_JOBS", "1")
		t.Setenv("GOBY_TRANSCODE_MAX_RETAINED_JOBS", "8")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("implicit remux default failed with MaxJobs=1 MaxRetainedJobs=8: %v", err)
		}
		if cfg.Transcoding.MaxRemuxJobs != 7 {
			t.Fatalf("implicit MaxRemuxJobs = %d, want 7", cfg.Transcoding.MaxRemuxJobs)
		}
		t.Setenv("GOBY_TRANSCODE_MAX_REMUX_JOBS", "8")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "GOBY_TRANSCODE_MAX_RETAINED_JOBS") {
			t.Fatalf("explicit remux pool exceeding retained budget = %v, want GOBY_TRANSCODE_MAX_RETAINED_JOBS error", err)
		}
	})
	t.Setenv("GOBY_TRANSCODING_ENABLED", "false")
	t.Setenv("GOBY_TRANSCODE_THREADS", "-1")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "GOBY_TRANSCODE_THREADS") {
		t.Fatalf("disabled conversion concealed invalid explicit settings: %v", err)
	}
}

func TestTranscodingEnvironmentHardwareSelections(t *testing.T) {
	transcodingConfigEnvironment(t)
	for _, test := range []struct {
		decode string
		encode string
		device string
		valid  bool
	}{
		{"software", "software", "", true},
		{"software", "vaapi", "/dev/dri/renderD128", true},
		{"vaapi", "software", "/dev/dri/renderD255", true},
		{"vaapi", "vaapi", "", true},
		{"software", "qsv", "/dev/dri/renderD128", true},
		{"qsv", "qsv", "/dev/dri/renderD129", true},
		{"qsv", "software", "", true},
		{"cuda", "software", "31", true},
		{"software", "nvenc", "0", true},
		{"cuda", "nvenc", "", true},
		{"vaapi", "nvenc", "", false},
		{"cuda", "qsv", "", false},
		{"qsv", "vaapi", "", false},
		{"nvenc", "software", "", false},
		{"software", "cuda", "", false},
		{"auto", "software", "", false},
		{"software", "software", "/dev/dri/renderD128", false},
		{"cuda", "nvenc", "32", false},
		{"cuda", "nvenc", "00", false},
		{"vaapi", "vaapi", "/dev/dri/renderD127", false},
		{"vaapi", "vaapi", "/dev/dri/renderD128/../renderD129", false},
	} {
		t.Run(test.decode+"/"+test.encode+"/"+test.device, func(t *testing.T) {
			t.Setenv("GOBY_HW_DECODER", test.decode)
			t.Setenv("GOBY_HW_ENCODER", test.encode)
			t.Setenv("GOBY_HW_DEVICE", test.device)
			_, err := Load()
			if test.valid && err != nil || !test.valid && (err == nil || !strings.Contains(err.Error(), "GOBY_HW_")) {
				t.Fatalf("hardware validity %v returned %v", test.valid, err)
			}
		})
	}
}

func TestTranscodingEnvironmentPreservesExplicitManagerAndPlannerLimits(t *testing.T) {
	transcodingConfigEnvironment(t)
	for name, value := range map[string]string{
		"GOBY_TRANSCODE_CACHE":   "/dev/shm/goby-config-test",
		"GOBY_TRANSCODE_THREADS": "4", "GOBY_TRANSCODE_MAX_JOBS": "8",
		"GOBY_TRANSCODE_MAX_USER_JOBS": "3", "GOBY_TRANSCODE_MAX_SESSION_JOBS": "2",
		"GOBY_TRANSCODE_MAX_REMUX_JOBS": "12", "GOBY_TRANSCODE_MAX_REMUX_USER_JOBS": "5",
		"GOBY_TRANSCODE_MAX_REMUX_SESSION_JOBS": "3",
		"GOBY_TRANSCODE_MAX_QUEUE_JOBS":         "24", "GOBY_TRANSCODE_MAX_RETAINED_JOBS": "256",
		"GOBY_TRANSCODE_MAX_CACHE_BYTES": "134217728", "GOBY_TRANSCODE_MAX_JOB_BYTES": "33554432",
		"GOBY_TRANSCODE_MIN_FREE_BYTES": "16777216", "GOBY_TRANSCODE_MAX_BITRATE": "900000",
		"GOBY_TRANSCODE_MAX_WIDTH": "640", "GOBY_TRANSCODE_MAX_HEIGHT": "480",
		"GOBY_TRANSCODE_MAX_AUDIO_CHANNELS": "1", "GOBY_HW_DECODER": "cuda",
		"GOBY_HW_ENCODER": "nvenc", "GOBY_HW_DEVICE": "1",
	} {
		t.Setenv(name, value)
	}
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	c := cfg.Transcoding
	repository := transcode.NewRepository(nil)
	options := c.ManagerOptions("/opt/ffmpeg/bin/ffmpeg", repository)
	if options.Root != "/dev/shm/goby-config-test" || options.FFmpegPath != "/opt/ffmpeg/bin/ffmpeg" ||
		options.Repository != repository || options.Threads != 4 || options.MaxJobs != 8 ||
		options.MaxUserJobs != 3 || options.MaxSessionJobs != 2 ||
		options.MaxRemuxJobs != 12 || options.MaxRemuxUserJobs != 5 || options.MaxRemuxSessionJobs != 3 ||
		options.MaxQueueJobs != 24 ||
		options.MaxRetainedJobs != 256 || options.MaxBytes != 128<<20 || options.MaxJobBytes != 32<<20 ||
		options.MinFreeBytes != 16<<20 {
		t.Fatalf("explicit manager policy was altered: %+v", options)
	}
	if c.MaxBitrate != 900_000 || c.MaxWidth != 640 || c.MaxHeight != 480 || c.MaxAudioChannels != 1 ||
		c.Hardware != (transcode.Hardware{Decode: "cuda", Encode: "nvenc", Device: "1"}) {
		t.Fatalf("explicit planner policy was altered: %+v", c)
	}
}

func TestTranscodingEnvironmentRemuxPoolSharedModeAndCappedDefaults(t *testing.T) {
	transcodingConfigEnvironment(t)
	t.Setenv("GOBY_TRANSCODE_MAX_REMUX_JOBS", "0")
	shared, err := Load()
	if err != nil {
		t.Fatalf("shared remux mode failed: %v", err)
	}
	if shared.Transcoding.MaxRemuxJobs != 0 || shared.Transcoding.MaxRemuxUserJobs != 0 || shared.Transcoding.MaxRemuxSessionJobs != 0 {
		t.Fatalf("unexpected shared remux defaults: %+v", shared.Transcoding)
	}
	t.Setenv("GOBY_TRANSCODE_MAX_REMUX_USER_JOBS", "1")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "GOBY_TRANSCODE_MAX_REMUX_USER_JOBS") {
		t.Fatalf("expected error when remux user limit is non-zero in shared mode, got %v", err)
	}

	transcodingConfigEnvironment(t)
	t.Setenv("GOBY_TRANSCODE_MAX_REMUX_JOBS", "2")
	capped, err := Load()
	if err != nil {
		t.Fatalf("small remux pool failed: %v", err)
	}
	if capped.Transcoding.MaxRemuxJobs != 2 || capped.Transcoding.MaxRemuxUserJobs != 2 || capped.Transcoding.MaxRemuxSessionJobs != 2 {
		t.Fatalf("expected capped remux defaults (2/2/2), got %+v", capped.Transcoding)
	}
}

func TestTranscodingEnvironmentPlaybackConversionSwitches(t *testing.T) {
	transcodingConfigEnvironment(t)
	t.Setenv("GOBY_ENABLE_VIDEO_PLAYBACK_TRANSCODING", "false")
	t.Setenv("GOBY_ENABLE_AUDIO_PLAYBACK_TRANSCODING", "true")
	t.Setenv("GOBY_ENABLE_PLAYBACK_REMUXING", "false")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("load conversion switches: %v", err)
	}
	if !cfg.Transcoding.DisableVideoPlaybackTranscoding || cfg.Transcoding.DisableAudioPlaybackTranscoding || !cfg.Transcoding.DisablePlaybackRemuxing {
		t.Fatalf("unexpected conversion switch state: %+v", cfg.Transcoding)
	}
	t.Setenv("GOBY_ENABLE_AUDIO_PLAYBACK_TRANSCODING", "not-a-bool")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "GOBY_ENABLE_AUDIO_PLAYBACK_TRANSCODING") {
		t.Fatalf("expected boolean parse error, got %v", err)
	}
}
