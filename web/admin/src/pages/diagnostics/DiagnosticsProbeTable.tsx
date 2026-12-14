import { formatBytes } from '../../api/adminClient';
import type { MediaDiagnosticEntry } from '../../api/adminClient';
import { DiagnosticItemLink } from './DiagnosticItemLink';
import { formatIssueLabel, probeStateBadgeClass } from './diagnosticsHelpers';

export interface DiagnosticsProbeTableProps {
  category: 'probe_failed' | 'probe_pending';
  items: MediaDiagnosticEntry[];
  busyActionKeys: ReadonlySet<string>;
  onOpenMetadata: (itemId: number) => void;
  onReprobeAsset: (entry: MediaDiagnosticEntry) => void;
  onOpenLibraries: () => void;
}

export function DiagnosticsProbeTable({
  category,
  items,
  busyActionKeys,
  onOpenMetadata,
  onReprobeAsset,
  onOpenLibraries,
}: DiagnosticsProbeTableProps) {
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
          return (
            <tr key={rowKey}>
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
                    <span className={`badge ${probeStateBadgeClass(stateText)}`}>{stateText}</span>
                    {entry.status && entry.status !== 'active' && (
                      <span className="badge badge-neutral">{entry.status}</span>
                    )}
                    {entry.issues.map((issue) => (
                      <span key={issue} className="badge badge-err">
                        {formatIssueLabel(issue)}
                      </span>
                    ))}
                  </div>
                  {category === 'probe_failed' && (
                    <span className="muted-mono">
                      {entry.issues.length > 0
                        ? 'Check Background Jobs in Libraries for full probe stderr.'
                        : 'Probe failed — inspect Background Jobs in Libraries for error logs.'}
                    </span>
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
          );
        })}
      </tbody>
    </table>
  );
}
