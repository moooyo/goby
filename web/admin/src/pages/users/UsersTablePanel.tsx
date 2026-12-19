import type { LibrarySummary, User } from '../../api/adminClient';
import { AdminIcon } from '../../components/AdminIcons';
import {
  formatAccessScope,
  formatUserRoleLabel,
  getUserInitial,
  isUserSelectableForBatchDisable,
  USERS_PAGE_SIZE_OPTIONS,
} from './usersHelpers';
import type { UsersSegment } from './usersHelpers';

export interface UsersTablePanelProps {
  users: User[];
  libraries: LibrarySummary[];
  currentUserId: number;
  loading: boolean;
  searchInput: string;
  activeSegment: UsersSegment;
  pageSize: number;
  pageIndex: number;
  hasMore: boolean;
  hasFilters: boolean;
  editingUserId: number | null;
  selectedUserIds: number[];
  batchBusy: boolean;
  onSearchInputChange: (nextValue: string) => void;
  onSegmentChange: (segment: UsersSegment) => void;
  onPageSizeChange: (nextSize: number) => void;
  onClearFilters: () => void;
  onFirstPage: () => void;
  onPrevPage: () => void;
  onNextPage: () => void;
  onToggleSelectUser: (userId: number) => void;
  onToggleSelectAllVisible: (eligibleIds: number[], allSelected: boolean) => void;
  onClearSelection: () => void;
  onRequestBatchDisable: () => void;
  onOpenUserDetail: (user: User) => void;
}

const SEGMENTS: ReadonlyArray<{ id: UsersSegment; label: string }> = [
  { id: 'all', label: '全部' },
  { id: 'admin', label: '管理员' },
  { id: 'disabled', label: '已停用' },
];

export function UsersTablePanel({
  users,
  libraries,
  currentUserId,
  loading,
  searchInput,
  activeSegment,
  pageSize,
  pageIndex,
  hasMore,
  hasFilters,
  editingUserId,
  selectedUserIds,
  batchBusy,
  onSearchInputChange,
  onSegmentChange,
  onPageSizeChange,
  onClearFilters,
  onFirstPage,
  onPrevPage,
  onNextPage,
  onToggleSelectUser,
  onToggleSelectAllVisible,
  onClearSelection,
  onRequestBatchDisable,
  onOpenUserDetail,
}: UsersTablePanelProps) {
  const pageNumber = pageIndex + 1;
  const showPagination = pageIndex > 0 || hasMore || users.length > 0;
  const eligibleIds = users
    .filter((u) => isUserSelectableForBatchDisable(u, currentUserId))
    .map((u) => u.id);
  const selectedSet = new Set(selectedUserIds);
  const allEligibleSelected =
    eligibleIds.length > 0 && eligibleIds.every((id) => selectedSet.has(id));
  const someEligibleSelected =
    !allEligibleSelected && eligibleIds.some((id) => selectedSet.has(id));

  const countLabel =
    pageIndex === 0 && !hasMore
      ? `共 ${users.length} 位`
      : `第 ${pageNumber} 页 · 当前 ${users.length} 位${hasMore ? '+' : ''}`;

  return (
    <div className="panel users-panel">
      <div className="users-panel-head">
        <div className="users-panel-title-row">
          <h2 className="panel-title">账户列表</h2>
          <span className="muted-mono">{countLabel}</span>
        </div>
        {hasFilters && (
          <button
            type="button"
            className="btn btn-ghost btn-sm"
            onClick={onClearFilters}
            disabled={loading}
          >
            清除筛选
          </button>
        )}
      </div>

      <div className="users-toolbar">
        <div className="users-seg" role="group" aria-label="按账户分组筛选">
          {SEGMENTS.map((seg) => (
            <button
              key={seg.id}
              type="button"
              aria-pressed={activeSegment === seg.id}
              onClick={() => onSegmentChange(seg.id)}
            >
              {seg.label}
            </button>
          ))}
        </div>

        <label className="users-searchbox">
          <AdminIcon name="search" size={15} />
          <input
            id="users-search-input"
            type="search"
            placeholder="按用户名搜索…"
            aria-label="按用户名搜索"
            value={searchInput}
            onChange={(e) => onSearchInputChange(e.target.value)}
          />
        </label>

        <div className="users-page-size">
          <label htmlFor="users-limit-select" className="users-page-size-label">
            每页
          </label>
          <select
            id="users-limit-select"
            className="compact-select"
            aria-label="每页显示用户数"
            value={String(pageSize)}
            onChange={(e) => {
              const parsed = Number.parseInt(e.target.value, 10);
              if (Number.isFinite(parsed) && parsed > 0) {
                onPageSizeChange(parsed);
              }
            }}
          >
            {USERS_PAGE_SIZE_OPTIONS.map((size) => (
              <option key={size} value={String(size)}>
                {size} 条
              </option>
            ))}
          </select>
        </div>
      </div>

      {selectedUserIds.length > 0 && (
        <div className="users-batch-bar" role="region" aria-label="批量操作">
          <strong className="users-batch-count">已选 {selectedUserIds.length} 位用户</strong>
          <div className="action-row">
            <button
              type="button"
              className="btn btn-danger btn-sm"
              disabled={batchBusy}
              onClick={onRequestBatchDisable}
            >
              批量停用
            </button>
            <button
              type="button"
              className="btn btn-ghost btn-sm"
              disabled={batchBusy}
              onClick={onClearSelection}
            >
              取消选择
            </button>
          </div>
        </div>
      )}

      {loading && users.length === 0 ? (
        <div className="table-wrap" role="status" aria-busy="true" aria-label="正在加载用户列表">
          <table className="data-table users-table">
            <thead>
              <tr>
                <th className="users-col-check" />
                <th>用户</th>
                <th>角色</th>
                <th>访问范围</th>
                <th>状态</th>
                <th className="users-col-chevron" />
              </tr>
            </thead>
            <tbody>
              {[0, 1, 2, 3, 4].map((idx) => (
                <tr key={idx} className="skeleton-row">
                  <td>
                    <span className="skeleton-bar" style={{ width: '16px', display: 'block' }} />
                  </td>
                  <td>
                    <span className="skeleton-bar" style={{ width: '140px', display: 'block' }} />
                  </td>
                  <td>
                    <span className="skeleton-bar" style={{ width: '64px', display: 'block' }} />
                  </td>
                  <td>
                    <span className="skeleton-bar" style={{ width: '180px', display: 'block' }} />
                  </td>
                  <td>
                    <span className="skeleton-bar" style={{ width: '52px', display: 'block' }} />
                  </td>
                  <td>
                    <span className="skeleton-bar" style={{ width: '14px', display: 'block' }} />
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      ) : users.length === 0 ? (
        <div className="empty-state users-empty-state">
          <p>{hasFilters ? '没有符合当前筛选条件的用户。' : '暂无用户账户。'}</p>
          {hasFilters && (
            <button type="button" className="btn btn-ghost btn-sm" onClick={onClearFilters}>
              清除筛选
            </button>
          )}
        </div>
      ) : (
        <div className="table-wrap users-table-wrap">
          <table className="data-table table--cards-mobile users-table">
            <thead>
              <tr>
                <th className="users-col-check">
                  <input
                    type="checkbox"
                    aria-label="选择当前页可停用的全部用户"
                    checked={allEligibleSelected}
                    ref={(el) => {
                      if (el) {
                        el.indeterminate = someEligibleSelected;
                      }
                    }}
                    disabled={eligibleIds.length === 0 || batchBusy}
                    onChange={() => onToggleSelectAllVisible(eligibleIds, allEligibleSelected)}
                  />
                </th>
                <th>用户</th>
                <th>角色</th>
                <th>访问范围</th>
                <th>状态</th>
                <th className="users-col-chevron">
                  <span className="users-sr-only">详情</span>
                </th>
              </tr>
            </thead>
            <tbody>
              {users.map((user) => {
                const isSelf = user.id === currentUserId;
                const selectable = isUserSelectableForBatchDisable(user, currentUserId);
                const checked = selectedSet.has(user.id);
                const isEditing = editingUserId === user.id;
                const scope = formatAccessScope(user, libraries);

                return (
                  <tr
                    key={user.id}
                    className={`is-clickable${isEditing || checked ? ' is-selected' : ''}`}
                    tabIndex={0}
                    onClick={() => onOpenUserDetail(user)}
                    onKeyDown={(e) => {
                      if (e.key === 'Enter' || e.key === ' ') {
                        e.preventDefault();
                        onOpenUserDetail(user);
                      }
                    }}
                  >
                    <td
                      className="users-col-check"
                      data-label="选择"
                      onClick={(e) => e.stopPropagation()}
                    >
                      <input
                        type="checkbox"
                        aria-label={`选择用户 ${user.username}`}
                        checked={checked}
                        disabled={!selectable || batchBusy}
                        title={
                          isSelf
                            ? '不能停用当前登录的管理员账户'
                            : user.disabled
                              ? '该账户已停用'
                              : undefined
                        }
                        onChange={() => onToggleSelectUser(user.id)}
                      />
                    </td>

                    <td className="users-col-identity" data-label="用户">
                      <div className="users-identity">
                        <span
                          className={`users-avatar${user.role === 'admin' ? ' is-admin' : ''}`}
                          aria-hidden="true"
                        >
                          {getUserInitial(user.username)}
                        </span>
                        <span className="users-identity-name" translate="no">
                          {user.username}
                        </span>
                        {isSelf && <span className="badge badge-acc">当前账户</span>}
                      </div>
                    </td>

                    <td data-label="角色">
                      <span
                        className={`badge ${user.role === 'admin' ? 'badge-acc' : 'badge-neutral'}`}
                      >
                        {formatUserRoleLabel(user.role)}
                      </span>
                    </td>

                    <td data-label="访问范围">
                      <div className="users-scope">
                        <span className="users-scope-primary" title={scope.tooltip}>
                          {scope.primary}
                        </span>
                        <span className="users-scope-caps">{scope.capabilities}</span>
                      </div>
                    </td>

                    <td data-label="状态">
                      <span className={`badge ${user.disabled ? 'badge-neutral' : 'badge-ok'}`}>
                        {user.disabled ? '已停用' : '正常'}
                      </span>
                    </td>

                    <td className="users-col-chevron" data-label="操作">
                      <span className="users-row-chevron" aria-hidden="true">
                        <span className="users-row-chevron-mobile-label">管理</span>
                        <AdminIcon name="chevronRight" size={16} />
                      </span>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}

      {showPagination && (
        <div className="users-pagination" role="navigation" aria-label="用户分页">
          <span className="muted-mono">
            第 {pageNumber} 页 · 当前显示 {users.length} 位用户
            {hasMore ? ' · 还有更多' : ' · 已到末尾'}
          </span>
          <div className="action-row">
            {pageIndex > 1 && (
              <button
                type="button"
                className="btn btn-ghost btn-sm"
                disabled={loading}
                onClick={onFirstPage}
              >
                首页
              </button>
            )}
            <button
              type="button"
              className="btn btn-ghost btn-sm"
              disabled={pageIndex === 0 || loading}
              onClick={onPrevPage}
            >
              上一页
            </button>
            <button
              type="button"
              className="btn btn-ghost btn-sm"
              disabled={!hasMore || loading}
              onClick={onNextPage}
            >
              下一页
            </button>
          </div>
        </div>
      )}
    </div>
  );
}
