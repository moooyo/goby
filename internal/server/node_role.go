package server

import (
	"net/http"

	"github.com/moooyo/goby/internal/config"
)

const (
	dataPlaneReadOnlyErrorCode    = "dataplane_read_only"
	dataPlaneReadOnlyErrorMessage = "This control-plane operation must be executed on a control node."
)

// isDataPlaneOnly reports whether this Server runs strictly as a stateless
// dataplane replica without control-plane responsibilities.
func (s *Server) isDataPlaneOnly() bool {
	return s != nil && s.cfg.NodeRole.Effective() == config.NodeRoleDataPlane
}

// runsControlPlane reports whether this Server executes control-plane work
// (schema migrations, library scans, scheduled tasks, and metadata mutations).
func (s *Server) runsControlPlane() bool {
	return s == nil || s.cfg.NodeRole.RunsControlPlane()
}

// requireControlPlane guards control-plane endpoints on stateless dataplane
// replicas by rejecting requests with 503 Service Unavailable JSON before
// invoking next. On "all" and "control" nodes it returns next directly with
// zero per-request overhead.
func (s *Server) requireControlPlane(next http.HandlerFunc) http.HandlerFunc {
	if !s.isDataPlaneOnly() {
		return next
	}
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Goby-Node-Role", string(config.NodeRoleDataPlane))
		apiError(w, r, http.StatusServiceUnavailable, dataPlaneReadOnlyErrorCode, dataPlaneReadOnlyErrorMessage)
	}
}

// dataPlaneNodeRoleMetadata returns structured node role metadata suitable for
// health and diagnostic responses.
func (s *Server) dataPlaneNodeRoleMetadata() map[string]any {
	role := config.NodeRoleAll
	if s != nil {
		role = s.cfg.NodeRole.Effective()
	}
	return map[string]any{
		"node_role":     string(role),
		"control_plane": role.RunsControlPlane(),
		"data_plane":    role.RunsDataPlane(),
	}
}
