import { parentDirPrefix } from '../../api/adminClient';
import type { MediaDiagnosticEntry } from '../../api/adminClient';
import { DiagnosticItemLink } from './DiagnosticItemLink';
import { formatLastSeen, rescanActionKey } from './diagnosticsHelpers';

export interface DiagnosticsMissingFilesTableProps {
  items: MediaDiagnosticEntry[];
  busyActionKeys: ReadonlySet<string>;
  onOpenMetadata: (itemId: number) => void;
  onRequestRescan: (entry: MediaDiagnosticEntry) => void;
}

export function DiagnosticsMissingFilesTable({
  items,
  busyActionKeys,
  onOpenMetadata,
  onRequestRescan,
}: DiagnosticsMissingFilesTableProps) {
  return (
    <table className="data-table">
      <thead>
        <tr>
          <th>Item</th>
          <th>Library</th>
          <th>Missing Path</th>
          <th>Last Seen</th>
          <th>Actions</th>
        </tr>
      </thead>
      <tbody>
        {items.map((entry, idx) => {
          const rowKey = `missing-${entry.asset_id ?? idx}-${entry.rel_path ?? idx}`;
          const rescanBusy = busyActionKeys.has(rescanActionKey(entry));
          const isRootLevel = parentDirPrefix(entry.rel_path ?? '') === '';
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
              <td className="mono diag-path-cell">{entry.rel_path || '—'}</td>
              <td className="muted-mono">{formatLastSeen(entry.updated_at)}</td>
              <td>
                <div className="action-row">
                  <button
                    type="button"
                    className="btn btn-primary btn-sm"
                    disabled={rescanBusy}
                    onClick={() => onRequestRescan(entry)}
                  >
                    {rescanBusy
                      ? 'Scanning...'
                      : isRootLevel
                        ? 'Rescan Library'
                        : 'Rescan Folder'}
                  </button>
                  {entry.item_id && entry.item_id > 0 ? (
                    <button
                      type="button"
                      className="btn btn-ghost btn-sm"
                      onClick={() => onOpenMetadata(entry.item_id!)}
                    >
                      Metadata
                    </button>
                  ) : null}
                </div>
              </td>
            </tr>
          );
        })}
      </tbody>
    </table>
  );
}
