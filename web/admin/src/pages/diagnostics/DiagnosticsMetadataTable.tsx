import { useEffect, useRef } from 'react';
import type { MediaDiagnosticEntry } from '../../api/adminClient';
import {
  buildMetadataSignalBadges,
  collectSelectableItemIds,
  formatKindLabel,
} from './diagnosticsHelpers';

export interface DiagnosticsMetadataTableProps {
  items: MediaDiagnosticEntry[];
  busyActionKeys: ReadonlySet<string>;
  selectedItemIds: ReadonlySet<number>;
  batchBusy: boolean;
  onToggleSelectItem: (itemId: number) => void;
  onToggleSelectPage: () => void;
  onOpenMetadata: (itemId: number) => void;
  onAutoScrape: (entry: MediaDiagnosticEntry) => void;
  onReimportSidecars: (entry: MediaDiagnosticEntry) => void;
}

export function DiagnosticsMetadataTable({
  items,
  busyActionKeys,
  selectedItemIds,
  batchBusy,
  onToggleSelectItem,
  onToggleSelectPage,
  onOpenMetadata,
  onAutoScrape,
  onReimportSidecars,
}: DiagnosticsMetadataTableProps) {
  const headerCheckboxRef = useRef<HTMLInputElement | null>(null);
  const selectableIds = collectSelectableItemIds(items);
  const selectedOnPageCount = selectableIds.filter((id) => selectedItemIds.has(id)).length;
  const allSelected = selectableIds.length > 0 && selectedOnPageCount === selectableIds.length;
  const someSelected = selectedOnPageCount > 0 && !allSelected;

  useEffect(() => {
    if (headerCheckboxRef.current) {
      headerCheckboxRef.current.indeterminate = someSelected;
    }
  }, [someSelected]);

  return (
    <table className="data-table table--cards-mobile diag-table">
      <thead>
        <tr>
          <th style={{ width: 36 }}>
            <input
              ref={headerCheckboxRef}
              type="checkbox"
              aria-label="全选当前页"
              title="全选当前页"
              checked={allSelected}
              disabled={selectableIds.length === 0 || batchBusy}
              onChange={onToggleSelectPage}
            />
          </th>
          <th>条目</th>
          <th>文件路径</th>
          <th>元数据状态</th>
          <th>操作</th>
        </tr>
      </thead>
      <tbody>
        {items.map((entry, idx) => {
          const rowKey = `meta-${entry.item_id ?? idx}-${entry.asset_id ?? idx}`;
          const itemId = entry.item_id;
          const canSelect = itemId !== undefined && itemId > 0;
          const isSelected = canSelect && selectedItemIds.has(itemId);
          const scrapeBusy = busyActionKeys.has(`rescrape:${entry.item_id}`);
          const sidecarBusy = busyActionKeys.has(`sidecar:${entry.item_id}`);
          const signalBadges = buildMetadataSignalBadges(entry);

          return (
            <tr key={rowKey} className={isSelected ? 'is-selected' : undefined}>
              <td className="diag-select-cell" data-label="选择">
                <input
                  type="checkbox"
                  aria-label={`选择 ${entry.title || `条目 #${entry.item_id ?? '?'}`}`}
                  checked={isSelected}
                  disabled={!canSelect || batchBusy}
                  onChange={() => {
                    if (canSelect) {
                      onToggleSelectItem(itemId);
                    }
                  }}
                />
              </td>
              <td data-label="条目">
                <div className="diag-title-cell">
                  <div className="diag-title-main">
                    <strong>{entry.title || `条目 #${entry.item_id ?? '?'}`}</strong>
                    {entry.release_year ? (
                      <span className="muted-mono"> ({entry.release_year})</span>
                    ) : null}
                  </div>
                  <div className="tag-row">
                    {entry.kind && (
                      <span className="badge badge-neutral">{formatKindLabel(entry.kind)}</span>
                    )}
                    <span className="badge badge-acc">{entry.library_name}</span>
                  </div>
                </div>
              </td>
              <td className="mono diag-path-cell" data-label="文件路径">
                <span className="diag-path-text">{entry.rel_path || '—'}</span>
              </td>
              <td data-label="元数据状态">
                <div className="tag-row">
                  {signalBadges.map((badge) => (
                    <span key={badge.key} className={`badge badge-${badge.tone}`}>
                      {badge.label}
                    </span>
                  ))}
                </div>
              </td>
              <td data-label="操作">
                <div className="action-row">
                  <button
                    type="button"
                    className="btn btn-primary btn-sm"
                    disabled={!entry.item_id || entry.item_id <= 0}
                    onClick={() => entry.item_id && onOpenMetadata(entry.item_id)}
                  >
                    手动识别
                  </button>
                  <button
                    type="button"
                    className="btn btn-ghost btn-sm"
                    disabled={!entry.item_id || entry.item_id <= 0 || scrapeBusy || batchBusy}
                    onClick={() => onAutoScrape(entry)}
                  >
                    {scrapeBusy ? '入队中…' : '自动刮削'}
                  </button>
                  <button
                    type="button"
                    className="btn btn-ghost btn-sm"
                    title="重新读取存储目录中的本地 .nfo 与封面附属文件"
                    disabled={
                      !entry.item_id || entry.item_id <= 0 || !entry.rel_path || sidecarBusy
                    }
                    onClick={() => onReimportSidecars(entry)}
                  >
                    {sidecarBusy ? '入队中…' : '读取本地文件'}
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
