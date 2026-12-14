import type { MediaDiagnosticEntry } from '../../api/adminClient';
import { formatIssueLabel } from './diagnosticsHelpers';

export interface DiagnosticsMetadataTableProps {
  items: MediaDiagnosticEntry[];
  busyActionKeys: ReadonlySet<string>;
  onOpenMetadata: (itemId: number) => void;
  onAutoScrape: (entry: MediaDiagnosticEntry) => void;
  onReimportSidecars: (entry: MediaDiagnosticEntry) => void;
}

export function DiagnosticsMetadataTable({
  items,
  busyActionKeys,
  onOpenMetadata,
  onAutoScrape,
  onReimportSidecars,
}: DiagnosticsMetadataTableProps) {
  return (
    <table className="data-table">
      <thead>
        <tr>
          <th>Title</th>
          <th>Path</th>
          <th>Metadata Signals</th>
          <th>Actions</th>
        </tr>
      </thead>
      <tbody>
        {items.map((entry, idx) => {
          const rowKey = `meta-${entry.item_id ?? idx}-${entry.asset_id ?? idx}`;
          const scrapeBusy = busyActionKeys.has(`rescrape:${entry.item_id}`);
          const sidecarBusy = busyActionKeys.has(`sidecar:${entry.item_id}`);
          return (
            <tr key={rowKey}>
              <td>
                <div className="diag-title-cell">
                  <div className="diag-title-main">
                    <strong>{entry.title || `Item #${entry.item_id ?? '?'}`}</strong>
                    {entry.release_year ? (
                      <span className="muted-mono"> ({entry.release_year})</span>
                    ) : null}
                  </div>
                  <div className="tag-row">
                    {entry.kind && <span className="badge badge-neutral">{entry.kind}</span>}
                    <span className="badge badge-acc">{entry.library_name}</span>
                  </div>
                </div>
              </td>
              <td className="mono diag-path-cell">{entry.rel_path || '—'}</td>
              <td>
                <div className="tag-row">
                  <span
                    className={`badge ${
                      entry.external_id_count > 0 ? 'badge-ok' : 'badge-warn'
                    }`}
                  >
                    {entry.external_id_count} ext ID{entry.external_id_count === 1 ? '' : 's'}
                  </span>
                  <span className={`badge ${entry.has_poster ? 'badge-ok' : 'badge-warn'}`}>
                    {entry.has_poster ? 'Poster' : 'No poster'}
                  </span>
                  <span
                    className={`badge ${entry.has_overview ? 'badge-ok' : 'badge-neutral'}`}
                  >
                    {entry.has_overview ? 'Overview' : 'No overview'}
                  </span>
                  {entry.issues.map((issue) => (
                    <span key={issue} className="badge badge-err">
                      {formatIssueLabel(issue)}
                    </span>
                  ))}
                </div>
              </td>
              <td>
                <div className="action-row">
                  <button
                    type="button"
                    className="btn btn-primary btn-sm"
                    disabled={!entry.item_id || entry.item_id <= 0}
                    onClick={() => entry.item_id && onOpenMetadata(entry.item_id)}
                  >
                    Identify
                  </button>
                  <button
                    type="button"
                    className="btn btn-ghost btn-sm"
                    disabled={!entry.item_id || entry.item_id <= 0 || scrapeBusy}
                    onClick={() => onAutoScrape(entry)}
                  >
                    {scrapeBusy ? 'Queuing...' : 'Auto-Scrape'}
                  </button>
                  <button
                    type="button"
                    className="btn btn-ghost btn-sm"
                    title="Re-read local .nfo / .goby.json / artwork sidecars from media storage"
                    disabled={!entry.item_id || entry.item_id <= 0 || !entry.rel_path || sidecarBusy}
                    onClick={() => onReimportSidecars(entry)}
                  >
                    {sidecarBusy ? 'Queuing...' : 'Read Sidecars'}
                  </button>
                </div>
              </td>
            </tr>
          );
        })}
      </tbody>
    </table>
  );
}
