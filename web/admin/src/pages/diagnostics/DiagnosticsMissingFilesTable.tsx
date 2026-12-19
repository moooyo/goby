import { parentDirPrefix } from '../../lib/presets';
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
    <table className="data-table table--cards-mobile diag-table">
      <thead>
        <tr>
          <th>条目</th>
          <th>媒体库</th>
          <th>缺失路径</th>
          <th>最后发现</th>
          <th>操作</th>
        </tr>
      </thead>
      <tbody>
        {items.map((entry, idx) => {
          const rowKey = `missing-${entry.asset_id ?? idx}-${entry.rel_path ?? idx}`;
          const rescanBusy = busyActionKeys.has(rescanActionKey(entry));
          const isRootLevel = parentDirPrefix(entry.rel_path ?? '') === '';
          return (
            <tr key={rowKey}>
              <td data-label="条目">
                <div className="diag-title-cell">
                  <DiagnosticItemLink
                    itemId={entry.item_id}
                    title={entry.title}
                    onOpenMetadata={onOpenMetadata}
                  />
                  {entry.asset_id ? (
                    <span className="muted-mono">资源 #{entry.asset_id}</span>
                  ) : null}
                </div>
              </td>
              <td data-label="媒体库">
                <span className="badge badge-acc">{entry.library_name}</span>
              </td>
              <td className="mono diag-path-cell" data-label="缺失路径">
                <span className="diag-path-text">{entry.rel_path || '—'}</span>
              </td>
              <td className="muted-mono" data-label="最后发现">
                {formatLastSeen(entry.updated_at)}
              </td>
              <td data-label="操作">
                <div className="action-row">
                  <button
                    type="button"
                    className="btn btn-primary btn-sm"
                    disabled={rescanBusy}
                    onClick={() => onRequestRescan(entry)}
                  >
                    {rescanBusy ? '扫描中…' : isRootLevel ? '重扫媒体库' : '重扫目录'}
                  </button>
                  {entry.item_id && entry.item_id > 0 ? (
                    <button
                      type="button"
                      className="btn btn-ghost btn-sm"
                      onClick={() => onOpenMetadata(entry.item_id!)}
                    >
                      查看元数据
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
