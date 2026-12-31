import { Fragment, useMemo, useState } from 'react';
import type { JobSummary } from '../../api/adminClient';
import { AdminIcon } from '../../components/AdminIcons';
import {
  collectAvailableJobKinds,
  formatJobKind,
  formatJobState,
  formatJobTimestamp,
  JOB_STATE_PILLS,
  jobStateBadgeClass,
  summarizeJobPayload,
} from './librariesHelpers';
import type { JobStateCounts, JobStateFilter } from './librariesHelpers';

export interface BackgroundJobsPanelProps {
  jobs: JobSummary[];
  allJobs: JobSummary[];
  stateCounts: JobStateCounts;
  initialLoading: boolean;
  refreshBusy: boolean;
  jobsError: string | null;
  jobsLastUpdated: string | null;
  jobsAutoPoll: boolean;
  onJobsAutoPollChange: (next: boolean) => void;
  jobStateFilter: JobStateFilter;
  onJobStateFilterChange: (next: JobStateFilter) => void;
  jobKindFilter: string;
  onJobKindFilterChange: (next: string) => void;
  onClearFilters: () => void;
  onRefreshJobs: () => void;
}

const JOB_SKELETON_ROWS = [0, 1, 2, 3];

export function BackgroundJobsPanel({
  jobs,
  allJobs,
  stateCounts,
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
  onClearFilters,
  onRefreshJobs,
}: BackgroundJobsPanelProps) {
  const [expandedErrorJobId, setExpandedErrorJobId] = useState<number | null>(null);

  const availableJobKinds = useMemo(
    () => collectAvailableJobKinds(allJobs.length > 0 ? allJobs : jobs),
    [allJobs, jobs],
  );
  const hasFilters = jobStateFilter !== '' || jobKindFilter !== '';

  function countForPill(value: JobStateFilter): number {
    switch (value) {
      case 'active':
        return stateCounts.active;
      case 'done':
        return stateCounts.done;
      case 'failed':
        return stateCounts.failed;
      case 'cancelled':
        return stateCounts.cancelled;
      default:
        return stateCounts.all;
    }
  }

  return (
    <div className="panel">
      <div className="panel-header">
        <div>
          <h2 className="panel-title">后台任务（{jobs.length}）</h2>
          <p className="panel-subtitle">
            查看媒体库扫描、探针与元数据刮削任务队列
            {jobsLastUpdated ? ` · 更新于 ${jobsLastUpdated}` : ''}
          </p>
        </div>
        <div className="page-actions">
          <label className="inline-select-label" htmlFor="jobs-kind-filter">
            <span>任务类型</span>
            <select
              id="jobs-kind-filter"
              className="compact-select"
              value={jobKindFilter}
              onChange={(e) => onJobKindFilterChange(e.target.value)}
            >
              <option value="">全部类型</option>
              {availableJobKinds.map((kind) => (
                <option key={kind} value={kind}>
                  {formatJobKind(kind)}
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
            <span>自动刷新（5 秒）</span>
          </label>
          <button
            type="button"
            className="btn btn-ghost btn-sm"
            onClick={onRefreshJobs}
            disabled={refreshBusy}
            aria-busy={refreshBusy}
          >
            <AdminIcon
              name="refresh"
              size={14}
              className={refreshBusy ? 'icon-spin' : undefined}
            />
            <span>刷新任务</span>
          </button>
        </div>
      </div>

      <div className="action-row" role="group" aria-label="按状态筛选后台任务">
        {JOB_STATE_PILLS.map((pill) => {
          const active = jobStateFilter === pill.value;
          const count = countForPill(pill.value);
          return (
            <button
              key={pill.value || 'all'}
              type="button"
              className={`btn btn-sm ${active ? 'btn-primary' : 'btn-ghost'}`}
              aria-pressed={active}
              onClick={() => onJobStateFilterChange(pill.value)}
            >
              {pill.label}（{count}）
            </button>
          );
        })}
        {hasFilters && (
          <button
            type="button"
            className="btn btn-ghost btn-sm"
            onClick={onClearFilters}
          >
            清除筛选
          </button>
        )}
      </div>

      {jobsError && (
        <div className="alert alert-warn" role="alert">
          {jobsError}
        </div>
      )}

      {initialLoading && jobs.length === 0 ? (
        <div
          className="table-wrap"
          role="status"
          aria-busy="true"
          aria-label="正在加载后台任务"
        >
          <table className="data-table table--cards-mobile jobs-table">
            <thead>
              <tr>
                <th>任务编号</th>
                <th>类型</th>
                <th>目标与参数</th>
                <th>状态</th>
                <th>重试</th>
                <th>更新时间</th>
                <th>诊断信息</th>
              </tr>
            </thead>
            <tbody>
              {JOB_SKELETON_ROWS.map((idx) => (
                <tr key={idx} className="skeleton-row">
                  <td data-label="任务编号">
                    <span className="skeleton-bar" style={{ width: '44px' }} />
                  </td>
                  <td data-label="类型">
                    <span className="skeleton-bar" style={{ width: '96px' }} />
                  </td>
                  <td data-label="目标与参数">
                    <span className="skeleton-bar" style={{ width: '170px' }} />
                  </td>
                  <td data-label="状态">
                    <span className="skeleton-bar" style={{ width: '64px' }} />
                  </td>
                  <td data-label="重试">
                    <span className="skeleton-bar" style={{ width: '36px' }} />
                  </td>
                  <td data-label="更新时间">
                    <span className="skeleton-bar" style={{ width: '74px' }} />
                  </td>
                  <td data-label="诊断信息">
                    <span className="skeleton-bar" style={{ width: '110px' }} />
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      ) : jobs.length === 0 ? (
        <div className="empty-state">
          {hasFilters
            ? '没有符合当前筛选条件的后台任务。'
            : '近期没有后台任务记录。'}
        </div>
      ) : (
        <div className="table-wrap">
          <table className="data-table table--cards-mobile jobs-table">
            <thead>
              <tr>
                <th>任务编号</th>
                <th>类型</th>
                <th>目标与参数</th>
                <th>状态</th>
                <th>重试</th>
                <th>更新时间</th>
                <th>诊断信息</th>
              </tr>
            </thead>
            <tbody>
              {jobs.map((job) => {
                const payloadParts = summarizeJobPayload(job.payload);
                const hasError = Boolean(job.last_error && job.last_error.trim().length > 0);
                const errorExpanded = expandedErrorJobId === job.id;

                return (
                  <Fragment key={job.id}>
                    <tr>
                      <td data-label="任务编号" className="mono">
                        #{job.id}
                      </td>
                      <td data-label="类型">
                        <span className="jobs-kind-label">{formatJobKind(job.kind)}</span>
                      </td>
                      <td data-label="目标与参数" className="jobs-cell-context">
                        <div className="jobs-context-body">
                          <div className="mono jobs-resource-key" translate="no">
                            {job.resource_key}
                          </div>
                          {payloadParts.length > 0 && (
                            <div className="tag-row jobs-payload-tags">
                              {payloadParts.map((part) => (
                                <span key={part} className="badge badge-neutral">
                                  {part}
                                </span>
                              ))}
                            </div>
                          )}
                        </div>
                      </td>
                      <td data-label="状态">
                        <span className={`badge ${jobStateBadgeClass(job.state)}`}>
                          {formatJobState(job.state)}
                        </span>
                      </td>
                      <td data-label="重试" className="mono">
                        {job.attempts}/{job.max_attempts}
                      </td>
                      <td data-label="更新时间" className="mono">
                        {formatJobTimestamp(job.updated_at)}
                      </td>
                      <td data-label="诊断信息" className="jobs-cell-diag">
                        <div className="jobs-diag-body">
                          {hasError ? (
                            <>
                              <button
                                type="button"
                                className="btn btn-danger btn-sm"
                                aria-expanded={errorExpanded}
                                onClick={() =>
                                  setExpandedErrorJobId((prev) => (prev === job.id ? null : job.id))
                                }
                              >
                                {errorExpanded ? '收起错误' : '查看错误'}
                              </button>
                              {!errorExpanded && (
                                <div className="job-error-preview" title={job.last_error}>
                                  {job.last_error && job.last_error.length > 72
                                    ? `${job.last_error.slice(0, 72)}…`
                                    : job.last_error}
                                </div>
                              )}
                            </>
                          ) : (
                            <span className="muted-mono">—</span>
                          )}
                        </div>
                      </td>
                    </tr>

                    {hasError && errorExpanded && (
                      <tr className="subpanel-row jobs-error-row">
                        <td colSpan={7}>
                          <div className="job-error-box" role="alert">
                            <div className="job-error-box-header">
                              <strong>错误详情 · 任务 #{job.id}</strong>
                              <span className="muted-mono">
                                第 {job.attempts}/{job.max_attempts} 次尝试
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
