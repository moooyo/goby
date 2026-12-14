import { Fragment } from 'react';
import { formatBitrate, formatParentalRatingLabel } from '../../api/adminClient';
import type { AdminUser, LibrarySummary, UserSession } from '../../api/adminClient';
import { formatTimestamp } from './usersHelpers';

export interface UsersTablePanelProps {
  users: AdminUser[];
  libraries: LibrarySummary[];
  currentUserId: number;
  loading: boolean;
  editingUserId: number | null;
  resetPasswordUserId: number | null;
  expandedSessionsUserId: number | null;
  sessionsByUser: Record<number, UserSession[]>;
  loadingSessionsUserId: number | null;
  revokingSessionId: number | null;
  togglingUserId: number | null;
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
  editingUserId,
  resetPasswordUserId,
  expandedSessionsUserId,
  sessionsByUser,
  loadingSessionsUserId,
  revokingSessionId,
  togglingUserId,
  onStartEditPolicy,
  onStartResetPassword,
  onToggleSessionsPanel,
  onRefreshUserSessions,
  onRequestRevokeUserSession,
  onEnableUser,
  onRequestDisableUser,
}: UsersTablePanelProps) {
  return (
    <div className="panel">
      <div className="panel-header">
        <div>
          <h2 className="panel-title">Managed Users ({users.length})</h2>
          <p className="panel-subtitle">
            Edit RBAC policies, inspect active sessions, reset passwords, or disable/re-enable
            accounts.
          </p>
        </div>
      </div>

      {loading && users.length === 0 ? (
        <div className="empty-state">Loading users...</div>
      ) : users.length === 0 ? (
        <div className="empty-state">No users returned.</div>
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
    </div>
  );
}
