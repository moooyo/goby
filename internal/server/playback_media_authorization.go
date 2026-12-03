package server

import (
	"time"

	"github.com/moooyo/goby/internal/config"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/transcode"
)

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
		Enabled:                    s.cfg.Transcoding.Enabled,
		DisablePlaybackTranscoding: !snapshot.EnablePlaybackTranscoding,
		DisablePlaybackRemuxing:    !snapshot.EnablePlaybackRemuxing,
	}, fresh)) {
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
