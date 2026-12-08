package playback

import (
	"slices"
	"testing"

	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/transcode"
)

func TestVideoEncoderSupportedByCapabilitiesMatrix(t *testing.T) {
	fullCaps := &media.Capabilities{
		Encoders: []string{
			"libx264", "libx265", "libaom-av1",
			"h264_vaapi", "hevc_vaapi", "av1_vaapi",
			"h264_qsv", "hevc_qsv", "av1_qsv",
			"h264_nvenc", "hevc_nvenc", "av1_nvenc",
		},
	}
	for _, backend := range []string{"", "software", "vaapi", "qsv", "nvenc"} {
		for _, codec := range []string{"h264", "hevc", "av1"} {
			if !VideoEncoderSupportedByCapabilities(codec, backend, nil) {
				t.Fatalf("nil capabilities should allow implemented (%s, %s)", codec, backend)
			}
			if !VideoEncoderSupportedByCapabilities(codec, backend, fullCaps) {
				t.Fatalf("full capabilities should allow (%s, %s)", codec, backend)
			}
		}
		if VideoEncoderSupportedByCapabilities("vp9", backend, fullCaps) {
			t.Fatalf("unimplemented codec vp9 must not be reported supported on %s", backend)
		}
	}
	if VideoEncoderSupportedByCapabilities("hevc", "qsv", &media.Capabilities{Encoders: []string{"h264_qsv"}}) {
		t.Fatal("hevc_qsv reported supported when absent from capabilities")
	}
	if VideoEncoderSupportedByCapabilities("av1", "nvenc", &media.Capabilities{Encoders: []string{"h264_nvenc", "hevc_nvenc"}}) {
		t.Fatal("av1_nvenc reported supported when absent from capabilities")
	}
	if VideoEncoderSupportedByCapabilities("h264", "nvenc", &media.Capabilities{}) {
		t.Fatal("empty capabilities must reject encoders")
	}
}

func TestHLSPlannerSelectsHEVCAndAV1OnQSVAndNVENCWhenCapabilitiesAllow(t *testing.T) {
	for _, tc := range []struct {
		name        string
		hw          transcode.Hardware
		encoders    []string
		containers  string
		codecs      string
		depth       int
		profile     string
		wantCodec   string
		wantEnc     string
		wantCont    string
		wantBitDepth int
	}{
		{
			name:         "qsv hevc 8-bit fmp4",
			hw:           transcode.Hardware{Decode: "qsv", Encode: "qsv", Device: "/dev/dri/renderD128"},
			encoders:     []string{"h264_qsv", "hevc_qsv"},
			containers:   "mp4",
			codecs:       "hevc,h264",
			depth:        8,
			profile:      "Main",
			wantCodec:    "hevc",
			wantEnc:      "hevc_qsv",
			wantCont:     "mp4",
			wantBitDepth: 8,
		},
		{
			name:         "qsv hevc 10-bit mpegts",
			hw:           transcode.Hardware{Decode: "qsv", Encode: "qsv", Device: "/dev/dri/renderD128"},
			encoders:     []string{"h264_qsv", "hevc_qsv"},
			containers:   "ts",
			codecs:       "hevc,h264",
			depth:        10,
			profile:      "Main 10",
			wantCodec:    "hevc",
			wantEnc:      "hevc_qsv",
			wantCont:     "ts",
			wantBitDepth: 10,
		},
		{
			name:         "qsv av1 10-bit fmp4 only",
			hw:           transcode.Hardware{Decode: "qsv", Encode: "qsv", Device: "/dev/dri/renderD128"},
			encoders:     []string{"h264_qsv", "hevc_qsv", "av1_qsv"},
			containers:   "ts,mp4",
			codecs:       "av1",
			depth:        10,
			profile:      "Main",
			wantCodec:    "av1",
			wantEnc:      "av1_qsv",
			wantCont:     "mp4",
			wantBitDepth: 10,
		},
		{
			name:         "nvenc hevc 8-bit fmp4",
			hw:           transcode.Hardware{Decode: "cuda", Encode: "nvenc", Device: "0"},
			encoders:     []string{"h264_nvenc", "hevc_nvenc"},
			containers:   "mp4",
			codecs:       "hevc,h264",
			depth:        8,
			profile:      "Main",
			wantCodec:    "hevc",
			wantEnc:      "hevc_nvenc",
			wantCont:     "mp4",
			wantBitDepth: 8,
		},
		{
			name:         "nvenc hevc 10-bit mpegts",
			hw:           transcode.Hardware{Decode: "cuda", Encode: "nvenc", Device: "0"},
			encoders:     []string{"h264_nvenc", "hevc_nvenc"},
			containers:   "ts",
			codecs:       "hevc,h264",
			depth:        10,
			profile:      "Main 10",
			wantCodec:    "hevc",
			wantEnc:      "hevc_nvenc",
			wantCont:     "ts",
			wantBitDepth: 10,
		},
		{
			name:         "nvenc av1 8-bit fmp4 only",
			hw:           transcode.Hardware{Decode: "cuda", Encode: "nvenc", Device: "0"},
			encoders:     []string{"h264_nvenc", "hevc_nvenc", "av1_nvenc"},
			containers:   "ts,mp4",
			codecs:       "av1",
			depth:        8,
			profile:      "Main",
			wantCodec:    "av1",
			wantEnc:      "av1_nvenc",
			wantCont:     "mp4",
			wantBitDepth: 8,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := conversionTestRequest()
			request.AllowVideoStreamCopy = profileTestPtr(false)
			request.DeviceProfile.TranscodingProfiles[0].Container = tc.containers
			request.DeviceProfile.TranscodingProfiles[0].VideoCodec = tc.codecs
			request.DeviceProfile.CodecProfiles = []CodecProfile{{
				Type:  CodecTypeVideo,
				Codec: tc.wantCodec,
				Conditions: []ProfileCondition{
					conversionRequired(ProfileConditionValueVideoBitDepth, ProfileConditionTypeEquals, map[int]string{8: "8", 10: "10"}[tc.depth]),
					conversionRequired(ProfileConditionValueVideoProfile, ProfileConditionTypeEquals, tc.profile),
				},
			}}
			limits := conversionTestLimits()
			limits.Hardware = tc.hw
			limits.Capabilities = &media.Capabilities{Encoders: tc.encoders}

			decision := conversionTestPlan(t, conversionTestSource(), request, limits)
			plan := *decision.Plan
			if plan.VideoCodec != tc.wantCodec || plan.Container != tc.wantCont || plan.VideoBitDepth != tc.wantBitDepth || plan.Hardware != tc.hw {
				t.Fatalf("unexpected planned encoding: plan=%+v", plan)
			}
			if got := transcode.VideoEncoder(plan.VideoCodec, plan.Hardware.Encode); got != tc.wantEnc {
				t.Fatalf("selected encoder = %q, want %q", got, tc.wantEnc)
			}
			args, err := transcode.BuildArgs(plan)
			if err != nil {
				t.Fatalf("BuildArgs failed for planned %s: %v", tc.wantEnc, err)
			}
			idx := slices.Index(args, "-c:v")
			if idx < 0 || idx+1 >= len(args) || args[idx+1] != tc.wantEnc {
				t.Fatalf("BuildArgs did not emit -c:v %s: %v", tc.wantEnc, args)
			}
		})
	}
}

func TestHLSPlannerFallsBackCleanlyWhenEncoderCapabilityAbsentOrMPEGTS(t *testing.T) {
	for _, tc := range []struct {
		name      string
		hw        transcode.Hardware
		encoders  []string
		container string
		codecs    string
		wantCodec string
		wantEnc   string
	}{
		{
			name:      "qsv missing av1_qsv falls back to hevc_qsv",
			hw:        transcode.Hardware{Decode: "qsv", Encode: "qsv", Device: "/dev/dri/renderD128"},
			encoders:  []string{"h264_qsv", "hevc_qsv"},
			container: "mp4",
			codecs:    "av1,hevc,h264",
			wantCodec: "hevc",
			wantEnc:   "hevc_qsv",
		},
		{
			name:      "qsv missing av1_qsv and hevc_qsv falls back to h264_qsv",
			hw:        transcode.Hardware{Decode: "qsv", Encode: "qsv", Device: "/dev/dri/renderD128"},
			encoders:  []string{"h264_qsv"},
			container: "mp4",
			codecs:    "av1,hevc,h264",
			wantCodec: "h264",
			wantEnc:   "h264_qsv",
		},
		{
			name:      "nvenc missing av1_nvenc falls back to hevc_nvenc",
			hw:        transcode.Hardware{Decode: "cuda", Encode: "nvenc", Device: "0"},
			encoders:  []string{"h264_nvenc", "hevc_nvenc"},
			container: "mp4",
			codecs:    "av1,hevc,h264",
			wantCodec: "hevc",
			wantEnc:   "hevc_nvenc",
		},
		{
			name:      "nvenc missing av1_nvenc and hevc_nvenc falls back to h264_nvenc",
			hw:        transcode.Hardware{Decode: "cuda", Encode: "nvenc", Device: "0"},
			encoders:  []string{"h264_nvenc"},
			container: "mp4",
			codecs:    "av1,hevc,h264",
			wantCodec: "h264",
			wantEnc:   "h264_nvenc",
		},
		{
			name:      "qsv av1 on mpegts never selects av1 and falls back to hevc_qsv",
			hw:        transcode.Hardware{Decode: "qsv", Encode: "qsv", Device: "/dev/dri/renderD128"},
			encoders:  []string{"h264_qsv", "hevc_qsv", "av1_qsv"},
			container: "ts",
			codecs:    "av1,hevc,h264",
			wantCodec: "hevc",
			wantEnc:   "hevc_qsv",
		},
		{
			name:      "nvenc av1 on mpegts never selects av1 and falls back to hevc_nvenc",
			hw:        transcode.Hardware{Decode: "cuda", Encode: "nvenc", Device: "0"},
			encoders:  []string{"h264_nvenc", "hevc_nvenc", "av1_nvenc"},
			container: "ts",
			codecs:    "av1,hevc,h264",
			wantCodec: "hevc",
			wantEnc:   "hevc_nvenc",
		},
		{
			name:      "vaapi remains intact when capabilities specify vaapi encoders",
			hw:        transcode.Hardware{Decode: "vaapi", Encode: "vaapi", Device: "/dev/dri/renderD128"},
			encoders:  []string{"h264_vaapi", "hevc_vaapi"},
			container: "mp4",
			codecs:    "av1,hevc,h264",
			wantCodec: "hevc",
			wantEnc:   "hevc_vaapi",
		},
		{
			name:      "software remains intact when capabilities omit libaom-av1",
			hw:        transcode.Hardware{},
			encoders:  []string{"libx264", "libx265"},
			container: "mp4",
			codecs:    "av1,hevc,h264",
			wantCodec: "hevc",
			wantEnc:   "libx265",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := conversionTestRequest()
			request.AllowVideoStreamCopy = profileTestPtr(false)
			request.DeviceProfile.TranscodingProfiles[0].Container = tc.container
			request.DeviceProfile.TranscodingProfiles[0].VideoCodec = tc.codecs
			limits := conversionTestLimits()
			limits.Hardware = tc.hw
			limits.Capabilities = &media.Capabilities{Encoders: tc.encoders}

			decision := conversionTestPlan(t, conversionTestSource(), request, limits)
			if decision.Plan.VideoCodec != tc.wantCodec {
				t.Fatalf("planned codec = %q, want %q (plan=%+v)", decision.Plan.VideoCodec, tc.wantCodec, *decision.Plan)
			}
			if got := transcode.VideoEncoder(decision.Plan.VideoCodec, decision.Plan.Hardware.Encode); got != tc.wantEnc {
				t.Fatalf("planned encoder = %q, want %q", got, tc.wantEnc)
			}
		})
	}

	// AV1-only requests on MPEG-TS or when encoder capability is absent must be declined cleanly.
	for _, tc := range []struct {
		name      string
		hw        transcode.Hardware
		encoders  []string
		container string
		codec     string
	}{
		{
			name:      "qsv av1 only on mpegts declined",
			hw:        transcode.Hardware{Decode: "qsv", Encode: "qsv"},
			encoders:  []string{"h264_qsv", "hevc_qsv", "av1_qsv"},
			container: "ts",
			codec:     "av1",
		},
		{
			name:      "nvenc av1 only on mpegts declined",
			hw:        transcode.Hardware{Decode: "cuda", Encode: "nvenc"},
			encoders:  []string{"h264_nvenc", "hevc_nvenc", "av1_nvenc"},
			container: "ts",
			codec:     "av1",
		},
		{
			name:      "qsv av1 only without av1_qsv capability declined",
			hw:        transcode.Hardware{Decode: "qsv", Encode: "qsv"},
			encoders:  []string{"h264_qsv", "hevc_qsv"},
			container: "mp4",
			codec:     "av1",
		},
		{
			name:      "nvenc hevc only without hevc_nvenc capability declined",
			hw:        transcode.Hardware{Decode: "cuda", Encode: "nvenc"},
			encoders:  []string{"h264_nvenc"},
			container: "mp4",
			codec:     "hevc",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := conversionTestRequest()
			request.AllowVideoStreamCopy = profileTestPtr(false)
			request.DeviceProfile.TranscodingProfiles[0].Container = tc.container
			request.DeviceProfile.TranscodingProfiles[0].VideoCodec = tc.codec
			limits := conversionTestLimits()
			limits.Hardware = tc.hw
			limits.Capabilities = &media.Capabilities{Encoders: tc.encoders}
			conversionTestDeclined(t, conversionTestSource(), request, limits)
		})
	}
}

func TestProgressiveAndHTTPVideoNegotiationRespectsQSVAndNVENCCapabilities(t *testing.T) {
	t.Run("progressive explicit hevc_nvenc and av1_qsv", func(t *testing.T) {
		for _, tc := range []struct {
			codec    string
			profile  string
			depth    int
			hw       transcode.Hardware
			encoders []string
			wantOK   bool
		}{
			{"hevc", "main10", 10, transcode.Hardware{Decode: "cuda", Encode: "nvenc", Device: "0"}, []string{"h264_nvenc", "hevc_nvenc"}, true},
			{"av1", "main", 8, transcode.Hardware{Decode: "qsv", Encode: "qsv", Device: "/dev/dri/renderD128"}, []string{"h264_qsv", "av1_qsv"}, true},
			{"av1", "main", 8, transcode.Hardware{Decode: "qsv", Encode: "qsv", Device: "/dev/dri/renderD128"}, []string{"h264_qsv", "hevc_qsv"}, false},
			{"hevc", "main", 8, transcode.Hardware{Decode: "cuda", Encode: "nvenc", Device: "0"}, []string{"h264_nvenc"}, false},
		} {
			request := progressiveVideoTestRequest()
			request.VideoCodec, request.VideoProfile, request.VideoBitDepth = tc.codec, tc.profile, &tc.depth
			request.AllowVideoStreamCopy = profileTestPtr(false)
			limits := conversionTestLimits()
			limits.Hardware = tc.hw
			limits.Capabilities = &media.Capabilities{Encoders: tc.encoders}
			if tc.wantOK {
				decision := progressiveVideoTestPlan(t, progressiveVideoTestSource(), request, limits)
				if decision.Plan.VideoCodec != tc.codec || decision.Plan.VideoBitDepth != tc.depth || decision.Plan.Hardware != tc.hw {
					t.Fatalf("unexpected progressive plan: %+v", decision.Plan)
				}
			} else {
				progressiveVideoTestDeclined(t, progressiveVideoTestSource(), request, limits)
			}
		}
	})

	t.Run("http video profile falls back from unavailable av1_nvenc to hevc_nvenc", func(t *testing.T) {
		profile := videoProfilesTestProfile("http", "mp4")
		profile.VideoCodec = "av1,hevc,h264"
		request := videoProfilesTestRequest(profile)
		request.AllowVideoStreamCopy = profileTestPtr(false)
		limits := conversionTestLimits()
		limits.Hardware = transcode.Hardware{Decode: "cuda", Encode: "nvenc", Device: "0"}
		limits.Capabilities = &media.Capabilities{Encoders: []string{"h264_nvenc", "hevc_nvenc"}}

		decision := videoProfilesTestPlan(t, videoProfilesTestSource(), request, limits, "http", 0)
		if decision.Plan.VideoCodec != "hevc" || decision.Plan.Hardware != limits.Hardware {
			t.Fatalf("expected fallback to hevc_nvenc, got plan=%+v", decision.Plan)
		}
	})
}
