package server

import (
	"net/http"

	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
)

// applyItemCapabilities belongs before final ExcludeFields projection. It uses
// the real actor rather than a UserId selected for another account's state.
// No filesystem observation or operation admission occurs while listing items.
func (s *Server) applyItemCapabilities(w http.ResponseWriter, r *http.Request, items []map[string]any, detail bool, presentation itemPresentation) bool {
	return s.applyItemCapabilitiesWithPrecomputed(w, r, items, detail, presentation, nil)
}

func (s *Server) applyItemCapabilitiesWithPrecomputed(w http.ResponseWriter, r *http.Request, items []map[string]any, detail bool, presentation itemPresentation, precomputed map[string]library.ItemCapabilities) bool {
	// Excluded display facts do not need an optional capability observation.
	// Download and deletion retain their own current operation authorization.
	wantDelete := (detail || hasField(presentation.fields, "CanDelete")) && !hasField(presentation.excludedFields, "CanDelete")
	wantDownload := (detail || hasField(presentation.fields, "CanDownload")) && !hasField(presentation.excludedFields, "CanDownload")
	if !wantDelete && !wantDownload || len(items) == 0 {
		return true
	}
	actor, ok := r.Context().Value(principalKey).(identity.Principal)
	if !ok {
		s.libraryError(w, r, library.ErrForbidden)
		return false
	}
	ids := make([]string, 0, len(items))
	seen := make(map[string]bool, len(items))
	capabilities := make(map[string]library.ItemCapabilities, len(items))
	for _, item := range items {
		id, _ := item["Id"].(string)
		if id == "" || seen[id] || !itemCapabilityCandidateDTO(item) {
			continue
		}
		seen[id] = true
		if precomputed != nil {
			if capVal, found := precomputed[id]; found {
				capabilities[id] = capVal
				continue
			}
		}
		ids = append(ids, id)
	}
	for start := 0; start < len(ids); start += 1000 {
		batch, err := s.library.ItemCapabilitiesFor(r.Context(), actor, ids[start:min(start+1000, len(ids))])
		if err != nil {
			s.libraryError(w, r, err)
			return false
		}
		for id, capability := range batch {
			capabilities[id] = capability
		}
	}
	for _, item := range items {
		id, _ := item["Id"].(string)
		capability := capabilities[id]
		if wantDelete {
			item["CanDelete"] = capability.CanDelete
		}
		if wantDownload {
			item["CanDownload"] = capability.CanDownload
		}
	}
	return true
}

func itemCapabilityCandidateDTO(item map[string]any) bool {
	kind, _ := item["Type"].(string)
	switch kind {
	case "", "Playlist", "BoxSet":
		return true
	case "Movie", "Episode", "Video", "Audio":
		folder, _ := item["IsFolder"].(bool)
		return !folder
	default:
		return false
	}
}
