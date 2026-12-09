package server

import (
	"net/http"

	"github.com/moooyo/goby/internal/config"
	"github.com/moooyo/goby/internal/identity"
)

type adminObservabilityNodeStatus struct {
	Role                              string `json:"Role"`
	ControlPlane                      bool   `json:"ControlPlane"`
	DataPlane                         bool   `json:"DataPlane"`
	SharedMediaTicketSecretConfigured bool   `json:"SharedMediaTicketSecretConfigured"`
	RemoteWorkersEnabled              bool   `json:"RemoteWorkersEnabled"`
}

type adminObservabilityCQRSStatus struct {
	Enabled         bool   `json:"Enabled"`
	Ready           bool   `json:"Ready"`
	DocCount        int    `json:"DocCount"`
	TrigramCount    int    `json:"TrigramCount"`
	TrackedUsers    int    `json:"TrackedUsers"`
	CatalogEpoch    uint64 `json:"CatalogEpoch"`
	Hits            uint64 `json:"Hits"`
	Fallbacks       uint64 `json:"Fallbacks"`
	UserSeeds       uint64 `json:"UserSeeds"`
	NotifyReceived  uint64 `json:"NotifyReceived"`
	NotifyPublished uint64 `json:"NotifyPublished"`
	NotifyErrors    uint64 `json:"NotifyErrors"`
	Rebuilds        uint64 `json:"Rebuilds"`
}

type adminObservabilityPipeFMP4Status struct {
	Enabled         bool   `json:"Enabled"`
	SessionsStarted uint64 `json:"SessionsStarted"`
	SessionsActive  int64  `json:"SessionsActive"`
	InitServed      uint64 `json:"InitServed"`
	SegmentsServed  uint64 `json:"SegmentsServed"`
	Fallbacks       uint64 `json:"Fallbacks"`
	BytesServed     uint64 `json:"BytesServed"`
}

type adminObservabilityRemoteTranscodeStatus struct {
	Enabled         bool   `json:"Enabled"`
	Dispatched      uint64 `json:"Dispatched"`
	Active          int64  `json:"Active"`
	ArtifactsServed uint64 `json:"ArtifactsServed"`
	Fallbacks       uint64 `json:"Fallbacks"`
	Errors          uint64 `json:"Errors"`
}

type adminObservabilityRuntimeResponse struct {
	Node            adminObservabilityNodeStatus            `json:"Node"`
	CQRS            adminObservabilityCQRSStatus            `json:"CQRS"`
	PipeFMP4        adminObservabilityPipeFMP4Status        `json:"PipeFMP4"`
	RemoteTranscode adminObservabilityRemoteTranscodeStatus `json:"RemoteTranscode"`
}

func (s *Server) adminObservabilityRuntime(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		apiError(w, r, http.StatusBadRequest, "invalid_query", "Runtime observability endpoint does not accept query parameters.")
		return
	}
	principal := observabilityPrincipal(r)
	if err := s.checkObservabilityAdministrator(r.Context(), principal, identity.AdministratorNative); err != nil {
		s.observabilityError(w, r, err, true)
		return
	}
	s.writeAdminObservabilityRuntime(w)
}

func (s *Server) writeAdminObservabilityRuntime(w http.ResponseWriter) {
	jsonResponse(w, http.StatusOK, s.adminObservabilityRuntimeSnapshot())
}

func (s *Server) adminObservabilityRuntimeSnapshot() adminObservabilityRuntimeResponse {
	role := config.NodeRoleAll
	sharedTicketConfigured := false
	remoteWorkersEnabled := false
	if s != nil {
		role = s.cfg.NodeRole.Effective()
		sharedTicketConfigured = s.cfg.MediaTicketSecret != ""
		remoteWorkersEnabled = s.remoteWorkers != nil && s.remoteWorkers.registry != nil
	}

	cqrsEnabled := s != nil && s.cqrs != nil && s.cqrs.Enabled()
	cqrsStats := s.cqrsStatus()

	var pipeMetrics hlsPipeFMP4MetricsSnapshot
	var remoteMetrics hlsRemoteWorkerMetricsSnapshot
	pipeEnabled := false
	remoteTranscodeEnabled := false
	if s != nil && s.hls != nil {
		pipeMetrics = s.hls.pipeFMP4Metrics()
		remoteMetrics = s.hls.remoteWorkerMetrics()
		pipeEnabled = s.hls.pipeFMP4 != nil && hlsPipeFMP4Enabled()
		remoteTranscodeEnabled = remoteWorkersEnabled && s.hls.remoteWorker != nil && hlsRemoteTranscodeOffloadEnabled()
	}

	return adminObservabilityRuntimeResponse{
		Node: adminObservabilityNodeStatus{
			Role:                              string(role),
			ControlPlane:                      role.RunsControlPlane(),
			DataPlane:                         role.RunsDataPlane(),
			SharedMediaTicketSecretConfigured: sharedTicketConfigured,
			RemoteWorkersEnabled:              remoteWorkersEnabled,
		},
		CQRS: adminObservabilityCQRSStatus{
			Enabled:         cqrsEnabled,
			Ready:           cqrsStats.Ready,
			DocCount:        cqrsStats.DocCount,
			TrigramCount:    cqrsStats.TrigramCount,
			TrackedUsers:    cqrsStats.TrackedUsers,
			CatalogEpoch:    cqrsStats.CatalogEpoch,
			Hits:            cqrsStats.Hits,
			Fallbacks:       cqrsStats.Fallbacks,
			UserSeeds:       cqrsStats.UserSeeds,
			NotifyReceived:  cqrsStats.NotifyReceived,
			NotifyPublished: cqrsStats.NotifyPublished,
			NotifyErrors:    cqrsStats.NotifyErrors,
			Rebuilds:        cqrsStats.Rebuilds,
		},
		PipeFMP4: adminObservabilityPipeFMP4Status{
			Enabled:         pipeEnabled,
			SessionsStarted: pipeMetrics.SessionsStarted,
			SessionsActive:  max(int64(0), pipeMetrics.SessionsActive),
			InitServed:      pipeMetrics.InitServed,
			SegmentsServed:  pipeMetrics.SegmentsServed,
			Fallbacks:       pipeMetrics.Fallbacks,
			BytesServed:     pipeMetrics.BytesServed,
		},
		RemoteTranscode: adminObservabilityRemoteTranscodeStatus{
			Enabled:         remoteTranscodeEnabled,
			Dispatched:      remoteMetrics.Dispatched,
			Active:          max(int64(0), remoteMetrics.Active),
			ArtifactsServed: remoteMetrics.ArtifactsServed,
			Fallbacks:       remoteMetrics.Fallbacks,
			Errors:          remoteMetrics.Errors,
		},
	}
}
