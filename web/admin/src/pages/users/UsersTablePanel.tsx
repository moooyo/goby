import { Fragment } from 'react';
import { formatBitrate } from '../../lib/format';
import { formatParentalRatingLabel } from '../../lib/presets';
import type {
  AdminUser,
  LibrarySummary,
  UserRole,
  UserSession,
  UserStatusFilter,
} from '../../api/adminClient';
import { formatTimestamp, USERS_PAGE_SIZE_OPTIONS } from './usersHelpers';

export interface UsersTablePanelProps {
  users: AdminUser[];
  libraries: LibrarySummary[];
  currentUserId: number;
  loading: boolean;
  searchInput: string;
  roleFilter: UserRole | '';
  statusFilter: UserStatusFilter | '';
  pageSize: number;
  pageIndex: number;
  hasMore: boolean;
  hasFilters: boolean;
  editingUserId: number | null;
  resetPasswordUserId: number | null;
  expandedSessionsUserId: number | null;
  sessionsByUser: Record<number, UserSession[]>;
  loadingSessionsUserId: number | null;
  revokingSessionId: number | null;
  togglingUserId: number | null;
  onSearchInputChange: (nextValue: string) => void;
  onRoleFilterChange: (nextValue: UserRole | '') => void;
  onStatusFilterChange: (nextValue: UserStatusFilter | '') => void;
  onPageSizeChange: (nextSize: number) => void;
  onClearFilters: () => void;
  onFirstPage: () => void;
  onPrevPage: () => void;
  onNextPage: () => void;
  onStartEditPolicy: (user: AdminUser) => void;
  onStartResetPassword: (user: AdminUser) => void;
  onToggleSessionsPanel: (userId: number) => void;
  onRefreshUserSessions: (userId: number) => void;
  onRequestRevokeUserSession: (userId: number, username: string, sessionId: number) => void;
  onEnableUser: (user: AdminUser) => void;
  onRequestDisableUser: (user: AdminUser) => void;
}

function renderUserLibrariesCell(user: AdminUser, libraries: LibrarySummary[]) {
  const allowed = user.allowed_libraries ?? [];
  if (allowed.length === 0) {
    return <span className="badge badge-ok">All</span>;
  }
  const resolvedNames = allowed.map((id) => {
    const lib = libraries.find((entry) => entry.id === id);
    return lib ? lib.name : `#${id}`;
  });
  const label = allowed.length === 1 ? resolvedNames[0] : `${allowed.length} libraries`;
  return (
    <span className="badge badge-acc" title={resolvedNames.join(', ')}>
      {label}
    </span>
  );
}

export function UsersTablePanel({
  users,
  libraries,
  currentUserId,
  loading,
  searchInput,
  roleFilter,
  statusFilter,
  pageSize,
  pageIndex,
  hasMore,
  hasFilters,
  editingUserId,
  resetPasswordUserId,
  expandedSessionsUserId,
  sessionsByUser,
  loadingSessionsUserId,
  revokingSessionId,
  togglingUserId,
  onSearchInputChange,
  onRoleFilterChange,
  onStatusFilterChange,
  onPageSizeChange,
  onClearFilters,
  onFirstPage,
  onPrevPage,
  onNextPage,
  onStartEditPolicy,
  onStartResetPassword,
  onToggleSessionsPanel,
  onRefreshUserSessions,
  onRequestRevokeUserSession,
  onEnableUser,
  onRequestDisableUser,
}: UsersTablePanelProps) {
  const pageNumber = pageIndex + 1;
  const showPagination = pageIndex > 0 || hasMore || users.length > 0;
  const titleSuffix =
    pageIndex === 0 && !hasMore
      ? `(${users.length})`
      : `(Page ${pageNumber} · ${users.length} shown${hasMore ? '+' : ''})`;

  return (
    <div className="panel">
      <div className="panel-header">
        <div>
          <h2 className="panel-title">Managed Users {titleSuffix}</h2>
          <p className="panel-subtitle">
            Server-paginated RBAC directory. Filter by username prefix, role, or account status.
          </p>
        </div>
        {hasFilters && (
          <button
            type="button"
            className="btn btn-ghost btn-sm"
            onClick={onClearFilters}
            disabled={loading}
          >
            Clear Filters
          </button>
        )}
      </div>

      <div className="diag-filters-bar">
        <div className="field diag-filter-search">
          <label htmlFor="users-search-input">Search Username</label>
          <input
            id="users-search-input"
            type="search"
            className="search-input diag-search-box"
            placeholder="Filter by username prefix..."
            value={searchInput}
            onChange={(e) => onSearchInputChange(e.target.value)}
          />
        </div>

        <div className="field diag-filter-field">
          <label htmlFor="users-role-filter">Role</label>
          <select
            id="users-role-filter"
            value={roleFilter}
            onChange={(e) => onRoleFilterChange(e.target.value as UserRole | '')}
          >
            <option value="">All Roles</option>
            <option value="admin">Admin</option>
            <option value="user">User</option>
          </select>
        </div>

        <div className="field diag-filter-field">
          <label htmlFor="users-status-filter">Status</label>
          <select
            id="users-status-filter"
            value={statusFilter}
            onChange={(e) => onStatusFilterChange(e.target.value as UserStatusFilter | '')}
          >
            <option value="">All Statuses</option>
            <option value="active">Active</option>
            <option value="disabled">Disabled</option>
          </select>
        </div>

        <div className="field diag-filter-field">
          <label htmlFor="users-limit-select">Page Size</label>
          <select
            id="users-limit-select"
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
                {size} per page
              </option>
            ))}
          </select>
        </div>
      </div>

      {loading && users.length === 0 ? (
        <div className="table-wrap" role="status" aria-busy="true" aria-label="Loading users">
          <table className="data-table">
            <thead>
              <tr>
                <th>ID</th>
                <th>Username</th>
                <th>Role</th>
                <th>Status</th>
                <th>Max Bitrate</th>
                <th>Max Sessions</th>
                <th>Capabilities</th>
                <th>Libraries</th>
                <th>Parental / Tags</th>
                <th>Policy Ver</th>
                <th>Actions</th>
              </tr>
            </thead>
            <tbody>
              {[0, 1, 2, 3].map((idx) => (
                <tr key={idx} className="skeleton-row">
                  <td>
                    <span className="skeleton-bar" style={{ width: '28px' }} />
                  </td>
                  <td>
                    <span className="skeleton-bar" style={{ width: '110px' }} />
                  </td>
                  <td>
                    <span className="skeleton-bar" style={{ width: '54px' }} />
                  </td>
                  <td>
                    <span className="skeleton-bar" style={{ width: '54px' }} />
                  </td>
                  <td>
                    <span className="skeleton-bar" style={{ width: '68px' }} />
                  </td>
                  <td>
                    <span className="skeleton-bar" style={{ width: '64px' }} />
                  </td>
                  <td>
                    <span className="skeleton-bar" style={{ width: '128px' }} />
                  </td>
                  <td>
                    <span className="skeleton-bar" style={{ width: '68px' }} />
                  </td>
                  <td>
                    <span className="skeleton-bar" style={{ width: '76px' }} />
                  </td>
                  <td>
                    <span className="skeleton-bar" style={{ width: '32px' }} />
                  </td>
                  <td>
                    <span className="skeleton-bar" style={{ width: '210px' }} />
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      ) : users.length === 0 ? (
        <div className="empty-state">
          {hasFilters ? 'No users match the current search or filter.' : 'No users returned.'}
        </div>
      ) : (
        <div className="table-wrap">
          <table className="data-table">
            <thead>
              <tr>
                <th>ID</th>
                <th>Username</th>
                <th>Role</th>
                <th>Status</th>
                <th>Max Bitrate</th>
                <th>Max Sessions</th>
                <th>Capabilities</th>
                <th>Libraries</th>
                <th>Parental / Tags</th>
                <th>Policy Ver</th>
                <th>Actions</th>
              </tr>
            </thead>
            <tbody>
              {users.map((user) => {
                const sessionsExpanded = expandedSessionsUserId === user.id;
                const userSessions = sessionsByUser[user.id] ?? [];
                const sessionsLoading = loadingSessionsUserId === user.id;
                const statusBusy = togglingUserId === user.id;

                return (
                  <Fragment key={user.id}>
                    <tr
                      className={
                        editingUserId === user.id || resetPasswordUserId === user.id
                          ? 'is-selected'
                          : undefined
                      }
                    >
                      <td className="mono">{user.id}</td>
                      <td>
                        <strong>{user.username}</strong>
                        {user.id === currentUserId && <span className="badge badge-acc">you</span>}
                      </td>
                      <td>
                        <span
                          className={`badge ${user.role === 'admin' ? 'badge-acc' : 'badge-neutral'}`}
                        >
                          {user.role}
                        </span>
                      </td>
                      <td>
                        <span className={`badge ${user.disabled ? 'badge-err' : 'badge-ok'}`}>
                          {user.disabled ? 'disabled' : 'active'}
                        </span>
                      </td>
                      <td className="mono">{formatBitrate(user.max_bitrate_bps)}</td>
                      <td className="mono">
                        {user.max_active_sessions > 0 ? user.max_active_sessions : 'Unlimited'}
                      </td>
                      <td>
                        <div className="tag-row">
                          <span
                            className={`badge ${user.allow_transcode ? 'badge-ok' : 'badge-neutral'}`}
                          >
                            {user.allow_transcode ? 'transcode' : 'no-transcode'}
                          </span>
                          <span
                            className={`badge ${user.allow_download ? 'badge-ok' : 'badge-neutral'}`}
                          >
                            {user.allow_download ? 'download' : 'no-download'}
                          </span>
                        </div>
                      </td>
                      <td>{renderUserLibrariesCell(user, libraries)}</td>
                      <td className="mono">
                        {formatParentalRatingLabel(user.max_parental_rating)}
                        {user.blocked_tags && user.blocked_tags.length > 0
                          ? ` · -${user.blocked_tags.length} tags`
                          : ''}
                      </td>
                      <td className="mono">v{user.policy_version}</td>
                      <td>
                        <div className="action-row">
                          <button
                            type="button"
                            className="btn btn-ghost btn-sm"
                            onClick={() => onStartEditPolicy(user)}
                          >
                            Edit Policy
                          </button>
                          <button
                            type="button"
                            className="btn btn-ghost btn-sm"
                            aria-expanded={sessionsExpanded}
                            onClick={() => onToggleSessionsPanel(user.id)}
                          >
                            {sessionsExpanded ? 'Hide Sessions' : 'Sessions'}
                          </button>
                          <button
                            type="button"
                            className="btn btn-ghost btn-sm"
                            onClick={() => onStartResetPassword(user)}
                          >
                            Reset Password
                          </button>
                          {user.disabled ? (
                            <button
                              type="button"
                              className="btn btn-primary btn-sm"
                              disabled={statusBusy}
                              onClick={() => onEnableUser(user)}
                            >
                              {statusBusy ? 'Enabling...' : 'Re-enable'}
                            </button>
                          ) : (
                            <button
                              type="button"
                              className="btn btn-danger btn-sm"
                              disabled={statusBusy || user.id === currentUserId}
                              onClick={() => onRequestDisableUser(user)}
                            >
                              {statusBusy ? 'Disabling...' : 'Disable'}
                            </button>
                          )}
                        </div>
                      </td>
                    </tr>

                    {sessionsExpanded && (
                      <tr className="subpanel-row">
                        <td colSpan={11}>
                          <div className="subpanel">
                            <div className="panel-header">
                              <div>
                                <h3 className="subpanel-title">
                                  Active Sessions: {user.username} ({userSessions.length})
                                </h3>
                                <p className="panel-subtitle">
                                  <code>GET /admin/v1/users/{user.id}/sessions</code>
                                </p>
                              </div>
                              <button
                                type="button"
                                className="btn btn-ghost btn-sm"
                                disabled={sessionsLoading}
                                onClick={() => onRefreshUserSessions(user.id)}
                              >
                                {sessionsLoading ? 'Refreshing...' : 'Refresh Sessions'}
                              </button>
                            </div>

                            {sessionsLoading && userSessions.length === 0 ? (
                              <div className="empty-state">Loading active sessions...</div>
                            ) : userSessions.length === 0 ? (
                              <div className="empty-state">No active sessions for this user.</div>
                            ) : (
                              <div className="table-wrap">
                                <table className="data-table">
                                  <thead>
                                    <tr>
                                      <th>Session ID</th>
                                      <th>Client</th>
                                      <th>Device ID</th>
                                      <th>Protocol</th>
                                      <th>Last Seen</th>
                                      <th>Expires</th>
                                      <th>Actions</th>
                                    </tr>
                                  </thead>
                                  <tbody>
                                    {userSessions.map((sess) => {
                                      const revoking = revokingSessionId === sess.id;
                                      return (
                                        <tr key={sess.id}>
                                          <td className="mono">{sess.id}</td>
                                          <td>{sess.client_name || '—'}</td>
                                          <td className="mono">{sess.device_id || '—'}</td>
                                          <td>
                                            <span className="badge badge-acc">
                                              {sess.protocol || 'native'}
                                            </span>
                                          </td>
                                          <td className="mono">
                                            {formatTimestamp(sess.last_seen_at)}
                                          </td>
                                          <td className="mono">
                                            {formatTimestamp(sess.expires_at)}
                                          </td>
                                          <td>
                                            <button
                                              type="button"
                                              className="btn btn-danger btn-sm"
                                              disabled={revoking}
                                              onClick={() =>
                                                onRequestRevokeUserSession(
                                                  user.id,
                                                  user.username,
                                                  sess.id,
                                                )
                                              }
                                            >
                                              {revoking ? 'Revoking...' : 'Revoke'}
                                            </button>
                                          </td>
                                        </tr>
                                      );
                                    })}
                                  </tbody>
                                </table>
                              </div>
                            )}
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

      {showPagination && (
        <div className="diag-pagination" role="navigation" aria-label="Users pagination">
          <span className="muted-mono">
            Page {pageNumber} · Showing {users.length} user(s)
            {hasMore ? ' · More available' : ' · End of results'}
          </span>
          <div className="action-row">
            {pageIndex > 1 && (
              <button
                type="button"
                className="btn btn-ghost btn-sm"
                disabled={loading}
                onClick={onFirstPage}
              >
                First
              </button>
            )}
            <button
              type="button"
              className="btn btn-ghost btn-sm"
              disabled={pageIndex === 0 || loading}
              onClick={onPrevPage}
            >
              Previous
            </button>
            <button
              type="button"
              className="btn btn-ghost btn-sm"
              disabled={!hasMore || loading}
              onClick={onNextPage}
            >
              Next
            </button>
          </div>
        </div>
      )}
    </div>
  );
}
