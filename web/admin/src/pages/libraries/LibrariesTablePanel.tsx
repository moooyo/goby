import type { LibraryKind, LibrarySummary } from '../../api/adminClient';
import { AdminIcon } from '../../components/AdminIcons';
import {
  formatJobState,
  formatJobTimestamp,
  formatLibraryKind,
  formatOrderingScheme,
  jobStateBadgeClass,
} from './librariesHelpers';
import type { JobStateFilter, LatestLibraryJob, LibraryJobStatus } from './librariesHelpers';

export interface LibrariesTablePanelProps {
  libraries: LibrarySummary[];
  initialLoading: boolean;
  forceScan: boolean;
  onForceScanChange: (next: boolean) => void;
  busyActionKeys: ReadonlySet<string>;
  deletingId: number | null;
  editingLibraryId: number | null;
  libraryJobStatuses: Record<number, LibraryJobStatus>;
  latestLibraryJobs: Record<number, LatestLibraryJob>;
  onInspectLibraryJobs: (stateFilter: JobStateFilter) => void;
  onScanLibrary: (library: LibrarySummary, force: boolean, explicitPrefix: string) => void;
  onOpenLibrary?: (library: LibrarySummary) => void;
  onStartEditLibrary: (library: LibrarySummary) => void;
  onRequestDeleteLibrary: (library: LibrarySummary) => void;
  onOpenCreateLibrary: () => void;
}

const LIBRARY_SKELETON_ROWS = [0, 1, 2];

function LibraryKindIcon({ kind }: { kind: LibraryKind }) {
  switch (kind) {
    case 'tv':
      return (
        <svg
          width="17"
          height="17"
          viewBox="0 0 24 24"
          fill="none"
          stroke="currentColor"
          strokeWidth={1.7}
          strokeLinecap="round"
          strokeLinejoin="round"
          aria-hidden="true"
        >
          <rect x="3" y="6" width="18" height="15" rx="2" />
          <path d="m8 2 4 4 4-4" />
        </svg>
      );
    case 'music':
      return (
        <svg
          width="17"
          height="17"
          viewBox="0 0 24 24"
          fill="none"
          stroke="currentColor"
          strokeWidth={1.7}
          strokeLinecap="round"
          strokeLinejoin="round"
          aria-hidden="true"
        >
          <path d="M8 18V5l12-2v13M8 8l12-2" />
          <ellipse cx="5" cy="18" rx="3" ry="3" />
          <ellipse cx="17" cy="16" rx="3" ry="3" />
        </svg>
      );
    case 'mixed':
      return (
        <svg
          width="17"
          height="17"
          viewBox="0 0 24 24"
          fill="none"
          stroke="currentColor"
          strokeWidth={1.7}
          strokeLinecap="round"
          strokeLinejoin="round"
          aria-hidden="true"
        >
          <path d="M3 7a2 2 0 0 1 2-2h5l2 2h7a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2Z" />
        </svg>
      );
    case 'movie':
    default:
      return (
        <svg
          width="17"
          height="17"
          viewBox="0 0 24 24"
          fill="none"
          stroke="currentColor"
          strokeWidth={1.7}
          strokeLinecap="round"
          strokeLinejoin="round"
          aria-hidden="true"
        >
          <rect x="3" y="3" width="18" height="18" rx="2" />
          <path d="M7 3v18M17 3v18M3 8h4M3 16h4M17 8h4M17 16h4" />
        </svg>
      );
  }
}

export function LibrariesTablePanel({
  libraries,
  initialLoading,
  forceScan,
  onForceScanChange,
  busyActionKeys,
  deletingId,
  editingLibraryId,
  libraryJobStatuses,
  latestLibraryJobs,
  onInspectLibraryJobs,
  onScanLibrary,
  onOpenLibrary,
  onStartEditLibrary,
  onRequestDeleteLibrary,
  onOpenCreateLibrary,
}: LibrariesTablePanelProps) {
  return (
    <div className="panel">
      <div className="panel-header">
        <div>
          <h2 className="panel-title">已配置媒体库（{libraries.length}）</h2>
          <p className="panel-subtitle">
            发起全量扫描、查看收录条目，或在编辑抽屉中调整设置与触发子路径扫描。
          </p>
        </div>
        <div className="page-actions">
          <label className="checkbox-row" htmlFor="libraries-force-scan">
            <input
              id="libraries-force-scan"
              type="checkbox"
              checked={forceScan}
              onChange={(e) => onForceScanChange(e.target.checked)}
            />
            <span>扫描时强制全量刷新</span>
          </label>
        </div>
      </div>

      {initialLoading && libraries.length === 0 ? (
        <div className="table-wrap" role="status" aria-busy="true" aria-label="正在加载媒体库列表">
          <table className="data-table table--cards-mobile lib-table">
            <thead>
              <tr>
                <th>媒体库</th>
                <th>媒体目录</th>
                <th>条目数</th>
                <th>最近状态</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              {LIBRARY_SKELETON_ROWS.map((idx) => (
                <tr key={idx} className="skeleton-row">
                  <td data-label="媒体库">
                    <span className="skeleton-bar" style={{ width: '150px' }} />
                  </td>
                  <td data-label="媒体目录">
                    <span className="skeleton-bar" style={{ width: '200px' }} />
                  </td>
                  <td data-label="条目数">
                    <span className="skeleton-bar" style={{ width: '48px' }} />
                  </td>
                  <td data-label="最近状态">
                    <span className="skeleton-bar" style={{ width: '88px' }} />
                  </td>
                  <td data-label="操作">
                    <span className="skeleton-bar" style={{ width: '210px' }} />
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      ) : libraries.length === 0 ? (
        <div className="empty-state lib-empty-state">
          <p>尚未配置任何媒体库。添加一个只读媒体目录即可开始扫描与收录。</p>
          <button type="button" className="btn btn-primary" onClick={onOpenCreateLibrary}>
            <AdminIcon name="plus" size={15} />
            <span>添加媒体库</span>
          </button>
        </div>
      ) : (
        <div className="table-wrap">
          <table className="data-table table--cards-mobile lib-table">
            <thead>
              <tr>
                <th>媒体库</th>
                <th>媒体目录</th>
                <th>条目数</th>
                <th>最近状态</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              {libraries.map((lib) => {
                const busy = busyActionKeys.has(`scan:${lib.id}`);
                const jobStatus = libraryJobStatuses[lib.id];
                const latestJob = latestLibraryJobs[lib.id];
                const activeCount = (jobStatus?.running ?? 0) + (jobStatus?.queued ?? 0);
                const orderingLabel =
                  lib.kind === 'tv' || lib.kind === 'mixed'
                    ? formatOrderingScheme(lib.default_ordering_scheme)
                    : '';

                return (
                  <tr
                    key={lib.id}
                    className={editingLibraryId === lib.id ? 'is-selected' : undefined}
                  >
                    <td data-label="媒体库" className="lib-cell-ident">
                      <div className="lib-ident">
                        <span className="lib-kind-tile" aria-hidden="true">
                          <LibraryKindIcon kind={lib.kind} />
                        </span>
                        <div className="lib-ident-copy">
                          <div className="lib-ident-title-row">
                            <strong className="lib-name" translate="no">
                              {lib.name}
                            </strong>
                            <span className="muted-mono">#{lib.id}</span>
                          </div>
                          <div className="lib-ident-meta">
                            <span className="badge badge-acc">{formatLibraryKind(lib.kind)}</span>
                            {orderingLabel && (
                              <span className="badge badge-neutral">{orderingLabel}</span>
                            )}
                            {lib.auto_poster_enabled && (
                              <span className="badge badge-neutral">自动封面</span>
                            )}
                            {lib.auto_preview_enabled && (
                              <span className="badge badge-neutral">悬停短片</span>
                            )}
                          </div>
                        </div>
                      </div>
                    </td>

                    <td data-label="媒体目录" className="lib-cell-path">
                      <span
                        className="mono lib-path-code"
                        translate="no"
                        title={lib.storage_uri}
                      >
                        {lib.storage_uri}
                      </span>
                    </td>

                    <td data-label="条目数" className="mono lib-cell-count">
                      {lib.item_count.toLocaleString('zh-CN')}
                    </td>

                    <td data-label="最近状态" className="lib-cell-status">
                      <div className="lib-status-stack">
                        {activeCount > 0 && (
                          <button
                            type="button"
                            className={`badge ${
                              jobStatus && jobStatus.running > 0 ? 'badge-acc' : 'badge-warn'
                            } badge-interactive`}
                            title="查看进行中的后台任务"
                            onClick={() => onInspectLibraryJobs('active')}
                          >
                            {jobStatus && jobStatus.running > 0
                              ? activeCount > 1
                                ? `进行中（${activeCount}）`
                                : '扫描中'
                              : activeCount > 1
                                ? `排队中（${activeCount}）`
                                : '排队中'}
                          </button>
                        )}
                        {jobStatus && jobStatus.failed > 0 && (
                          <button
                            type="button"
                            className="badge badge-err badge-interactive"
                            title="查看失败的后台任务"
                            onClick={() => onInspectLibraryJobs('failed')}
                          >
                            {jobStatus.failed} 个失败
                          </button>
                        )}
                        {activeCount === 0 && !(jobStatus && jobStatus.failed > 0) && (
                          latestJob ? (
                            <button
                              type="button"
                              className={`badge ${jobStateBadgeClass(latestJob.state)} badge-interactive`}
                              title={`查看任务 #${latestJob.id}`}
                              onClick={() =>
                                onInspectLibraryJobs(
                                  latestJob.state === 'failed'
                                    ? 'failed'
                                    : latestJob.state === 'done'
                                      ? 'done'
                                      : '',
                                )
                              }
                            >
                              {formatJobState(latestJob.state)} ·{' '}
                              {formatJobTimestamp(latestJob.updatedAt)}
                            </button>
                          ) : (
                            <span className="muted-mono">暂无记录</span>
                          )
                        )}
                      </div>
                    </td>

                    <td data-label="操作" className="lib-cell-actions">
                      <div className="action-row lib-row-actions">
                        <button
                          type="button"
                          className="btn btn-primary btn-sm"
                          title={`扫描媒体库「${lib.name}」`}
                          disabled={busy}
                          onClick={() => onScanLibrary(lib, forceScan, '')}
                        >
                          <AdminIcon name="scan" size={14} />
                          <span>{busy ? '扫描中…' : '扫描'}</span>
                        </button>
                        {onOpenLibrary ? (
                          <button
                            type="button"
                            className="btn btn-ghost btn-sm"
                            onClick={() => onOpenLibrary(lib)}
                          >
                            <AdminIcon name="externalLink" size={14} />
                            <span>浏览条目</span>
                          </button>
                        ) : (
                          <a className="btn btn-ghost btn-sm" href="#/metadata">
                            <AdminIcon name="externalLink" size={14} />
                            <span>浏览条目</span>
                          </a>
                        )}
                        <button
                          type="button"
                          className="btn btn-ghost btn-sm"
                          onClick={() => onStartEditLibrary(lib)}
                        >
                          <AdminIcon name="edit" size={14} />
                          <span>编辑</span>
                        </button>
                        <button
                          type="button"
                          className="btn btn-danger btn-sm"
                          disabled={deletingId === lib.id}
                          onClick={() => onRequestDeleteLibrary(lib)}
                        >
                          <AdminIcon name="trash" size={14} />
                          <span>删除</span>
                        </button>
                      </div>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}

      {libraries.length > 0 && (
        <p className="lib-panel-note">
          勾选「扫描时强制全量刷新」将重新校验所有已收录文件；如需仅扫描特定子目录，请点击对应媒体库的「编辑」并在抽屉中发起子路径扫描。
        </p>
      )}
    </div>
  );
}
