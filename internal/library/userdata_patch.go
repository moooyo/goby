package library

import (
	"time"

	"github.com/moooyo/goby/internal/library/playstate"
)

// UserDataPatch retains absent, explicit zero/false, and nullable-field removal
// as separate operations. Authority and item visibility are checked by stores.
type UserDataPatch struct {
	PlaybackPositionTicks *int64
	PlayCount             *int
	IsFavorite            *bool
	Played                *bool
	LastPlayedDate        *time.Time
	ClearLastPlayedDate   bool
	Rating                *float64
	ClearRating           bool
	Likes                 *bool
	ClearLikes            bool
	HideFromResume        *bool
}

func (patch UserDataPatch) Validate() error {
	if err := playstate.UserDataPatch(patch).Validate(); err != nil {
		return ErrInvalidInput
	}
	return nil
}
