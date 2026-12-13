package router

import (
	"log/slog"
	"net/http"
	"strings"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	"github.com/moooyo/goby/internal/core/identity"
	mpcompute "github.com/moooyo/goby/internal/mediaplane/compute"
	"github.com/moooyo/goby/internal/platform/obs"
	"github.com/moooyo/goby/internal/webui"
)

// PrimaryRoutes groups the edge HTTP handlers mounted on the primary listener.
type PrimaryRoutes struct {
	Admin       http.Handler
	APIV1       http.Handler
	Media       http.Handler
	PeerSegment http.Handler
	PeerCompute http.Handler
	Emby        http.Handler
	UI          http.Handler
}

// AssemblyConfig supplies all inputs needed to assemble the observability-wrapped
// primary and optional dedicated-internal HTTP handlers for a Goby node.
type AssemblyConfig struct {
	EnableEmby         bool
	ServeUI            bool
	UIDir              string
	InternalListenAddr string
	MetricsToken       string
	TrustedProxies     []string
	Identity           *identity.Service
	Admin              http.Handler
	APIV1              http.Handler
	Media              http.Handler
	PeerSegment        http.Handler
	PeerCompute        http.Handler
	Emby               http.Handler
	HTTPStats          *obs.HTTPMetrics
	Logger             *slog.Logger
}

// AssembleHandlers constructs the observability-wrapped primary HTTP handler
// (including authenticated /admin/v1/debug/pprof/* and optional embedded Web UI)
// and, when InternalListenAddr is set, isolates peer-to-peer routes onto a
// dedicated internal HTTP handler.
func AssembleHandlers(cfg AssemblyConfig) (primary http.Handler, internal http.Handler) {
	defaultPrimaryGroup := "/other"
	if cfg.EnableEmby {
		defaultPrimaryGroup = "/emby"
	}

	primaryPeerSegH, primaryPeerComputeH := cfg.PeerSegment, cfg.PeerCompute
	if strings.TrimSpace(cfg.InternalListenAddr) != "" {
		// Isolate peer-to-peer internal routes exclusively onto the dedicated
		// internal listener, removing them from the public primary handler.
		primaryPeerSegH, primaryPeerComputeH = nil, nil
		internal = obs.WrapObservability(
			BuildInternalHandler(cfg.PeerSegment, cfg.PeerCompute),
			cfg.Logger,
			cfg.HTTPStats,
			"/internal",
		)
	}

	uiHandler, _ := webui.NewHandler(webui.Config{
		Enabled: cfg.ServeUI,
		Dir:     cfg.UIDir,
	})
	pprofHandler := adminapi.NewPprofHandler(cfg.Identity, cfg.MetricsToken)
	primaryMux := http.NewServeMux()
	primaryMux.Handle("/admin/v1/debug/pprof/", pprofHandler)
	primaryMux.Handle("/admin/v1/debug/pprof", pprofHandler)
	primaryMux.Handle("/", BuildPrimaryHandler(PrimaryRoutes{
		Admin:       cfg.Admin,
		APIV1:       cfg.APIV1,
		Media:       cfg.Media,
		PeerSegment: primaryPeerSegH,
		PeerCompute: primaryPeerComputeH,
		Emby:        cfg.Emby,
		UI:          uiHandler,
	}))

	primary = obs.WrapObservability(
		primaryMux,
		cfg.Logger,
		cfg.HTTPStats,
		defaultPrimaryGroup,
		identity.NewTrustedProxyIPResolver(cfg.TrustedProxies),
	)
	return primary, internal
}

// NewH2CProtocols enables HTTP/1.1 alongside unencrypted HTTP/2 (h2c) so LAN,
// Docker, and proxy-to-origin connections multiplex concurrent segment pulls
// over a single TCP connection without external dependencies.
func NewH2CProtocols() *http.Protocols {
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	return &protocols
}

// BuildInternalHandler mounts strictly the mutual-HMAC authenticated peer-to-peer
// internal routes (/internal/v1/segments/* and /internal/v1/compute/segment) for
// dedicated private-interface isolation when GOBY_INTERNAL_LISTEN_ADDR is set.
func BuildInternalHandler(peerSegH, peerComputeH http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case strings.HasPrefix(p, "/internal/v1/segments/"):
			if peerSegH != nil {
				peerSegH.ServeHTTP(w, r)
				return
			}
			http.NotFound(w, r)
		case p == mpcompute.InternalComputeSegmentPath:
			if peerComputeH != nil {
				peerComputeH.ServeHTTP(w, r)
				return
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	})
}

func isExplicitWebUIPath(p string) bool {
	if p == "/" || p == "/admin" || strings.HasPrefix(p, "/admin/") || strings.HasPrefix(p, "/assets/") {
		return true
	}
	switch p {
	case "/index.html", "/favicon.ico", "/favicon.svg", "/manifest.webmanifest":
		return true
	}
	return false
}

// BuildPrimaryHandler mounts native /healthz, /admin/v1/*, /api/v1/*, /media/v1/*,
// internal peer-segment / compute-owner routes, optional embedded/static Web UI
// (/ and /admin/), and the Emby compatibility adapter with strict prefix isolation
// so neither the Web UI nor Emby can ever shadow core API routes.
func BuildPrimaryHandler(r PrimaryRoutes) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		p := req.URL.Path
		switch {
		case p == "/healthz" || p == "/admin/v1" || strings.HasPrefix(p, "/admin/v1/"):
			r.Admin.ServeHTTP(w, req)
		case p == "/api/v1" || strings.HasPrefix(p, "/api/v1/"):
			r.APIV1.ServeHTTP(w, req)
		case p == "/media/v1" || strings.HasPrefix(p, "/media/v1/"):
			r.Media.ServeHTTP(w, req)
		case strings.HasPrefix(p, "/internal/v1/segments/"):
			if r.PeerSegment != nil {
				r.PeerSegment.ServeHTTP(w, req)
				return
			}
			http.NotFound(w, req)
		case p == mpcompute.InternalComputeSegmentPath:
			if r.PeerCompute != nil {
				r.PeerCompute.ServeHTTP(w, req)
				return
			}
			http.NotFound(w, req)
		case r.UI != nil && (req.Method == http.MethodGet || req.Method == http.MethodHead) && isExplicitWebUIPath(p):
			r.UI.ServeHTTP(w, req)
		default:
			if r.Emby != nil {
				r.Emby.ServeHTTP(w, req)
				return
			}
			if r.UI != nil {
				r.UI.ServeHTTP(w, req)
				return
			}
			http.NotFound(w, req)
		}
	})
}
