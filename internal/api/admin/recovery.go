package adminapi

import (
	"context"
	"net/http"
	"time"

	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/jobs"
)

const recoveryBackupFormatV1 = "goby.backup.v1"

// RecoverySearchStatus reports read-only local Tantivy search index telemetry
// relevant to pre-backup checks and post-restore cold rebuild verification.
type RecoverySearchStatus struct {
	Available            bool    `json:"available"`
	Ready                bool    `json:"ready"`
	Rebuilding           bool    `json:"rebuilding"`
	Degraded             bool    `json:"degraded"`
	LastSeq              int64   `json:"last_seq"`
	VisibilityLagSeconds float64 `json:"visibility_lag_seconds"`
}

// RecoveryKeyRingSummary reports non-secret epoch counts for ticket and worker
// HMAC key rings so administrators know which external secret material must be
// backed up separately from logical database archives.
type RecoveryKeyRingSummary struct {
	Configured        bool   `json:"configured"`
	TicketActiveEpoch uint32 `json:"ticket_active_epoch"`
	TicketKeyCount    int    `json:"ticket_key_count"`
	WorkerActiveEpoch uint32 `json:"worker_active_epoch"`
	WorkerKeyCount    int    `json:"worker_key_count"`
}

// RecoveryReadinessResponse is returned by GET /admin/v1/recovery/readiness.
// It exposes strictly read-only live cluster telemetry for the Admin Backup &
// Offline Restore Wizard without accepting paths, credentials, or shell input,
// and explicitly affirms that online restore execution is unsupported.
type RecoveryReadinessResponse struct {
	NodeID                 string                 `json:"node_id"`
	CheckedAt              time.Time              `json:"checked_at"`
	HealthStatus           string                 `json:"health_status"`
	OnlineRestoreSupported bool                   `json:"online_restore_supported"`
	BackupFormat           string                 `json:"backup_format"`
	BlobStoreConfigured    bool                   `json:"blob_store_configured"`
	ActiveStreams          int                    `json:"active_streams"`
	ActiveWorkers          int                    `json:"active_workers"`
	JobsQueued             int64                  `json:"jobs_queued"`
	JobsRunning            int64                  `json:"jobs_running"`
	JobsFailed             int64                  `json:"jobs_failed"`
	LibrariesCount         int                    `json:"libraries_count"`
	UsersCount             int                    `json:"users_count"`
	RevocationStale        bool                   `json:"revocation_stale"`
	Search                 RecoverySearchStatus   `json:"search"`
	KeyRing                RecoveryKeyRingSummary `json:"key_ring"`
}

func (h *Handler) handleRecoveryReadiness(w http.ResponseWriter, r *http.Request, _ identity.Principal) {
	now := h.now().UTC()
	ctx := r.Context()

	resp := RecoveryReadinessResponse{
		NodeID:                 h.nodeID,
		CheckedAt:              now,
		HealthStatus:           "ok",
		OnlineRestoreSupported: false,
		BackupFormat:           recoveryBackupFormatV1,
		BlobStoreConfigured:    h.exportBlobs != nil,
	}

	if h.healthChecker != nil {
		checkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := h.healthChecker(checkCtx)
		cancel()
		if err != nil {
			resp.HealthStatus = "unavailable"
		}
	}

	if h.playstate != nil {
		resp.ActiveStreams = len(h.playstate.ActiveStreams(now))
	}

	if h.workers != nil {
		if list, err := h.workers.ListActive(ctx); err == nil {
			resp.ActiveWorkers = len(list)
		} else {
			resp.HealthStatus = "unavailable"
		}
	}

	if h.libraries != nil {
		if list, err := h.libraries.ListLibraries(ctx); err == nil {
			resp.LibrariesCount = len(list)
		} else {
			resp.HealthStatus = "unavailable"
		}
	}

	if h.identity != nil {
		if count, err := h.identity.CountUsers(ctx); err == nil {
			resp.UsersCount = count
		} else {
			resp.HealthStatus = "unavailable"
		}
	}

	if extProvider := h.extendedOpsMetrics(); extProvider != nil {
		ext := extProvider.ExtendedOpsMetrics()
		resp.JobsQueued = ext.JobsQueued
		resp.JobsRunning = ext.JobsRunning
		resp.JobsFailed = ext.JobsFailed
		resp.RevocationStale = ext.RevocationStale
		resp.Search = RecoverySearchStatus{
			Available:            true,
			Ready:                ext.SearchReady,
			Rebuilding:           ext.SearchRebuilding,
			Degraded:             ext.SearchDegraded,
			LastSeq:              ext.SearchLastSeq,
			VisibilityLagSeconds: ext.SearchVisibilityLag.Seconds(),
		}
	} else {
		resp.JobsQueued, resp.JobsRunning, resp.JobsFailed = h.countRecentJobStates(ctx)
	}

	if h.keyRotator != nil {
		st := h.keyRotator.KeyRingStatus()
		resp.KeyRing = RecoveryKeyRingSummary{
			Configured:        st.TicketKeyCount > 0 || st.WorkerKeyCount > 0,
			TicketActiveEpoch: st.TicketActiveEpoch,
			TicketKeyCount:    st.TicketKeyCount,
			WorkerActiveEpoch: st.WorkerActiveEpoch,
			WorkerKeyCount:    st.WorkerKeyCount,
		}
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) countRecentJobStates(ctx context.Context) (queued, running, failed int64) {
	listFn := func(state jobs.JobState) int64 {
		var (
			list []jobs.Job
			err  error
		)
		switch {
		case h.jobsQueue != nil:
			list, err = h.jobsQueue.ListRecent(ctx, maxJobsLimit, state, "")
		case h.jobs != nil:
			list, err = h.jobs.ListRecent(ctx, maxJobsLimit, state, "")
		default:
			return 0
		}
		if err != nil {
			return 0
		}
		return int64(len(list))
	}
	return listFn(jobs.StateQueued), listFn(jobs.StateRunning), listFn(jobs.StateFailed)
}
