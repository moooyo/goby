package server

import (
	"net/http"
	"net/url"

	"github.com/moooyo/goby/internal/embydto"
	"github.com/moooyo/goby/internal/identity"
)

// embyBusinessQuery separates explicitly supported transport metadata from
// endpoint parameters. Authentication remains the caller's responsibility;
// this helper never resolves a token or authorizes a public or privileged API.
// Reusing the credential parser preserves its header/query conflict rules even
// when a caller exercises the query boundary independently of auth middleware.
func embyBusinessQuery(r *http.Request) (url.Values, error) {
	values, err := embydto.BusinessQuery(r, identity.MaxDeviceFieldBytes)
	if err != nil {
		return nil, identity.ErrInvalidInput
	}
	return values, nil
}

func validEmbyLanguageQuery(values url.Values) bool {
	return embydto.ValidLanguageQuery(values)
}

func validEmbyLanguageHint(value string) bool {
	return embydto.ValidLanguageHint(value)
}
