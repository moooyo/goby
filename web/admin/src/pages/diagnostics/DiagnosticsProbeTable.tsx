import { Fragment, useEffect, useState } from 'react';
import { formatBytes } from '../../api/adminClient';
import type { MediaDiagnosticEntry } from '../../api/adminClient';
import { DiagnosticItemLink } from './DiagnosticItemLink';
import {
  formatIssueLabel,
  probeStateBadgeClass,
  resolveProbeFailureDetail,
  type FailedProbeJobInfo,
} from './diagnosticsHelpers';

export interface DiagnosticsProbeTableProps {
  category: 'probe_failed' | 'probe_pending';
  items: MediaDiagnosticEntry[];
  busyActionKeys: ReadonlySet<string>;
  failedProbeJobs: ReadonlyMap<number, FailedProbeJobInfo>;
  onOpenMetadata: (itemId: number) => void;
  onReprobeAsset: (entry: MediaDiagnosticEntry) => void;
  onOpenLibraries: () => void;
}

export function DiagnosticsProbeTable({
  category,
  items,
  busyActionKeys,
  failedProbeJobs,
  onOpenMetadata,
  onReprobeAsset,
  onOpenLibraries,
}: DiagnosticsProbeTableProps) {
  const [expandedRowKey, setExpandedRowKey] = useState<string | null>(null);

  useEffect(() => {
    setExpandedRowKey(null);
  }, [category]);

  return (
    <table className="data-table">
      <thead>
        <tr>
          <th>Item</th>
          <th>Library</th>
          <th>File Path</th>
          <th>{category === 'probe_failed' ? 'Probe State & Failure Details' : 'Probe State'}</th>
          <th>Actions</th>
        </tr>
      </thead>
      <tbody>
        {items.map((entry, idx) => {
          const rowKey = `probe-${entry.asset_id ?? idx}-${entry.item_id ?? idx}`;
          const reprobeBusy = busyActionKeys.has(`reprobe:${entry.asset_id}`);
          const stateText =
            entry.probe_source || (category === 'probe_failed' ? 'failed' : 'pending');
          const failedJob =
            category === 'probe_failed' && entry.asset_id
              ? failedProbeJobs.get(entry.asset_id)
              : undefined;
          const failureDetail =
            category === 'probe_failed' ? resolveProbeFailureDetail(entry, failedJob) : null;
          const isExpanded = category === 'probe_failed' && expandedRowKey === rowKey;
          const toggleExpanded = () =>
            setExpandedRowKey((prev) => (prev === rowKey ? null : rowKey));

          return (
            <Fragment key={rowKey}>
              <tr>
                <td>
                  <div className="diag-title-cell">
                    <DiagnosticItemLink
                      itemId={entry.item_id}
                      title={entry.title}
                      onOpenMetadata={onOpenMetadata}
                    />
                    {entry.asset_id ? (
                      <span className="muted-mono">asset #{entry.asset_id}</span>
                    ) : null}
                  </div>
                </td>
                <td>
                  <span className="badge badge-acc">{entry.library_name}</span>
                </td>
                <td className="diag-path-cell">
                  <div className="mono diag-path-text">{entry.rel_path || '—'}</div>
                  {entry.file_size !== undefined && entry.file_size > 0 && (
                    <div className="muted-mono">{formatBytes(entry.file_size)}</div>
                  )}
                </td>
                <td>
                  <div className="diag-title-cell">
                    <div className="tag-row">
                      <span className={`badge ${probeStateBadgeClass(stateText)}`}>
                        {stateText}
                      </span>
                      {entry.status && entry.status !== 'active' && (
                        <span className="badge badge-neutral">{entry.status}</span>
                      )}
                      {entry.issues.map((issue) => (
                        <span key={issue} className="badge badge-err">
                          {formatIssueLabel(issue)}
                        </span>
                      ))}
                    </div>
                    {failureDetail && !isExpanded && (
                      <button
                        type="button"
                        className={failureDetail.hasJobError ? 'job-error-preview' : 'muted-mono'}
                        style={{
                          background: 'transparent',
                          border: 0,
                          padding: 0,
                          textAlign: 'left',
                          cursor: 'pointer',
                        }}
                        title={failureDetail.fullText}
                        aria-expanded={isExpanded}
                        onClick={toggleExpanded}
                      >
                        {failureDetail.preview}
                      </button>
                    )}
                  </div>
                </td>
                <td>
                  <div className="action-row">
                    <button
                      type="button"
                      className="btn btn-primary btn-sm"
                      disabled={!entry.asset_id || entry.asset_id <= 0 || reprobeBusy}
                      onClick={() => onReprobeAsset(entry)}
                    >
                      {reprobeBusy ? 'Queuing...' : 'Re-probe'}
                    </button>
                    {category === 'probe_failed' && (
                      <button
                        type="button"
                        className={
                          failureDetail?.hasJobError
                            ? 'btn btn-danger btn-sm'
                            : 'btn btn-ghost btn-sm'
                        }
                        aria-expanded={isExpanded}
                        onClick={toggleExpanded}
                      >
                        {isExpanded ? 'Hide Details' : 'Details'}
                      </button>
                    )}
                    {category === 'probe_failed' && (
                      <a
                        href="#/libraries"
                        className="btn btn-ghost btn-sm"
                        onClick={(e) => {
                          e.preventDefault();
                          onOpenLibraries();
                        }}
                      >
                        View Jobs
                      </a>
                    )}
                  </div>
                </td>
              </tr>

              {isExpanded && failureDetail && (
                <tr className="subpanel-row">
                  <td colSpan={5}>
                    <div
                      className="job-error-box"
                      role={failureDetail.hasJobError ? 'alert' : 'region'}
                      aria-label={`Probe error details for asset #${entry.asset_id ?? ''}`}
                    >
                      <div className="job-error-box-header">
                        <strong>
                          {failureDetail.hasJobError
                            ? `Probe Error — Asset #${entry.asset_id ?? '—'}`
                            : `Probe Diagnostics — Asset #${entry.asset_id ?? '—'}`}
                        </strong>
                        <span className="muted-mono">{failureDetail.headerMeta}</span>
                      </div>
                      <pre className="code-viewer code-viewer-sm">{failureDetail.fullText}</pre>
                    </div>
                  </td>
                </tr>
              )}
            </Fragment>
          );
        })}
      </tbody>
    </table>
  );
}
