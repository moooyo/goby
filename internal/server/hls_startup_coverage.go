package server

import (
	"context"
	"errors"
	"io"
	"slices"
	"time"

	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/transcode"
)

const (
	hlsStartupCoverageWait = 450 * time.Millisecond
	hlsStartupCoveragePoll = 40 * time.Millisecond
)

// bindStartupCoverageProducerLocked pins this optimization to the immediate
// post-claim admission of the original primary GET. A failed second admission,
// an alias, or a later producer does not acquire a new window.
func (session *hlsSession) bindStartupCoverageProducerLocked(pending *hlsAdmission, producerID string) {
	attempt := session.startupAttempt
	if attempt != nil && attempt.granted && attempt.negotiation == session.startupNegotiation &&
		attempt.firstAdmissionRevision+1 == pending.revision && hlsStartupID(pending.request) == attempt.id &&
		time.Now().Before(attempt.claimUntil) {
		attempt.coverageProducer = producerID
	}
}

// All parallel copies of the first primary GET share an absolute deadline,
// opened at the first successful read. Parallel requests must not race a
// short snapshot against the one waiting for coverage. Reloads cannot restart
// the timer, and sufficient snapshots need no timer at all.
func (h *hlsRuntime) startupCoverageDeadline(ctx context.Context, session *hlsSession, producerID string) time.Time {
	if hlsStartupID(ctx) == "" {
		return time.Time{}
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	attempt := h.currentStartupCoverageLocked(ctx, session, producerID)
	if attempt == nil {
		return time.Time{}
	}
	if attempt.coverageUntil.IsZero() {
		attempt.coverageUntil = time.Now().Add(hlsStartupCoverageWait)
		if attempt.claimUntil.Before(attempt.coverageUntil) {
			attempt.coverageUntil = attempt.claimUntil
		}
	}
	return attempt.coverageUntil
}

func (h *hlsRuntime) currentStartupCoverageLocked(ctx context.Context, session *hlsSession, producerID string) *hlsStartupAttempt {
	if !session.matchesStartupAttemptLocked(hlsStartupID(ctx)) || ctx.Err() != nil {
		return nil
	}
	attempt := session.startupAttempt
	if producerID == "" || attempt.coverageProducer != producerID || attempt.negotiation != session.startupNegotiation ||
		attempt.firstAdmissionRevision+1 != session.admissionRevision || !session.demand.initialized ||
		session.demand.state != "Prepared" || session.demand.revision != attempt.playbackRevision ||
		!h.generatedProducerOwnedLocked(session, producerID) {
		return nil
	}
	return attempt
}

func (h *hlsRuntime) startupCoverageCurrent(ctx context.Context, session *hlsSession, producerID string) bool {
	session.mu.Lock()
	defer session.mu.Unlock()
	return h.currentStartupCoverageLocked(ctx, session, producerID) != nil
}

func readGeneratedMediaPlaylist(handle *transcode.ReadHandle) (transcode.MediaPlaylist, error) {
	defer handle.Close()
	data, err := io.ReadAll(io.LimitReader(handle, transcode.MaxPlaylistBytes+1))
	if err != nil {
		return transcode.MediaPlaylist{}, err
	}
	return transcode.ParseMediaPlaylist(data)
}

// A whole producer starts at source zero. The requested start is a point in
// those measured durations, not a segment number and not the amount encoded.
// A real ENDLIST releases the wait even if a shorter tail cannot meet the goal.
// Three target durations leave one extra segment beyond the two Safari can
// initially consume without reaching playable forward coverage on short EVENT
// snapshots. This is a startup heuristic, not a client buffer guarantee.
func hlsStartupPlaylistCovered(playlist transcode.MediaPlaylist, start int64) bool {
	if playlist.Ended || playlist.Type != "EVENT" || playlist.Sequence != 0 {
		return true
	}
	var through int64
	for _, segment := range playlist.Segments {
		through += segment.DurationTicks
	}
	return through-start >= 3*int64(playlist.TargetDuration)*media.TicksPerSecond
}

// Re-read only the already attached producer, never an unbound admission. No
// manifest read handle or lock spans the timer; a missing refresh on deadline
// leaves the last validated snapshot. The handler still reauthorizes before
// sending either snapshot, including after a fallback.
func (h *hlsRuntime) waitStartupCoverage(ctx context.Context, session *hlsSession, producerID, name string, start int64, current transcode.MediaPlaylist) (transcode.MediaPlaylist, error) {
	deadline := h.startupCoverageDeadline(ctx, session, producerID)
	if !time.Now().Before(deadline) {
		return current, ctx.Err()
	}
	read := func() (transcode.MediaPlaylist, error) {
		handle, err := h.generatedProducerArtifact(ctx, session, producerID, name)
		if err != nil {
			return transcode.MediaPlaylist{}, err
		}
		return readGeneratedMediaPlaylist(handle)
	}
	playlist, err := waitHLSStartupPlaylist(ctx, deadline, start, current, read, func() bool {
		return h.startupCoverageCurrent(ctx, session, producerID)
	})
	if err != nil {
		return transcode.MediaPlaylist{}, err
	}
	// Retirement or cancellation can race the last poll or deadline. A
	// remembered snapshot cannot outlive its exact producer's authority.
	if err := h.generatedProducer(ctx, session, producerID); err != nil {
		return transcode.MediaPlaylist{}, err
	}
	return playlist, nil
}

func waitHLSStartupPlaylist(ctx context.Context, deadline time.Time, start int64, current transcode.MediaPlaylist, read func() (transcode.MediaPlaylist, error), active func() bool) (transcode.MediaPlaylist, error) {
	for {
		if err := ctx.Err(); err != nil {
			return transcode.MediaPlaylist{}, err
		}
		remaining := time.Until(deadline)
		if hlsStartupPlaylistCovered(current, start) || remaining <= 0 || !active() {
			return current, ctx.Err()
		}
		timer := time.NewTimer(min(remaining, hlsStartupCoveragePoll))
		select {
		case <-ctx.Done():
			timer.Stop()
			return transcode.MediaPlaylist{}, ctx.Err()
		case <-timer.C:
		}
		if !active() || !time.Now().Before(deadline) {
			return current, ctx.Err()
		}
		updated, err := read()
		if errors.Is(err, transcode.ErrBusy) {
			return current, ctx.Err()
		}
		if err != nil && !errors.Is(err, transcode.ErrOutputUnavailable) {
			return transcode.MediaPlaylist{}, err
		}
		if err == nil && hlsStartupPlaylistExtends(current, updated) {
			current = updated
		}
	}
}

// The parser validates sequence and durations. Keep the same rendition and
// an append-only prefix so an optional refresh cannot replace a valid list.
func hlsStartupPlaylistExtends(current, updated transcode.MediaPlaylist) bool {
	if updated.Sequence != current.Sequence || updated.Type != current.Type || updated.TargetDuration != current.TargetDuration ||
		len(updated.Segments) < len(current.Segments) || updated.InitName != "" {
		return false
	}
	// The parser guarantees that all entries have the same rendition and
	// extension as their first segment.
	return slices.Equal(current.Segments, updated.Segments[:len(current.Segments)])
}
