import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { AdminApiError } from '../api/adminClient';
import type { AdminClient, RecoveryReadinessResponse } from '../api/adminClient';
import type { AdminSection } from '../router';
import { CommandBlock } from './recovery/CommandBlock';
import { LiveTelemetryPanel } from './recovery/LiveTelemetryPanel';
import {
  buildWizardSteps,
  DEPLOYMENT_SCENARIOS,
  validateArchiveTag,
  type BackupScopeMode,
  type BlobStorageTopology,
  type DeploymentScenario,
  type RecoveryWorkflowMode,
  type RestoreTargetState,
} from './recovery/recoveryHelpers';
import { RollbackPanel } from './recovery/RollbackPanel';

export interface RecoveryPageProps {
  client: AdminClient;
  realtimeTick?: number;
  onSelectSection: (section: AdminSection) => void;
  onUnauthorized: () => void;
}

export function RecoveryPage({
  client,
  realtimeTick = 0,
  onSelectSection,
  onUnauthorized,
}: RecoveryPageProps) {
  const [readiness, setReadiness] = useState<RecoveryReadinessResponse | null>(null);
  const [initialLoading, setInitialLoading] = useState(true);
  const [refreshing, setRefreshing] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const hasLoadedRef = useRef(false);
  const loadingRef = useRef(false);
  const lastRequestRef = useRef(0);

  // Local runbook configuration (closed enums + strictly validated archive tag; zero credentials or raw paths).
  const [mode, setMode] = useState<RecoveryWorkflowMode>('backup');
  const [scenario, setScenario] = useState<DeploymentScenario>('single_node_compose');
  const [backupScope, setBackupScope] = useState<BackupScopeMode>('full');
  const [restoreTarget, setRestoreTarget] = useState<RestoreTargetState>('empty');
  const [storageTopology, setStorageTopology] = useState<BlobStorageTopology>('local_cas');
  const [archiveTag, setArchiveTag] = useState('');

  // Step navigation & strictly local operator self-check notes (never represents server execution state).
  const [activeStepIndex, setActiveStepIndex] = useState(0);
  const [showAllSteps, setShowAllSteps] = useState(false);
  const [manualNotes, setManualNotes] = useState<Record<string, boolean>>({});

  const loadReadiness = useCallback(
    async (opts: { silent?: boolean } = {}) => {
      if (loadingRef.current) return;
      loadingRef.current = true;
      lastRequestRef.current = Date.now();
      const silent = opts.silent ?? false;
      if (!silent) {
        if (hasLoadedRef.current) {
          setRefreshing(true);
        } else {
          setInitialLoading(true);
        }
        setError(null);
      }
      try {
        const res = await client.getRecoveryReadiness();
        hasLoadedRef.current = true;
        setReadiness(res);
        setError(null);
      } catch (err: unknown) {
        if (err instanceof AdminApiError && err.status === 401) {
          onUnauthorized();
          return;
        }
        setError(err instanceof Error ? err.message : 'Failed to query recovery readiness.');
      } finally {
        loadingRef.current = false;
        setInitialLoading(false);
        setRefreshing(false);
      }
    },
    [client, onUnauthorized],
  );

  useEffect(() => {
    void loadReadiness();
  }, [loadReadiness]);

  useEffect(() => {
    if (realtimeTick <= 0) return;
    // Events are hints, not a reason to recount the whole user base on every tick.
    const delay = Math.max(0, lastRequestRef.current + 15000 - Date.now());
    if (!delay) {
      void loadReadiness({ silent: true });
      return;
    }
    const timer = window.setTimeout(() => void loadReadiness({ silent: true }), delay);
    return () => window.clearTimeout(timer);
  }, [realtimeTick, loadReadiness]);

  const tagValidation = useMemo(() => validateArchiveTag(archiveTag), [archiveTag]);
  const safeTag = tagValidation.valid ? tagValidation.sanitizedTag : '';

  const steps = useMemo(
    () =>
      buildWizardSteps({
        scenario,
        mode,
        backupScope,
        restoreTarget,
        storageTopology,
        archiveTag,
      }),
    [scenario, mode, backupScope, restoreTarget, storageTopology, archiveTag],
  );

  useEffect(() => {
    setActiveStepIndex((prev) => (prev >= steps.length ? 0 : prev));
  }, [steps.length]);

  const allChecklistIds = useMemo(
    () => steps.flatMap((s) => s.manualChecks.map((c) => c.id)),
    [steps],
  );
  const checkedNotesCount = useMemo(
    () => allChecklistIds.filter((id) => Boolean(manualNotes[id])).length,
    [allChecklistIds, manualNotes],
  );

  function handleSwitchMode(nextMode: RecoveryWorkflowMode) {
    setMode(nextMode);
    setActiveStepIndex(0);
  }

  function handleToggleManualNote(checkId: string) {
    setManualNotes((prev) => ({ ...prev, [checkId]: !prev[checkId] }));
  }

  function handleClearManualNotes() {
    setManualNotes((prev) => {
      const next = { ...prev };
      for (const id of allChecklistIds) {
        delete next[id];
      }
      return next;
    });
  }

  const visibleSteps = showAllSteps ? steps : [steps[activeStepIndex] ?? steps[0]];

  return (
    <div className="page-stack">
      <div className="page-header">
        <div>
          <h1 className="page-title">Backup & Offline Restore</h1>
          <p className="page-subtitle">
            Guided host CLI runbooks for coordinated PostgreSQL 17 and CAS BlobStore snapshots
            (<code>goby.backup.v1</code>).
          </p>
        </div>
        <div className="action-row">
          <span className="badge badge-neutral" data-testid="offline-only-badge">
            Offline CLI Only · Zero Web Execution
          </span>
        </div>
      </div>

      <div className="alert alert-warn" role="note" data-testid="recovery-policy-banner">
        <strong>Offline-only policy:</strong> Online restore execution is disabled by design. This
        console never accepts database credentials, arbitrary file paths, or shell strings, and
        never executes <code>goby backup</code> or <code>goby restore</code> inside the web server
        process. Run the generated commands directly on your deployment host.
      </div>

      <LiveTelemetryPanel
        readiness={readiness}
        loading={initialLoading}
        refreshing={refreshing}
        error={error}
        mode={mode}
        onRefresh={() => void loadReadiness()}
        onSelectSection={onSelectSection}
      />

      <section className="panel" aria-labelledby="recovery-config-heading">
        <div className="panel-header">
          <div>
            <h2 id="recovery-config-heading" className="panel-title">
              Deployment Scenario & Runbook Options
            </h2>
            <p className="panel-subtitle">
              All options stay in your browser to generate copyable host CLI commands — nothing is
              sent to the server.
            </p>
          </div>
        </div>

        <div
          className="recovery-mode-tabs"
          role="tablist"
          aria-label="Recovery workflow mode"
        >
          <button
            type="button"
            role="tab"
            aria-selected={mode === 'backup'}
            className={`recovery-mode-tab${mode === 'backup' ? ' is-active' : ''}`}
            onClick={() => handleSwitchMode('backup')}
          >
            <span className="recovery-mode-tab-title">Create & Verify Backup</span>
            <span className="recovery-mode-tab-sub mono">goby backup</span>
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={mode === 'restore'}
            className={`recovery-mode-tab${mode === 'restore' ? ' is-active' : ''}`}
            onClick={() => handleSwitchMode('restore')}
          >
            <span className="recovery-mode-tab-title">Offline Restore</span>
            <span className="recovery-mode-tab-sub mono">goby restore</span>
          </button>
        </div>

        <div className="recovery-scenario-grid" role="radiogroup" aria-label="Deployment scenario">
          {DEPLOYMENT_SCENARIOS.map((item) => {
            const selected = item.id === scenario;
            return (
              <button
                key={item.id}
                type="button"
                role="radio"
                aria-checked={selected}
                className={`recovery-scenario-card${selected ? ' is-selected' : ''}`}
                onClick={() => setScenario(item.id)}
              >
                <div className="recovery-scenario-title">{item.label}</div>
                <div className="recovery-scenario-ref mono">{item.composeRef}</div>
                <p className="recovery-scenario-summary">{item.summary}</p>
              </button>
            );
          })}
        </div>

        <div className="form-grid">
          <div className="field">
            <label htmlFor="recovery-backup-scope">
              {mode === 'backup' ? 'Backup Archive Scope' : 'Archive Mode Being Restored'}
            </label>
            <select
              id="recovery-backup-scope"
              value={backupScope}
              onChange={(e) => setBackupScope(e.target.value as BackupScopeMode)}
            >
              <option value="full">Full snapshot (PostgreSQL + referenced CAS blobs)</option>
              <option value="metadata_only">
                Metadata-only snapshot (--include-blobs=false; tables only)
              </option>
            </select>
          </div>

          <div className="field">
            <label htmlFor="recovery-storage-topology">CAS BlobStore Topology</label>
            <select
              id="recovery-storage-topology"
              value={storageTopology}
              onChange={(e) => setStorageTopology(e.target.value as BlobStorageTopology)}
            >
              <option value="local_cas">Local CAS volume (GOBY_BLOB_DIR / goby-blobs)</option>
              <option value="s3_cas">Shared S3/MinIO CAS (GOBY_S3_ENDPOINT + GOBY_S3_BUCKET)</option>
            </select>
          </div>

          {mode === 'restore' && (
            <div className="field">
              <label htmlFor="recovery-target-state">Target PostgreSQL 17 Database State</label>
              <select
                id="recovery-target-state"
                value={restoreTarget}
                onChange={(e) => setRestoreTarget(e.target.value as RestoreTargetState)}
              >
                <option value="empty">Fresh / empty database (omit --force)</option>
                <option value="overwrite">
                  Overwrite existing initialized database (pass --force)
                </option>
              </select>
            </div>
          )}

          <div className="field">
            <label htmlFor="recovery-archive-tag">Optional Archive Label (No Paths)</label>
            <input
              id="recovery-archive-tag"
              type="text"
              className="prefix-input"
              value={archiveTag}
              onChange={(e) => setArchiveTag(e.target.value)}
              placeholder="e.g. pre-v6-cutover (leave blank for timestamp)"
              maxLength={40}
              aria-invalid={!tagValidation.valid}
              aria-describedby="recovery-archive-tag-help"
            />
            <span
              id="recovery-archive-tag-help"
              className={tagValidation.valid ? 'muted-mono' : 'recovery-field-error'}
            >
              {tagValidation.valid
                ? 'Optional lowercase slug [a-z0-9-] inserted into goby-backup-<label>.tar.gz.'
                : tagValidation.error}
            </span>
          </div>
        </div>
      </section>

      <section
        className="panel recovery-runbook-panel"
        aria-labelledby="recovery-runbook-heading"
        data-testid="recovery-manual-runbook"
      >
        <div className="panel-header">
          <div>
            <div className="recovery-section-kicker">
              <span className="badge badge-neutral">MANUAL OPERATOR RUNBOOK</span>
              <span className="badge badge-neutral">LOCAL NOTES ONLY</span>
            </div>
            <h2 id="recovery-runbook-heading" className="panel-title">
              {mode === 'backup'
                ? 'Step-by-Step Backup Guide'
                : 'Step-by-Step Offline Restore Guide'}
            </h2>
            <p className="panel-subtitle">
              Checkboxes track your own terminal notes locally in memory — Goby does not monitor or
              confirm commands executed outside this console.
            </p>
          </div>
          <div className="action-row">
            <span className="muted-mono" data-testid="manual-notes-counter">
              Local notes: {checkedNotesCount} / {allChecklistIds.length} marked
            </span>
            {checkedNotesCount > 0 && (
              <button
                type="button"
                className="btn btn-ghost btn-sm"
                onClick={handleClearManualNotes}
              >
                Clear notes
              </button>
            )}
            <button
              type="button"
              className="btn btn-ghost btn-sm"
              onClick={() => setShowAllSteps((v) => !v)}
            >
              {showAllSteps ? 'Focus single step' : 'Show all steps'}
            </button>
          </div>
        </div>

        {!showAllSteps && (
          <nav className="recovery-step-nav" aria-label="Runbook steps">
            {steps.map((step, idx) => {
              const active = idx === activeStepIndex;
              return (
                <button
                  key={step.id}
                  type="button"
                  className={`recovery-step-pill${active ? ' is-active' : ''}`}
                  aria-current={active ? 'step' : undefined}
                  onClick={() => setActiveStepIndex(idx)}
                >
                  <span className="recovery-step-num">Step {step.stepNumber}</span>
                  <span className="recovery-step-label">{step.title}</span>
                </button>
              );
            })}
          </nav>
        )}

        <div className="recovery-steps-stack">
          {visibleSteps.map((step) => (
            <article
              key={step.id}
              className="recovery-step-card"
              data-testid={`wizard-step-${step.id}`}
            >
              <div className="recovery-step-header">
                <span className="badge badge-acc">
                  Step {step.stepNumber} of {steps.length}
                </span>
                <h3 className="recovery-step-title">{step.title}</h3>
              </div>
              <p className="recovery-step-summary">{step.summary}</p>

              {step.cautions.length > 0 && (
                <ul className="recovery-caution-list">
                  {step.cautions.map((caution, i) => (
                    <li key={`${step.id}-caution-${i}`}>{caution}</li>
                  ))}
                </ul>
              )}

              {step.commands.length > 0 && (
                <div className="recovery-cmd-stack">
                  {step.commands.map((cmd) => (
                    <CommandBlock key={cmd.id} item={cmd} />
                  ))}
                </div>
              )}

              {step.manualChecks.length > 0 && (
                <div className="recovery-checklist">
                  <div className="recovery-checklist-heading">
                    Manual Operator Self-Check (Local Note — Not Server-Verified)
                  </div>
                  {step.manualChecks.map((check) => {
                    const checked = Boolean(manualNotes[check.id]);
                    return (
                      <label
                        key={check.id}
                        className={`recovery-check-item${checked ? ' is-checked' : ''}`}
                      >
                        <input
                          type="checkbox"
                          checked={checked}
                          onChange={() => handleToggleManualNote(check.id)}
                        />
                        <span className="recovery-check-text">
                          <span className="recovery-check-label">{check.label}</span>
                          <span className="recovery-check-detail">{check.detail}</span>
                        </span>
                      </label>
                    );
                  })}
                </div>
              )}
            </article>
          ))}
        </div>

        {!showAllSteps && (
          <div className="recovery-step-footer">
            <button
              type="button"
              className="btn btn-ghost"
              disabled={activeStepIndex === 0}
              onClick={() => setActiveStepIndex((i) => Math.max(0, i - 1))}
            >
              Previous Step
            </button>
            <button
              type="button"
              className="btn btn-primary"
              disabled={activeStepIndex >= steps.length - 1}
              onClick={() => setActiveStepIndex((i) => Math.min(steps.length - 1, i + 1))}
            >
              Next Step
            </button>
          </div>
        )}
      </section>

      <RollbackPanel scenario={scenario} sanitizedTag={safeTag} />
    </div>
  );
}
