package config

import "fmt"

// NodeRole selects which Goby subsystems run inside this process.
type NodeRole string

const (
	// NodeRoleAll runs both the control plane and the data plane in a single
	// process. This is the default when GOBY_NODE_ROLE is unset or empty.
	NodeRoleAll NodeRole = "all"

	// NodeRoleControl runs the exclusive leader control plane (deployment lease,
	// schema migrations, library scans, background tasks, and metadata writes).
	NodeRoleControl NodeRole = "control"

	// NodeRoleDataPlane runs a stateless read and media delivery replica
	// (playback, fMP4/HLS streaming, artwork, and subtitles). It skips the
	// exclusive deployment lease and never runs migrations, scans, or tasks.
	NodeRoleDataPlane NodeRole = "dataplane"
)

// MinMediaTicketSecretBytes is the minimum byte length required whenever
// GOBY_MEDIA_TICKET_SECRET is configured for multi-replica ticket verification.
const MinMediaTicketSecretBytes = 32

// Valid reports whether r is one of the recognized explicit node roles.
func (r NodeRole) Valid() bool {
	switch r {
	case NodeRoleAll, NodeRoleControl, NodeRoleDataPlane:
		return true
	default:
		return false
	}
}

// Effective returns r, defaulting an empty NodeRole to NodeRoleAll so zero-value
// Config structs preserve single-node behavior.
func (r NodeRole) Effective() NodeRole {
	if r == "" {
		return NodeRoleAll
	}
	return r
}

// RunsControlPlane reports whether this node role executes control-plane work
// (schema migrations, library scans, scheduled tasks, and metadata mutations).
func (r NodeRole) RunsControlPlane() bool {
	switch r.Effective() {
	case NodeRoleAll, NodeRoleControl:
		return true
	default:
		return false
	}
}

// RunsDataPlane reports whether this node role serves stateless read and media
// delivery traffic (playback, streaming, artwork, and subtitles).
func (r NodeRole) RunsDataPlane() bool {
	switch r.Effective() {
	case NodeRoleAll, NodeRoleDataPlane:
		return true
	default:
		return false
	}
}

// RequiresDeploymentLease reports whether startup must acquire the exclusive
// PostgreSQL deployment lease before serving traffic.
func (r NodeRole) RequiresDeploymentLease() bool {
	return r.RunsControlPlane()
}

func (c Config) validateNodeRole() error {
	if c.NodeRole != "" && !c.NodeRole.Valid() {
		return fmt.Errorf("GOBY_NODE_ROLE must be one of %q, %q, or %q", NodeRoleAll, NodeRoleControl, NodeRoleDataPlane)
	}
	if c.MediaTicketSecret != "" && len(c.MediaTicketSecret) < MinMediaTicketSecretBytes {
		return fmt.Errorf("GOBY_MEDIA_TICKET_SECRET must contain at least %d bytes", MinMediaTicketSecretBytes)
	}
	return nil
}
