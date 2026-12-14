package main

import (
	"net/http"
	"strings"

	"github.com/moooyo/goby/internal/core/jobs"
)

// Roles control work placement, not authorization. Non-default nodes must
// share the same database, CAS, media namespace and cluster configuration.
type nodeRole string

const (
	roleAll         nodeRole = "all"
	roleAPI         nodeRole = "api"
	roleDelivery    nodeRole = "delivery"
	roleIndex       nodeRole = "index"
	roleIngest      nodeRole = "ingest"
	roleMaintenance nodeRole = "maintenance"
)

func (r nodeRole) valid() bool {
	switch r {
	case "", roleAll, roleAPI, roleDelivery, roleIndex, roleIngest, roleMaintenance:
		return true
	}
	return false
}
func (r nodeRole) api() bool            { return r == roleAll || r == roleAPI }
func (r nodeRole) projectsSearch() bool { return r.api() || r == roleIndex }
func (r nodeRole) runsJobs() bool       { return r == roleAll || r == roleIngest || r == roleMaintenance }
func (r nodeRole) acceptsJob(kind string) bool {
	switch r {
	case roleAll:
		return true
	case roleIngest:
		return kind != jobs.KindBlobGC && kind != jobs.KindMetadataExport
	case roleMaintenance:
		return kind == jobs.KindBlobGC || kind == jobs.KindMetadataExport
	}
	return false
}

// Filter before the mux (including its profiling routes). Keep all native
// authentication, observability and ticket checks on the allowed paths.
func (r nodeRole) routes(next http.Handler) http.Handler {
	if r.api() {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		p := req.URL.Path
		allowed := p == "/healthz"
		switch r {
		case roleDelivery:
			allowed = allowed || strings.HasPrefix(p, "/media/v1/")
		case roleIndex:
			if req.Method == http.MethodGet || req.Method == http.MethodHead {
				lib, ok := strings.CutPrefix(p, "/api/v1/libraries/")
				id, items := strings.CutSuffix(lib, "/items")
				allowed = allowed || p == "/api/v1/search" || (ok && items && id != "" && !strings.Contains(id, "/"))
			}
		}
		if !allowed {
			http.NotFound(w, req)
			return
		}
		next.ServeHTTP(w, req)
	})
}
