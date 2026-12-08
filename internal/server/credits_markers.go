package server

import (
	"encoding/json"
	"net/http"

	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
)

func (s *Server) registerCreditsMarkerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /admin/v1/items/{id}/credits", s.requireAdmin(s.adminItemCredits))
	mux.HandleFunc("PUT /admin/v1/items/{id}/credits", s.requireAdmin(s.updateAdminItemCredits))
	mux.HandleFunc("DELETE /admin/v1/items/{id}/credits", s.requireAdmin(s.resetAdminItemCredits))
}

func (s *Server) adminItemCredits(w http.ResponseWriter, r *http.Request) {
	id, ok := adminMetadataID(w, r)
	if !ok || !adminMetadataNoQuery(w, r) {
		return
	}
	actor := r.Context().Value(principalKey).(identity.Principal)
	detail, err := s.library.GetItemCredits(r.Context(), actor, id)
	if err != nil {
		s.creditsError(w, r, err)
		return
	}
	jsonResponse(w, http.StatusOK, detail)
}

func (s *Server) updateAdminItemCredits(w http.ResponseWriter, r *http.Request) {
	s.mutateAdminItemCredits(w, r, false)
}

func (s *Server) resetAdminItemCredits(w http.ResponseWriter, r *http.Request) {
	s.mutateAdminItemCredits(w, r, true)
}

func (s *Server) mutateAdminItemCredits(w http.ResponseWriter, r *http.Request, reset bool) {
	id, ok := adminMetadataID(w, r)
	if !ok || !adminMetadataNoQuery(w, r) {
		return
	}
	var raw json.RawMessage
	if !decodeBody(w, r, &raw) {
		return
	}
	edit, err := decodeCreditsEdit(raw, reset)
	if err != nil {
		apiError(w, r, 400, "invalid_input", "Supply exact revision, source revision and one valid credits start.")
		return
	}
	actor := r.Context().Value(principalKey).(identity.Principal)
	detail, err := s.library.UpdateItemCredits(r.Context(), actor, id, edit, reset)
	if err != nil {
		s.creditsError(w, r, err)
		return
	}
	s.log.Info("administrator credits mutation", "actor_id", actor.User.ID, "item_id", id, "revision", detail.Revision)
	jsonResponse(w, http.StatusOK, detail)
}

func decodeCreditsEdit(raw []byte, reset bool) (library.CreditsEdit, error) {
	var edit library.CreditsEdit
	required := map[string]any{"Revision": &edit.Revision, "SourceRevision": &edit.SourceRevision}
	if !reset {
		required["StartTicks"], required["Provenance"] = &edit.StartTicks, &edit.Provenance
	}
	if err := decodeStrictJSONObject(raw, required); err != nil {
		return edit, err
	}
	return edit, nil
}

var creditsErrorRules = []domainErrorRule{
	errorRule(http.StatusConflict, "credits_revision_conflict", "The credits or media source changed. Reload the current values before editing.", library.ErrCreditsRevisionConflict),
}

func (s *Server) creditsError(w http.ResponseWriter, r *http.Request, err error) {
	s.writeLibraryError(w, r, err, creditsErrorRules)
}
