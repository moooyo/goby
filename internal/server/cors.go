package server

import (
	"net/http"

	"github.com/moooyo/goby/internal/httpcore"
)

const embyAllowHeaders = httpcore.EmbyAllowHeaders

// Third-party browser clients use the token-authenticated compatibility API.
// Administrator cookies and CSRF routes remain on the separate same-origin API.
func (s *Server) embyCORS(w http.ResponseWriter, r *http.Request) bool {
	return httpcore.ApplyEmbyCORS(w, r)
}

func validOrigin(origin string) bool {
	return httpcore.ValidOrigin(origin)
}
