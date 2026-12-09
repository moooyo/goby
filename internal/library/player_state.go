package library

import (
	"errors"
	"fmt"

	"github.com/moooyo/goby/internal/library/playstate"
)

const maxPlayerStateBytes = playstate.MaxPlayerStateBytes

// PlayerStateUpdate contains optional display hints reported by a player.
// Missing fields retain their previous values; explicit false, zero, and -1
// values remain distinguishable. These hints never authorize media operations
// or replace server-owned position, pause state, item, source, or identity.
type PlayerStateUpdate = playstate.PlayerStateUpdate

// PlayerState is the validated, cumulative subset of client hints stored for a
// playback session. A nil field is still unknown, not an invented zero value.
type PlayerState = playstate.PlayerState

func validatePlayerState(state PlayerState) error {
	if err := playstate.ValidatePlayerState(state); err != nil {
		if errors.Is(err, playstate.ErrInvalidInput) {
			return fmt.Errorf("%w: %s", ErrInvalidInput, err.Error())
		}
		return err
	}
	return nil
}

func encodePlayerStateUpdate(update *PlayerStateUpdate) ([]byte, error) {
	encoded, err := playstate.EncodePlayerStateUpdate(update)
	if err != nil {
		if errors.Is(err, playstate.ErrInvalidInput) {
			return nil, fmt.Errorf("%w: %s", ErrInvalidInput, err.Error())
		}
		return nil, err
	}
	return encoded, nil
}

func decodePlayerState(encoded []byte) (PlayerState, error) {
	state, err := playstate.DecodePlayerState(encoded)
	if err != nil {
		if errors.Is(err, playstate.ErrCorruptState) {
			return PlayerState{}, fmt.Errorf("%w: stored player state is invalid", ErrUnavailable)
		}
		return PlayerState{}, err
	}
	return state, nil
}
