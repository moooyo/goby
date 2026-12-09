package server

import (
	"net/http"

	"github.com/moooyo/goby/internal/embydto"
	"github.com/moooyo/goby/internal/identity"
)

func parseEmbyUserQuery(r *http.Request) (identity.UserQuery, error) {
	values, err := embyBusinessQuery(r)
	if err != nil {
		return identity.UserQuery{Limit: 100}, identity.ErrInvalidInput
	}
	parsed, err := embydto.ParseUserQueryValues(values, 100, identity.MaxUserQueryLimit)
	if err != nil {
		return identity.UserQuery{Limit: 100}, identity.ErrInvalidInput
	}
	query := identity.UserQuery{
		IsHidden:                parsed.IsHidden,
		IsDisabled:              parsed.IsDisabled,
		StartIndex:              parsed.StartIndex,
		Limit:                   parsed.Limit,
		NameStartsWithOrGreater: parsed.NameStartsWithOrGreater,
		Descending:              parsed.Descending,
	}
	return query, identity.ValidateUserQuery(query)
}
