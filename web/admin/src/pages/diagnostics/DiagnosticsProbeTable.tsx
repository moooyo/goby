import { Fragment, useEffect, useState } from 'react';
import { formatBytes } from '../../lib/format';
import type { MediaDiagnosticEntry } from '../../api/adminClient';
import { DiagnosticItemLink } from './DiagnosticItemLink';
import {
  formatAssetStatusLabel,
  formatIssueLabel,
  formatProbeStateLabel,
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

  const probeColLabel = category === 'probe_failed' ? '探测状态与错误' : '探测状态';

  return (
    <table className="data-table table--cards-mobile diag-table">
      <thead>
        <tr>
          <th>条目</th>
          <th>媒体库</th>
          <th>文件路径</th>
          <th>{probeColLabel}</th>
          <th>操作</th>
        </tr>
      </thead>
      <tbody>
        {items.map((entry, idx) => {
          const rowKey = `probe-${entry.asset_id ?? idx}-${entry.item_id ?? idx}`;
          const reprobeBusy = busyActionKeys.has(`reprobe:${entry.asset_id}`);
          const rawState =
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

          // Avoid repeating the primary probe_failed / probe_pending badge inside entry.issues.
          const extraIssues = (entry.issues ?? []).filter((issue) => {
            const norm = issue.trim().toLowerCase();
            return norm !== 'probe_failed' && norm !== 'probe_pending';
          });

          return (
            <Fragment key={rowKey}>
              <tr>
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
                <td className="diag-path-cell" data-label="文件路径">
                  <div className="diag-path-wrap">
                    <div className="mono diag-path-text">{entry.rel_path || '—'}</div>
                    {entry.file_size !== undefined && entry.file_size > 0 && (
                      <div className="muted-mono">{formatBytes(entry.file_size)}</div>
                    )}
                  </div>
                </td>
                <td data-label={probeColLabel}>
                  <div className="diag-title-cell">
                    <div className="tag-row">
                      <span className={`badge ${probeStateBadgeClass(rawState)}`} title={rawState}>
                        {formatProbeStateLabel(rawState)}
                      </span>
                      {entry.status && entry.status !== 'active' && (
                        <span className="badge badge-neutral">
                          {formatAssetStatusLabel(entry.status)}
                        </span>
                      )}
                      {extraIssues.map((issue) => (
                        <span key={issue} className="badge badge-err">
                          {formatIssueLabel(issue)}
                        </span>
                      ))}
                    </div>
                    {failureDetail && !isExpanded && (
                      <button
                        type="button"
                        className={`diag-error-preview-btn ${
                          failureDetail.hasJobError ? 'job-error-preview' : 'muted-mono'
                        }`}
                        title={failureDetail.fullText}
                        aria-expanded={isExpanded}
                        onClick={toggleExpanded}
                      >
                        {failureDetail.preview}
                      </button>
                    )}
                  </div>
                </td>
                <td data-label="操作">
                  <div className="action-row">
                    <button
                      type="button"
                      className="btn btn-primary btn-sm"
                      disabled={!entry.asset_id || entry.asset_id <= 0 || reprobeBusy}
                      onClick={() => onReprobeAsset(entry)}
                    >
                      {reprobeBusy ? '入队中…' : '重新探测'}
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
                        {isExpanded ? '收起详情' : '查看详情'}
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
                        查看任务
                      </a>
                    )}
                  </div>
                </td>
              </tr>

              {isExpanded && failureDetail && (
                <tr className="subpanel-row diag-subpanel-row">
                  <td colSpan={5} className="diag-subpanel-cell">
                    <div
                      className="job-error-box"
                      role={failureDetail.hasJobError ? 'alert' : 'region'}
                      aria-label={`资源 #${entry.asset_id ?? ''} 探测错误详情`}
                    >
                      <div className="job-error-box-header">
                        <strong>
                          {failureDetail.hasJobError
                            ? `探针错误日志 — 资源 #${entry.asset_id ?? '—'}`
                            : `探测诊断信息 — 资源 #${entry.asset_id ?? '—'}`}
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
