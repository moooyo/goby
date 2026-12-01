package library

import (
	"errors"
	"time"
)

var errSeekIndexPublicationBusy = errors.New("seek index publication proof could not acquire read capacity")

type seekIndexRetry struct {
	until           time.Time
	publicationBusy bool
}

func (r seekIndexRetry) Error() string {
	if r.publicationBusy {
		return errSeekIndexPublicationBusy.Error()
	}
	return "optional seek indexing yielded before source work"
}

// singleSeekIndexCause recognizes only an exact outcome with successful
// cleanup. Do not recover a retry from an error joined with a rollback,
// descriptor retirement, or cancellation failure.
func singleSeekIndexCause(err error) error {
	for {
		joined, ok := err.(interface{ Unwrap() []error })
		if !ok {
			return err
		}
		inner := joined.Unwrap()
		if len(inner) != 1 {
			return nil
		}
		err = inner[0]
	}
}

// SeekIndexRetryOutcome reports a clean worker handoff. A playback deadline
// and a publication refusal can coexist in one child. Only the latter spends
// the durable publication retry budget.
func SeekIndexRetryOutcome(err error) (until time.Time, publicationBusy, ok bool) {
	retry, ok := singleSeekIndexCause(err).(seekIndexRetry)
	return retry.until, retry.publicationBusy, ok && (!retry.until.IsZero() || retry.publicationBusy)
}
