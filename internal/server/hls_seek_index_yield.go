package server

import (
	"net/http"

	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/playback"
	"github.com/moooyo/goby/internal/transcode"
)

func seekIndexStartupEligible(r *http.Request, principal identity.Principal, play library.PlaySession, request playback.Request,
	itemType string, plan transcode.Plan, start int64) bool {
	return r.Method == http.MethodPost && principal.Kind == "emby" && !principal.IsApplicationKey() && principal.User.ID != "" && !principal.User.IsAdministrator &&
		request.IsPlayback != nil && *request.IsPlayback && play.State == "Prepared" && play.StartedAt == nil &&
		!play.CreatedAt.IsZero() && start == 0 && (itemType == "Movie" || itemType == "Episode" || itemType == "Video") &&
		plan.OutputMode == "" && plan.Container == "ts" && plan.VideoCodec == "copy" &&
		plan.VideoStreamIndex >= 0 && plan.DurationTicks > 0 && !transcode.GeneratedHLS(plan)
}

func (h *hlsRuntime) holdSeekIndexStartup(session *hlsSession, source library.SeekIndexStartupSource, play library.PlaySession) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closing || h.sessions[session.id] != session {
		return
	}
	// Alternate HLS plans share the same play and cannot rearm a hint or
	// retain a second one. The registry also serializes this with retirement.
	for _, current := range h.byScope[session.key.scope] {
		current.mu.Lock()
		started := current.seekIndexStartupEnded || current.seekIndexStartup != nil || current.timeline != nil ||
			current.admission != nil || len(current.producers) != 0
		current.mu.Unlock()
		if started {
			return
		}
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.ctx.Err() == nil && session.timeline == nil && session.admission == nil && len(session.producers) == 0 &&
		session.demand.initialized && session.demand.state == "Prepared" && session.demand.revision == play.PlaybackRevision &&
		!h.server.correlatedHLSPlaybackStopped(transcode.Spec{Scope: session.key.scope, Plan: session.key.plan}) {
		session.seekIndexStartup = source.Begin(play.CreatedAt.Add(library.SeekIndexStartupWindow))
	}
}

func (session *hlsSession) clearSeekIndexStartupLocked() {
	session.seekIndexStartup.Release()
	session.seekIndexStartup = nil
}

func (session *hlsSession) finishSeekIndexStartup() {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.seekIndexStartupEnded = true
	session.clearSeekIndexStartupLocked()
}

func (h *hlsRuntime) finishSeekIndexStartup(scope transcode.Scope) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, session := range h.byScope[scope] {
		session.finishSeekIndexStartup()
	}
}

// A policy update can narrow access without revoking the credential. Retire
// hints only; the existing playback authority and cancellation rules are unchanged.
func (h *hlsRuntime) clearUserSeekIndexStartups(userID string) {
	if h == nil || userID == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, session := range h.sessions {
		if session.key.scope.UserID == userID {
			session.finishSeekIndexStartup()
		}
	}
}

// ServeContent chooses the final range/conditional status. End the one-time
// hint on a successful first media header, not on HEAD, 304, or a Range error.
type seekIndexStartupWriter struct {
	http.ResponseWriter
	runtime *hlsRuntime
	scope   transcode.Scope
}

func (w seekIndexStartupWriter) WriteHeader(status int) {
	w.ResponseWriter.WriteHeader(status)
	if status == http.StatusOK || status == http.StatusPartialContent {
		w.runtime.finishSeekIndexStartup(w.scope)
	}
}

func (w seekIndexStartupWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
