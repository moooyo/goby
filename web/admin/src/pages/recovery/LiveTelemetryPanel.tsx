import type { RecoveryReadinessResponse } from '../../api/adminClient';
import type { AdminSection } from '../../router';
import {
  evaluateLiveReadiness,
  type RecoveryWorkflowMode,
} from './recoveryHelpers';

export interface LiveTelemetryPanelProps {
  readiness: RecoveryReadinessResponse | null;
  loading: boolean;
  refreshing: boolean;
  error: string | null;
  mode: RecoveryWorkflowMode;
  onRefresh: () => void;
  onSelectSection: (section: AdminSection) => void;
}

function searchStatusLabel(readiness: RecoveryReadinessResponse): {
  text: string;
  badgeClass: string;
} {
  if (!readiness.search.available) {
    return { text: 'Not reported', badgeClass: 'badge-neutral' };
  }
  if (readiness.search.degraded) {
    return { text: 'Degraded', badgeClass: 'badge-err' };
  }
  if (readiness.search.rebuilding) {
    return { text: 'Rebuilding', badgeClass: 'badge-warn' };
  }
  if (readiness.search.ready) {
    return { text: 'Ready', badgeClass: 'badge-ok' };
  }
  return { text: 'Catching up', badgeClass: 'badge-warn' };
}

export function LiveTelemetryPanel({
  readiness,
  loading,
  refreshing,
  error,
  mode,
  onRefresh,
  onSelectSection,
}: LiveTelemetryPanelProps) {
  const findings = evaluateLiveReadiness(readiness, mode);
  const searchMeta = readiness ? searchStatusLabel(readiness) : null;

  return (
    <section
      className="panel recovery-live-panel"
      aria-labelledby="recovery-live-heading"
      data-testid="recovery-live-telemetry"
    >
      <div className="panel-header">
        <div>
          <div className="recovery-section-kicker">
            <span className="badge badge-acc">LIVE SERVER TELEMETRY</span>
            <span className="badge badge-neutral">READ-ONLY</span>
          </div>
          <h2 id="recovery-live-heading" className="panel-title">
            Observed Cluster State
          </h2>
          <p className="panel-subtitle">
            Fetched directly from <code>GET /admin/v1/recovery/readiness</code>. Separate from your
            manual offline checklist below.
          </p>
        </div>
        <div className="action-row">
          {readiness && (
            <span className="muted-mono">
              Checked {new Date(readiness.checked_at).toLocaleTimeString()}
            </span>
          )}
          <button
            type="button"
            className="btn btn-ghost btn-sm"
            onClick={onRefresh}
            disabled={loading || refreshing}
          >
            {refreshing ? 'Refreshing...' : 'Refresh Live Telemetry'}
          </button>
        </div>
      </div>

      {error && (
        <div className="alert alert-err" role="alert">
          Unable to read live recovery telemetry: {error}
        </div>
      )}

      {loading && !readiness ? (
        <div className="muted-mono">Querying live node readiness...</div>
      ) : readiness ? (
        <>
          <div className="kpi-grid recovery-kpi-grid">
            <div className="kpi-card">
              <div className="kpi-label">Node Health</div>
              <div className="kpi-value">
                <span
                  className={`badge ${readiness.health_status === 'ok' ? 'badge-ok' : 'badge-err'}`}
                >
                  {readiness.health_status}
                </span>
              </div>
              <div className="kpi-sub mono">{readiness.node_id}</div>
            </div>

            <div className="kpi-card">
              <div className="kpi-label">Restore Policy</div>
              <div className="kpi-value">
                <span className="badge badge-neutral">
                  {readiness.online_restore_supported ? 'Unexpected' : 'Offline CLI Only'}
                </span>
              </div>
              <div className="kpi-sub mono">{readiness.backup_format}</div>
            </div>

            <div className="kpi-card">
              <div className="kpi-label">Active Traffic & Fleet</div>
              <div className="kpi-value">
                {readiness.active_streams} stream{readiness.active_streams === 1 ? '' : 's'} ·{' '}
                {readiness.active_workers} worker{readiness.active_workers === 1 ? '' : 's'}
              </div>
              <div className="kpi-sub">
                Jobs: {readiness.jobs_running} running · {readiness.jobs_queued} queued ·{' '}
                {readiness.jobs_failed} failed
              </div>
            </div>

            <div className="kpi-card">
              <div className="kpi-label">Catalog & Search Baseline</div>
              <div className="kpi-value">
                {readiness.libraries_count} librar{readiness.libraries_count === 1 ? 'y' : 'ies'} ·{' '}
                {readiness.users_count} user{readiness.users_count === 1 ? '' : 's'}
              </div>
              <div className="kpi-sub">
                Search:{' '}
                {searchMeta && (
                  <span className={`badge ${searchMeta.badgeClass}`}>{searchMeta.text}</span>
                )}
                {readiness.search.available && (
                  <span className="muted-mono"> seq {readiness.search.last_seq}</span>
                )}
              </div>
            </div>

            <div className="kpi-card">
              <div className="kpi-label">Signing Key Rings (Non-Secret)</div>
              <div className="kpi-value">
                {readiness.key_ring.configured ? (
                  <span className="mono">
                    T#{readiness.key_ring.ticket_active_epoch} ({readiness.key_ring.ticket_key_count}
                    ) · W#{readiness.key_ring.worker_active_epoch} (
                    {readiness.key_ring.worker_key_count})
                  </span>
                ) : (
                  <span className="badge badge-neutral">Not wired</span>
                )}
              </div>
              <div className="kpi-sub">
                Blob store: {readiness.blob_store_configured ? 'Configured' : 'Not wired'}
              </div>
            </div>
          </div>

          {findings.length > 0 && (
            <div className="recovery-findings" data-testid="recovery-live-findings">
              {findings.map((finding) => (
                <div
                  key={finding.id}
                  className={`recovery-finding recovery-finding--${finding.severity}`}
                >
                  <div className="recovery-finding-body">
                    <div className="recovery-finding-title">
                      <span
                        className={`badge ${
                          finding.severity === 'err'
                            ? 'badge-err'
                            : finding.severity === 'warn'
                              ? 'badge-warn'
                              : 'badge-ok'
                        }`}
                      >
                        {finding.severity === 'err'
                          ? 'blocker'
                          : finding.severity === 'warn'
                            ? 'check'
                            : 'ok'}
                      </span>
                      <span>{finding.title}</span>
                    </div>
                    <p className="recovery-finding-detail">{finding.detail}</p>
                  </div>
                  {finding.actionSection && finding.actionLabel && (
                    <button
                      type="button"
                      className="btn btn-ghost btn-sm"
                      onClick={() => onSelectSection(finding.actionSection!)}
                    >
                      {finding.actionLabel}
                    </button>
                  )}
                </div>
              ))}
            </div>
          )}
        </>
      ) : null}
    </section>
  );
}
