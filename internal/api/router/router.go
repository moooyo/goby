package router

import (
	"log/slog"
	"net/http"
	"strings"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/platform/obs"
	"github.com/moooyo/goby/internal/webui"
)

// PrimaryRoutes groups the edge HTTP handlers mounted on the primary listener.
type PrimaryRoutes struct {
	Admin http.Handler
	APIV1 http.Handler
	Media http.Handler
	Emby  http.Handler
	UI    http.Handler
}

// AssemblyConfig supplies all inputs needed to assemble the observability-wrapped
// primary HTTP handler for a Goby node.
type AssemblyConfig struct {
	EnableEmby     bool
	ServeUI        bool
	UIDir          string
	MetricsToken   string
	TrustedProxies []string
	Identity       *identity.Service
	Admin          http.Handler
	APIV1          http.Handler
	Media          http.Handler
	Emby           http.Handler
	HTTPStats      *obs.HTTPMetrics
	Logger         *slog.Logger
}

// AssembleHandlers constructs the observability-wrapped primary HTTP handler
// (including authenticated /admin/v1/debug/pprof/* and optional embedded Web UI).
func AssembleHandlers(cfg AssemblyConfig) http.Handler {
	defaultPrimaryGroup := "/other"
	if cfg.EnableEmby {
		defaultPrimaryGroup = "/emby"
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
		Admin: cfg.Admin,
		APIV1: cfg.APIV1,
		Media: cfg.Media,
		Emby:  cfg.Emby,
		UI:    uiHandler,
	}))

	return obs.WrapObservability(
		primaryMux,
		cfg.Logger,
		cfg.HTTPStats,
		defaultPrimaryGroup,
		identity.NewTrustedProxyIPResolver(cfg.TrustedProxies),
	)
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

func isExplicitWebUIPath(p string) bool {
	if p == "/" || p == "/admin" || strings.HasPrefix(p, "/admin/") || strings.HasPrefix(p, "/assets/") {
		return true
	}
	switch p {
	case "/index.html", "/favicon.ico", "/favicon.svg", "/manifest.webmanifest",
		"/goby-range-sw.js", "/wasm/goby_audio.mjs", "/wasm/goby_audio.wasm":
		return true
	}
	return false
}

// BuildPrimaryHandler mounts native /healthz, /admin/v1/*, /api/v1/*, /media/v1/*,
// optional embedded/static Web UI (/ and /admin/), and the Emby compatibility
// adapter with strict prefix isolation so neither the Web UI nor Emby can ever
// shadow core API routes.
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
