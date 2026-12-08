package server

import (
	"context"
	"net/http"

	"github.com/moooyo/goby/internal/config"
	"github.com/moooyo/goby/internal/settings"
	"github.com/moooyo/goby/internal/transcode"
)

type settingsSnapshotContextKey struct{}

// A request carries only committed effective values and their revision. The
// override pointers and deployment configuration never enter this snapshot.
type requestSettingsSnapshot struct {
	Revision                       int64
	Effective                      settings.Values
	DesiredNetwork                 settings.NetworkValues
	TranscodingMaxWidth            int
	HardwareSelection              settings.HardwareSelection
	Execution                      transcode.ExecutionOptions
	Transcoding                    settings.TranscodingPolicy
	CodecConfigurations            transcode.CodecConfigurations
	EnableThrottling               bool
	GeneratedHLSWindows            bool
	EnableVideoPlaybackTranscoding bool
	EnableAudioPlaybackTranscoding bool
	EnablePlaybackRemuxing         bool
	ExtractionThreadCount          int
	CodecProfileLimits             transcode.CodecProfileLimits
	DisableAssToText               bool
	// Direct handler fixtures without managed settings capture their deployment
	// profile here. Production snapshots carry only the opaque selection above.
	hardwareFallback            transcode.Hardware
	hardwareFallbackUnavailable bool
}

func (s *Server) currentSettingsSnapshotPtr() *requestSettingsSnapshot {
	if s.settings != nil {
		snapshot := s.settings.ValueSnapshot()
		if cached := s.settingsSnapCache.Load(); cached != nil && cached.Revision == snapshot.Revision {
			return cached
		}
		built := &requestSettingsSnapshot{Revision: snapshot.Revision, Effective: snapshot.Effective,
			DesiredNetwork: snapshot.DesiredNetwork, TranscodingMaxWidth: snapshot.Encoding.TranscodingMaxWidth,
			HardwareSelection: snapshot.Hardware, Execution: snapshot.Execution, Transcoding: snapshot.Transcoding,
			CodecConfigurations: snapshot.CodecConfigurations, CodecProfileLimits: snapshot.CodecProfileLimits,
			DisableAssToText: !snapshot.SubtitleOptions.AllowAssToText, EnableThrottling: snapshot.EnableThrottling,
			GeneratedHLSWindows:            snapshot.GeneratedHLSWindows,
			EnableVideoPlaybackTranscoding: snapshot.EnableVideoPlaybackTranscoding,
			EnableAudioPlaybackTranscoding: snapshot.EnableAudioPlaybackTranscoding,
			EnablePlaybackRemuxing:         snapshot.EnablePlaybackRemuxing, ExtractionThreadCount: snapshot.ExtractionThreadCount}
		s.settingsSnapCache.Store(built)
		return built
	}
	// Direct handler fixtures may have no settings store. Production startup
	// initializes the store before its request handler is exposed.
	execution := s.cfg.Transcoding.Execution
	if execution == (transcode.ExecutionOptions{}) {
		execution = transcode.DefaultExecutionOptions(s.cfg.Transcoding.Threads)
	}
	binding, _ := config.HTTPBindingDefaults(s.cfg.ListenAddress)
	return &requestSettingsSnapshot{DesiredNetwork: settings.NetworkValues{BindHost: binding.BindHost, HttpPort: binding.HttpPort}, hardwareFallback: s.cfg.Transcoding.Hardware, hardwareFallbackUnavailable: s.cfg.Transcoding.HardwareUnavailable, Execution: execution, Transcoding: settings.DefaultTranscodingPolicy(),
		CodecProfileLimits: s.cfg.Transcoding.CodecProfileLimits, DisableAssToText: s.cfg.Transcoding.DisableAssToText, Effective: settings.Values{
			ServerName: s.cfg.ServerName, MaxBitrate: s.cfg.Transcoding.MaxBitrate,
			MaxWidth: s.cfg.Transcoding.MaxWidth, MaxHeight: s.cfg.Transcoding.MaxHeight,
			MaxAudioChannels: s.cfg.Transcoding.MaxAudioChannels,
		}, EnableThrottling: s.cfg.Transcoding.EnableThrottling, GeneratedHLSWindows: s.cfg.Transcoding.GeneratedHLSWindows,
		EnableVideoPlaybackTranscoding: !s.cfg.Transcoding.DisableVideoPlaybackTranscoding,
		EnableAudioPlaybackTranscoding: !s.cfg.Transcoding.DisableAudioPlaybackTranscoding,
		EnablePlaybackRemuxing:         !s.cfg.Transcoding.DisablePlaybackRemuxing,
		ExtractionThreadCount:          s.cfg.Transcoding.ResolvedExtractionThreadCount()}
}

func (s *Server) currentSettingsSnapshot() requestSettingsSnapshot {
	return *s.currentSettingsSnapshotPtr()
}

func (s *Server) withSettingsSnapshot(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if _, exists := ctx.Value(settingsSnapshotContextKey{}).(*requestSettingsSnapshot); !exists {
			if _, valExists := ctx.Value(settingsSnapshotContextKey{}).(requestSettingsSnapshot); !valExists {
				snapshot := s.currentSettingsSnapshotPtr()
				r = r.WithContext(context.WithValue(ctx, settingsSnapshotContextKey{}, snapshot))
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) requestSettings(r *http.Request) requestSettingsSnapshot {
	return s.settingsForContext(r.Context())
}

func (s *Server) settingsForContext(ctx context.Context) requestSettingsSnapshot {
	if ptr, exists := ctx.Value(settingsSnapshotContextKey{}).(*requestSettingsSnapshot); exists && ptr != nil {
		snapshot := *ptr
		if snapshot.Transcoding == (settings.TranscodingPolicy{}) {
			snapshot.Transcoding = settings.DefaultTranscodingPolicy()
		}
		return snapshot
	}
	if snapshot, exists := ctx.Value(settingsSnapshotContextKey{}).(requestSettingsSnapshot); exists {
		// Older direct handler fixtures do not carry managed policy. A resolved
		// production policy always has a positive downmix multiplier.
		if snapshot.Transcoding == (settings.TranscodingPolicy{}) {
			snapshot.Transcoding = settings.DefaultTranscodingPolicy()
		}
		return snapshot
	}
	return s.currentSettingsSnapshot()
}

// New planning receives a private copy of startup execution configuration with
// the native output limits and an optional additional configuration ceiling.
// Removing that additional ceiling cannot relax the native server policy.
// Existing plans retain their concrete output and execution settings.
func (s *Server) requestPlanningConfig(r *http.Request) config.TranscodingConfig {
	snapshot := s.requestSettings(r)
	planning := s.cfg.Transcoding
	planning.MaxBitrate = snapshot.Effective.MaxBitrate
	planning.MaxWidth = snapshot.Effective.MaxWidth
	if snapshot.TranscodingMaxWidth > 0 && snapshot.TranscodingMaxWidth < planning.MaxWidth {
		planning.MaxWidth = snapshot.TranscodingMaxWidth
	}
	planning.MaxHeight = snapshot.Effective.MaxHeight
	planning.MaxAudioChannels = snapshot.Effective.MaxAudioChannels
	hardware, available, _ := s.resolveSettingsHardware(snapshot)
	planning.Hardware = hardware
	planning.HardwareUnavailable = !available
	planning.Execution = snapshot.Execution
	planning.CodecConfigurations = snapshot.CodecConfigurations
	planning.EnableThrottling = snapshot.EnableThrottling
	planning.ExtractionThreadCount, planning.ExtractionThreadCountSet = snapshot.ExtractionThreadCount, true
	planning.CodecProfileLimits = snapshot.CodecProfileLimits
	planning.DisableAssToText = snapshot.DisableAssToText
	planning.Threads = snapshot.Execution.Threads
	planning.DisableVideoPlaybackTranscoding = !snapshot.EnableVideoPlaybackTranscoding
	planning.DisableAudioPlaybackTranscoding = !snapshot.EnableAudioPlaybackTranscoding
	planning.DisablePlaybackRemuxing = !snapshot.EnablePlaybackRemuxing
	planning.DisableHevcEncoding = !snapshot.Transcoding.EnableHevcEncoding
	planning.DisableHardwareEncoding = !snapshot.Transcoding.EnableHardwareEncoding
	planning.DisableSubtitleExtraction = !snapshot.Transcoding.EnableSubtitleExtraction
	planning.DisableAttachmentExtraction = !snapshot.Transcoding.EnableOnTheFlyAttachmentExtraction
	if !snapshot.Transcoding.EnableHardwareEncoding {
		// Keep decoding and the selected device available for their own graph
		// stages; disabling an encoder does not disable GPU filters.
		planning.Hardware.Encode = "software"
	}
	return planning
}

// Hardware consumers resolve the captured selection at use time. A settings
// publication cannot retarget it, and ordinary scalar readers perform no device I/O.
func (s *Server) resolveSettingsHardware(snapshot requestSettingsSnapshot) (transcode.Hardware, bool, string) {
	if snapshot.HardwareSelection != (settings.HardwareSelection{}) {
		return s.resolveManagedHardware(snapshot.HardwareSelection)
	}
	return snapshot.hardwareFallback, !snapshot.hardwareFallbackUnavailable, ""
}

// Direct handler fixtures without the process inventory retain their explicit
// deployment profile. Production always constructs the immutable inventory
// before loading managed settings, and never resolves an administrator path.
func (s *Server) resolveManagedHardware(selection settings.HardwareSelection) (transcode.Hardware, bool, string) {
	if s.managedHardware != nil {
		return s.managedHardware.resolve(selection)
	}
	if selection.Decode == "software" && selection.Encode == "software" && selection.DeviceID == "" {
		return transcode.Hardware{Decode: "software", Encode: "software"}, true, ""
	}
	return transcode.Hardware{Decode: selection.Decode, Encode: selection.Encode}, false, "hardware_inventory_unavailable"
}
