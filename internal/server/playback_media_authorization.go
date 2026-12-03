package server

import (
	"fmt"
	"time"

	"github.com/moooyo/goby/internal/config"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/playback"
	"github.com/moooyo/goby/internal/settings"
	"github.com/moooyo/goby/internal/transcode"
)

// errHLSConversionModeDisabled wraps library.ErrForbidden so HTTP callers
// still receive 403 and the rejected HLS registration retires, without
// cancelling sibling direct-play or still-enabled remux streams under the same
// PlaySessionId.
var errHLSConversionModeDisabled = fmt.Errorf("%w: playback conversion mode disabled by server settings", library.ErrForbidden)

// enforcePlaybackConversionSwitches immediately stops active conversion
// sessions and FFmpeg jobs whose mode is disabled in the committed runtime
// settings, without disturbing direct play or still-enabled conversion modes.
func (s *Server) enforcePlaybackConversionSwitches(runtime settings.RuntimeSnapshot) {
	limits := playback.ConversionLimits{
		AllowVideoTranscode: s.cfg.Transcoding.Enabled && runtime.EnableVideoPlaybackTranscoding,
		AllowAudioTranscode: s.cfg.Transcoding.Enabled && runtime.EnableAudioPlaybackTranscoding,
		AllowRemux:          s.cfg.Transcoding.Enabled && runtime.EnablePlaybackRemuxing,
	}
	if limits.AllowVideoTranscode && limits.AllowAudioTranscode && limits.AllowRemux {
		return
	}
	if s.hls != nil {
		s.hls.retireDisallowedPlans(limits)
	}
	s.retireDisallowedDynamicSessions(limits)
}

// Delivery policy is checked after the authority transaction commits and before
// source I/O. Policy retirement may reenter HLS or the manager, so these checks
// must never run under database row locks.
func (s *Server) checkHLSPlaybackAuthorization(current library.PlaybackMediaAuthorization, scope transcode.Scope, plan transcode.Plan, readOnlyPolicy bool) error {
	if err := s.validateHLSPlaybackAuthorization(current, scope, plan, readOnlyPolicy); err != nil {
		return err
	}
	s.hls.applyPlaybackSnapshot(current.Play)
	return nil
}

func (s *Server) validateHLSPlaybackAuthorization(current library.PlaybackMediaAuthorization, scope transcode.Scope, plan transcode.Plan, readOnlyPolicy bool) error {
	fresh, play := current.Principal, current.Play
	if fresh.IsApplicationKey() != scope.ApplicationKey || fresh.User.ID != scope.UserID ||
		fresh.ClientSessionID != scope.ApplicationClientID || fresh.SessionID != scope.AuthSessionID || fresh.Client.DeviceID != scope.DeviceID {
		return library.ErrNotFound
	}
	checkPolicy := s.checkMediaPolicy
	if readOnlyPolicy {
		checkPolicy = s.playbackPolicyGate().checkWithoutRetirement
	}
	if err := checkPolicy(fresh, scope); err != nil {
		return err
	}
	// Registered outputs retain their captured planning limits; current policy
	// revalidation checks conversion support without negotiating a new plan.
	snapshot := s.currentSettingsSnapshot()
	if !hlsPlanAllowed(plan, hlsPrincipalLimits(config.TranscodingConfig{
		Enabled:                         s.cfg.Transcoding.Enabled,
		DisableVideoPlaybackTranscoding: !snapshot.EnableVideoPlaybackTranscoding,
		DisableAudioPlaybackTranscoding: !snapshot.EnableAudioPlaybackTranscoding,
		DisablePlaybackRemuxing:         !snapshot.EnablePlaybackRemuxing,
	}, fresh)) {
		// Distinguish a server-wide switch denial from a per-user/account
		// permission revocation so sibling streams remain unaffected.
		if hlsPlanAllowed(plan, hlsPrincipalLimits(config.TranscodingConfig{Enabled: s.cfg.Transcoding.Enabled}, fresh)) {
			return errHLSConversionModeDisabled
		}
		return library.ErrForbidden
	}
	if play.IsDynamic {
		return library.ErrSourceChanged
	}
	if play.ItemID != scope.ItemID || play.MediaSourceID != scope.SourceID || !time.Now().Before(play.ExpiresAt) ||
		(play.State != "Prepared" && play.State != "Playing" && play.State != "Paused") {
		return library.ErrNotFound
	}
	return nil
}
