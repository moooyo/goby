package library

import (
	"context"

	"github.com/moooyo/goby/internal/library/playstate"
)

// ValidatedPlaybackStop contains immutable cancellation identity only. It is
// minted by the complete current report validation stage, never by a request
// decoder, and is not a reusable AUTH, position, revision or media grant.
type ValidatedPlaybackStop = playstate.ValidatedStop

// PlaybackValidatedStopAction owns a restrictive stop operation. The factory
// installs only its memory fence; Cancel begins existing resource retirement
// before user data can wait. Finish receives true only for the actual authorized
// committed terminal result, never for an early validation snapshot.
type PlaybackValidatedStopAction struct {
	Cancel func(context.Context) error
	Finish func(terminalCommitted bool)
}

type PlaybackValidatedStopFactory func(ValidatedPlaybackStop) (PlaybackValidatedStopAction, error)

// PlaybackSessionAdmission runs with current authority and canonical SHARE
// locks held. It is memory-only, never enqueues and never performs IO or SQL.
// Its cleanup is called if the final check/commit fails. After success the
// caller retains the actual minted owner until metadata is consumed/rejected.
type PlaybackSessionAdmission func(PlaySession) (cleanup func(), err error)

func validatedPlaybackStopIdentity(owner PlaybackOwner, play PlaySession) (ValidatedPlaybackStop, error) {
	stop, err := playstate.NewValidatedStop(
		owner,
		play.ID,
		play.UserID,
		play.AuthSessionID,
		play.DeviceID,
		play.ApplicationKey,
		play.ApplicationClientID,
		play.ItemID,
		play.MediaSourceID,
		play.IsDynamic,
	)
	if err != nil {
		return ValidatedPlaybackStop{}, ErrNotFound
	}
	if _, err := sourceForItem(play.ItemID, play.MediaSourceID); err != nil {
		return ValidatedPlaybackStop{}, err
	}
	return stop, nil
}
