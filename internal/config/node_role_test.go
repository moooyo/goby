package config

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestNodeRoleHelpers(t *testing.T) {
	cases := []struct {
		role          NodeRole
		valid         bool
		effective     NodeRole
		controlPlane  bool
		dataPlane     bool
		requiresLease bool
	}{
		{
			role:          NodeRoleAll,
			valid:         true,
			effective:     NodeRoleAll,
			controlPlane:  true,
			dataPlane:     true,
			requiresLease: true,
		},
		{
			role:          NodeRoleControl,
			valid:         true,
			effective:     NodeRoleControl,
			controlPlane:  true,
			dataPlane:     false,
			requiresLease: true,
		},
		{
			role:          NodeRoleDataPlane,
			valid:         true,
			effective:     NodeRoleDataPlane,
			controlPlane:  false,
			dataPlane:     true,
			requiresLease: false,
		},
		{
			role:          "",
			valid:         false,
			effective:     NodeRoleAll,
			controlPlane:  true,
			dataPlane:     true,
			requiresLease: true,
		},
		{
			role:          NodeRole("worker"),
			valid:         false,
			effective:     NodeRole("worker"),
			controlPlane:  false,
			dataPlane:     false,
			requiresLease: false,
		},
		{
			role:          NodeRole("ALL"),
			valid:         false,
			effective:     NodeRole("ALL"),
			controlPlane:  false,
			dataPlane:     false,
			requiresLease: false,
		},
	}

	for _, tc := range cases {
		name := string(tc.role)
		if name == "" {
			name = "empty"
		}
		t.Run(name, func(t *testing.T) {
			if got := tc.role.Valid(); got != tc.valid {
				t.Errorf("Valid() = %v, want %v", got, tc.valid)
			}
			if got := tc.role.Effective(); got != tc.effective {
				t.Errorf("Effective() = %q, want %q", got, tc.effective)
			}
			if got := tc.role.RunsControlPlane(); got != tc.controlPlane {
				t.Errorf("RunsControlPlane() = %v, want %v", got, tc.controlPlane)
			}
			if got := tc.role.RunsDataPlane(); got != tc.dataPlane {
				t.Errorf("RunsDataPlane() = %v, want %v", got, tc.dataPlane)
			}
			if got := tc.role.RequiresDeploymentLease(); got != tc.requiresLease {
				t.Errorf("RequiresDeploymentLease() = %v, want %v", got, tc.requiresLease)
			}
		})
	}
}

func TestLoadNodeRoleDefaultsAndValidation(t *testing.T) {
	startupConfigEnvironment(t)
	t.Setenv("GOBY_MEDIA_TICKET_SECRET", "")

	for _, tc := range []struct {
		envVal string
		want   NodeRole
	}{
		{envVal: "", want: NodeRoleAll},
		{envVal: "all", want: NodeRoleAll},
		{envVal: "control", want: NodeRoleControl},
		{envVal: "dataplane", want: NodeRoleDataPlane},
	} {
		label := tc.envVal
		if label == "" {
			label = "default_empty"
		}
		t.Run("valid_"+label, func(t *testing.T) {
			t.Setenv("GOBY_NODE_ROLE", tc.envVal)
			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load() with GOBY_NODE_ROLE=%q failed: %v", tc.envVal, err)
			}
			if cfg.NodeRole != tc.want {
				t.Fatalf("NodeRole = %q, want %q", cfg.NodeRole, tc.want)
			}
		})
	}

	for _, invalid := range []string{"worker", "replica", "ALL", "Control", " all ", "data-plane", " "} {
		t.Run("invalid_"+invalid, func(t *testing.T) {
			t.Setenv("GOBY_NODE_ROLE", invalid)
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), "GOBY_NODE_ROLE") {
				t.Fatalf("Load() with GOBY_NODE_ROLE=%q error = %v, want GOBY_NODE_ROLE error", invalid, err)
			}
		})
	}
}

func TestLoadMediaTicketSecretOptionalAndValidated(t *testing.T) {
	startupConfigEnvironment(t)

	for _, role := range []string{"", "all", "control", "dataplane"} {
		label := role
		if label == "" {
			label = "default"
		}
		t.Run("empty_secret_"+label, func(t *testing.T) {
			t.Setenv("GOBY_NODE_ROLE", role)
			t.Setenv("GOBY_MEDIA_TICKET_SECRET", "")
			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load() without media ticket secret (role=%q): %v", role, err)
			}
			if cfg.MediaTicketSecret != "" {
				t.Fatalf("MediaTicketSecret = %q, want empty", cfg.MediaTicketSecret)
			}
		})
	}

	t.Setenv("GOBY_NODE_ROLE", "dataplane")
	for _, short := range []string{"x", "short", strings.Repeat("a", 31)} {
		t.Run("short_"+strconv.Itoa(len(short)), func(t *testing.T) {
			t.Setenv("GOBY_MEDIA_TICKET_SECRET", short)
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), "GOBY_MEDIA_TICKET_SECRET") {
				t.Fatalf("short secret (%d bytes) error = %v, want GOBY_MEDIA_TICKET_SECRET error", len(short), err)
			}
		})
	}

	for _, valid := range []string{strings.Repeat("m", 32), strings.Repeat("t", 64)} {
		t.Run("valid_"+strconv.Itoa(len(valid)), func(t *testing.T) {
			t.Setenv("GOBY_MEDIA_TICKET_SECRET", valid)
			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load() with %d-byte media ticket secret: %v", len(valid), err)
			}
			if cfg.MediaTicketSecret != valid {
				t.Fatalf("MediaTicketSecret len = %d, want %d", len(cfg.MediaTicketSecret), len(valid))
			}
			raw, err := json.Marshal(cfg)
			if err != nil {
				t.Fatalf("json.Marshal(cfg): %v", err)
			}
			if strings.Contains(string(raw), valid) {
				t.Fatalf("marshaled Config leaked MediaTicketSecret")
			}
		})
	}
}

func TestValidateNodeRoleAndMediaTicketSecretBounds(t *testing.T) {
	base := Config{
		DatabaseURL:    "postgres://goby:fixture@localhost:5432/goby",
		PublicURL:      "http://localhost:8096",
		ServerName:     "Goby",
		StartupTimeout: 5 * time.Minute,
	}

	if err := base.Validate(); err != nil {
		t.Fatalf("Validate() with zero NodeRole and empty MediaTicketSecret: %v", err)
	}

	badRole := base
	badRole.NodeRole = NodeRole("unknown")
	if err := badRole.Validate(); err == nil || !strings.Contains(err.Error(), "GOBY_NODE_ROLE") {
		t.Fatalf("Validate() with unknown NodeRole = %v, want GOBY_NODE_ROLE error", err)
	}

	shortSecret := base
	shortSecret.NodeRole = NodeRoleControl
	shortSecret.MediaTicketSecret = strings.Repeat("s", 31)
	if err := shortSecret.Validate(); err == nil || !strings.Contains(err.Error(), "GOBY_MEDIA_TICKET_SECRET") {
		t.Fatalf("Validate() with 31-byte MediaTicketSecret = %v, want GOBY_MEDIA_TICKET_SECRET error", err)
	}

	validDataPlane := base
	validDataPlane.NodeRole = NodeRoleDataPlane
	validDataPlane.MediaTicketSecret = strings.Repeat("s", 32)
	if err := validDataPlane.Validate(); err != nil {
		t.Fatalf("Validate() with valid dataplane config: %v", err)
	}
}
