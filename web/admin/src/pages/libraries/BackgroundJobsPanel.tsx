import { Fragment, useMemo, useState } from 'react';
import type { BackgroundJob, JobState } from '../../api/adminClient';
import {
  collectAvailableJobKinds,
  extractExportBlobKey,
  formatJobTimestamp,
  JOB_STATES,
  jobStateBadgeClass,
  summarizeJobPayload,
} from './librariesHelpers';

export interface BackgroundJobsPanelProps {
  jobs: BackgroundJob[];
  initialLoading: boolean;
  refreshBusy: boolean;
  jobsError: string | null;
  jobsLastUpdated: string | null;
  jobsAutoPoll: boolean;
  onJobsAutoPollChange: (next: boolean) => void;
  jobStateFilter: '' | JobState;
  onJobStateFilterChange: (next: '' | JobState) => void;
  jobKindFilter: string;
  onJobKindFilterChange: (next: string) => void;
  busyActionKeys: ReadonlySet<string>;
  onRefreshJobs: () => void;
  onDownloadExportArchive: (job: BackgroundJob, blobKey: string) => void;
}

export function BackgroundJobsPanel({
  jobs,
  initialLoading,
  refreshBusy,
  jobsError,
  jobsLastUpdated,
  jobsAutoPoll,
  onJobsAutoPollChange,
  jobStateFilter,
  onJobStateFilterChange,
  jobKindFilter,
  onJobKindFilterChange,
  busyActionKeys,
  onRefreshJobs,
  onDownloadExportArchive,
}: BackgroundJobsPanelProps) {
  const [expandedErrorJobId, setExpandedErrorJobId] = useState<number | null>(null);

  const availableJobKinds = useMemo(() => collectAvailableJobKinds(jobs), [jobs]);

  return (
    <div className="panel">
      <div className="panel-header">
        <div>
          <h2 className="panel-title">Background Jobs ({jobs.length})</h2>
          <p className="panel-subtitle">
            Live queue snapshot from <code>GET /admin/v1/jobs</code>
            {jobsLastUpdated ? ` · updated at ${jobsLastUpdated}` : ''}
          </p>
        </div>
        <div className="page-actions">
          <label className="inline-select-label" htmlFor="jobs-state-filter">
            <span>State</span>
            <select
              id="jobs-state-filter"
              className="compact-select"
              value={jobStateFilter}
              onChange={(e) => onJobStateFilterChange(e.target.value as '' | JobState)}
            >
              {JOB_STATES.map((opt) => (
                <option key={opt.value || 'all'} value={opt.value}>
                  {opt.label}
                </option>
              ))}
            </select>
          </label>
          <label className="inline-select-label" htmlFor="jobs-kind-filter">
            <span>Kind</span>
            <select
              id="jobs-kind-filter"
              className="compact-select"
              value={jobKindFilter}
              onChange={(e) => onJobKindFilterChange(e.target.value)}
            >
              <option value="">All kinds</option>
              {availableJobKinds.map((kind) => (
                <option key={kind} value={kind}>
                  {kind}
                </option>
              ))}
            </select>
          </label>
          <label className="checkbox-row" htmlFor="jobs-auto-poll">
            <input
              id="jobs-auto-poll"
              type="checkbox"
              checked={jobsAutoPoll}
              onChange={(e) => onJobsAutoPollChange(e.target.checked)}
            />
            <span>Auto-poll (5s)</span>
          </label>
          <button
            type="button"
            className="btn btn-ghost btn-sm"
            onClick={onRefreshJobs}
            disabled={refreshBusy}
          >
            {refreshBusy ? 'Refreshing...' : 'Refresh Jobs'}
          </button>
        </div>
      </div>

      {jobsError && (
        <div className="alert alert-warn" role="alert">
          {jobsError}
        </div>
      )}

      {jobs.length === 0 ? (
        <div className="empty-state">
          {initialLoading
            ? 'Loading background jobs...'
            : jobStateFilter || jobKindFilter
              ? 'No background jobs match the active filters.'
              : 'No recent background jobs found.'}
        </div>
      ) : (
        <div className="table-wrap">
          <table className="data-table">
            <thead>
              <tr>
                <th>Job ID</th>
                <th>Kind</th>
                <th>Resource &amp; Context</th>
                <th>State</th>
                <th>Attempts</th>
                <th>Updated</th>
                <th>Diagnostics / Output</th>
              </tr>
            </thead>
            <tbody>
              {jobs.map((job) => {
                const payloadParts = summarizeJobPayload(job.payload);
                const exportBlobKey = extractExportBlobKey(job);
                const hasError = Boolean(job.last_error && job.last_error.trim().length > 0);
                const errorExpanded = expandedErrorJobId === job.id;
                const downloading = busyActionKeys.has(`download:${job.id}`);

                return (
                  <Fragment key={job.id}>
                    <tr>
                      <td className="mono">#{job.id}</td>
                      <td className="mono">{job.kind}</td>
                      <td>
                        <div className="mono">{job.resource_key}</div>
                        {payloadParts.length > 0 && (
                          <div className="tag-row" style={{ marginTop: 4 }}>
                            {payloadParts.map((part) => (
                              <span key={part} className="badge badge-neutral">
                                {part}
                              </span>
                            ))}
                          </div>
                        )}
                      </td>
                      <td>
                        <span className={`badge ${jobStateBadgeClass(job.state)}`}>
                          {job.state}
                        </span>
                      </td>
                      <td className="mono">
                        {job.attempts}/{job.max_attempts}
                      </td>
                      <td className="mono">{formatJobTimestamp(job.updated_at)}</td>
                      <td>
                        <div className="action-row">
                          {exportBlobKey && (
                            <button
                              type="button"
                              className="btn btn-primary btn-sm"
                              disabled={downloading}
                              onClick={() => onDownloadExportArchive(job, exportBlobKey)}
                            >
                              {downloading ? 'Downloading...' : 'Download Archive'}
                            </button>
                          )}
                          {hasError && (
                            <button
                              type="button"
                              className="btn btn-danger btn-sm"
                              aria-expanded={errorExpanded}
                              onClick={() =>
                                setExpandedErrorJobId((prev) => (prev === job.id ? null : job.id))
                              }
                            >
                              {errorExpanded ? 'Hide Error' : 'Inspect Error'}
                            </button>
                          )}
                          {!exportBlobKey && !hasError && <span className="muted-mono">—</span>}
                        </div>
                        {hasError && !errorExpanded && (
                          <div className="job-error-preview" title={job.last_error}>
                            {job.last_error && job.last_error.length > 72
                              ? `${job.last_error.slice(0, 72)}…`
                              : job.last_error}
                          </div>
                        )}
                      </td>
                    </tr>

                    {hasError && errorExpanded && (
                      <tr className="subpanel-row">
                        <td colSpan={7}>
                          <div className="job-error-box" role="alert">
                            <div className="job-error-box-header">
                              <strong>Last Error — Job #{job.id}</strong>
                              <span className="muted-mono">
                                attempt {job.attempts}/{job.max_attempts}
                              </span>
                            </div>
                            <pre className="code-viewer code-viewer-sm">{job.last_error}</pre>
                          </div>
                        </td>
                      </tr>
                    )}
                  </Fragment>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
    </div>
  );
}
