package server

import (
	"context"
	"net/http"

	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
)

func (s *Server) adminRereadLocalBackdrop(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id, ok := adminMetadataID(w, r)
	if !ok || !adminEmptyMutation(w, r) {
		return
	}
	lockID, ok := localBackdropLockHeaderValue(w, r, false)
	if !ok {
		return
	}
	actor := r.Context().Value(principalKey).(identity.Principal)
	var result library.LocalBackdropRereadResult
	var err error
	if lockID == "" {
		result, err = s.library.RereadLocalBackdrop(r.Context(), actor, id)
	} else {
		result, err = s.library.RereadLockedLocalBackdrop(r.Context(), actor, id, lockID)
	}
	if err != nil {
		s.localBackdropError(w, r, err)
		return
	}
	jsonResponse(w, http.StatusOK, result)
}

var localBackdropErrorRules = []domainErrorRule{
	errorRule(http.StatusForbidden, "access_denied", "The local backdrop operation is not permitted for this session.", library.ErrForbidden),
	errorRule(http.StatusServiceUnavailable, "local_backdrop_unavailable", "The local backdrop operation is currently unavailable. Check the lock and catalog state before retrying.", library.ErrUnavailable, context.DeadlineExceeded, context.Canceled),
	errorRule(http.StatusConflict, "local_backdrop_locked", "A local backdrop execution lock is already held.", library.ErrLocalBackdropLocked),
	errorRule(http.StatusConflict, "local_backdrop_lock_expired", "The execution window has expired. Check the artwork and release the lock explicitly.", library.ErrLocalBackdropLockExpired),
	errorRule(http.StatusConflict, "local_backdrop_lock_changed", "The execution lock does not match the request.", library.ErrLocalBackdropLockChanged),
	errorRule(http.StatusConflict, "local_backdrop_busy", "The library or catalog writer is not ready for a local backdrop reread.", library.ErrBusy),
	errorRule(http.StatusConflict, "local_backdrop_source_changed", "The current source could not be verified against the indexed series and scan.", library.ErrSourceChanged),
	errorRule(http.StatusConflict, "local_backdrop_disabled", "Local artwork reading is disabled for this library.", library.ErrLocalBackdropDisabled),
	errorRule(http.StatusConflict, "local_backdrop_not_pending", "This series has no eligible image-only pending import.", library.ErrLocalBackdropNotPending),
	errorRule(http.StatusConflict, "local_backdrop_other_images", "Other selected local artwork does not match the accepted artwork.", library.ErrLocalBackdropOtherImages),
	errorRule(http.StatusConflict, "local_backdrop_shadowed", "Managed or provider backdrop artwork is already present.", library.ErrLocalBackdropShadowed),
	errorRule(http.StatusConflict, "local_backdrop_online_gap", "Finishing this import would expose missing artwork to online image processing.", library.ErrLocalBackdropOnlineGap),
	errorRule(http.StatusUnprocessableEntity, "local_backdrop_rejected", "A nonempty, fully valid local backdrop set could not be verified.", library.ErrLocalBackdropRejected),
}

func (s *Server) localBackdropError(w http.ResponseWriter, r *http.Request, err error) {
	s.writeLibraryError(w, r, err, localBackdropErrorRules)
}
