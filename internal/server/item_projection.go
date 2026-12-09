package server

import (
	"net/http"

	"github.com/moooyo/goby/internal/embydto"
	"github.com/moooyo/goby/internal/settings"
)

const (
	maxItemProjectionBytes  = embydto.MaxItemProjectionBytes
	maxItemProjectionFields = embydto.MaxItemProjectionFields
)

// itemPresentation contains immutable response-local formatting inputs. Build it
// after the caller's existing authentication and projection normalization.
// Parsing here neither authenticates the request nor adds input validation.
type itemPresentation struct {
	fields                []string
	excludedFields        []string
	enableImages          bool
	enableUserData        bool
	imageTypeLimit        int
	invalidImageTypeLimit bool
	enabledImageTypes     map[string]bool
	deliveryToken         string
	transcoding           settings.TranscodingPolicy
}

func (presentation itemPresentation) toDTO() embydto.ItemPresentation {
	return embydto.ItemPresentation{
		Fields:                presentation.fields,
		ExcludedFields:        presentation.excludedFields,
		EnableImages:          presentation.enableImages,
		EnableUserData:        presentation.enableUserData,
		ImageTypeLimit:        presentation.imageTypeLimit,
		InvalidImageTypeLimit: presentation.invalidImageTypeLimit,
		EnabledImageTypes:     presentation.enabledImageTypes,
		DeliveryToken:         presentation.deliveryToken,
	}
}

func readItemPresentation(r *http.Request) itemPresentation {
	p := embydto.ParseItemPresentation(r)
	return itemPresentation{
		fields:                p.Fields,
		excludedFields:        p.ExcludedFields,
		enableImages:          p.EnableImages,
		enableUserData:        p.EnableUserData,
		imageTypeLimit:        p.ImageTypeLimit,
		invalidImageTypeLimit: p.InvalidImageTypeLimit,
		enabledImageTypes:     p.EnabledImageTypes,
		deliveryToken:         p.DeliveryToken,
		transcoding:           settings.DefaultTranscodingPolicy(),
	}
}

func (s *Server) readItemPresentation(r *http.Request) itemPresentation {
	presentation := readItemPresentation(r)
	presentation.transcoding = s.requestSettings(r).Transcoding
	return presentation
}

func (presentation itemPresentation) applySwitches(item map[string]any) {
	presentation.toDTO().ApplySwitches(item)
}

// normalizeItemProjectionQuery accepts the casing used by ordinary clients
// without changing identifiers, credentials or unrelated business parameters.
// It runs after authentication and before catalog access. Case aliases must
// not compete; repeated lists with the same spelling retain their CSV meaning.
func normalizeItemProjectionQuery(w http.ResponseWriter, r *http.Request) bool {
	normalized, changed, ok := embydto.NormalizeItemProjectionQuery(r.URL.RawQuery)
	if !ok {
		apiError(w, r, http.StatusBadRequest, "invalid_item_projection", "Supply bounded field lists and valid projection or client language options.")
		return false
	}
	if changed {
		copyURL := *r.URL
		copyURL.RawQuery = normalized
		r.URL = &copyURL
	}
	return true
}

func validItemProjectionField(value string) bool {
	return embydto.ValidItemProjectionField(value)
}

// Item identity remains present. Exclusions select optional DTO projections,
// never catalog membership, authorization, original media or playback planning.
// Unknown names remain forward-compatible hints, like unknown Fields values.
func (presentation itemPresentation) applyFieldExclusions(item map[string]any) {
	presentation.toDTO().ApplyFieldExclusions(item)
}
