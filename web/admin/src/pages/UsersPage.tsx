import { useCallback, useEffect, useState } from 'react';
import type { FormEvent } from 'react';
import { AdminApiError, formatBitrate } from '../api/adminClient';
import type {
  AdminClient,
  AdminUser,
  CreateUserRequest,
  UpdateUserPolicyRequest,
  UserRole,
} from '../api/adminClient';

export interface UsersPageProps {
  client: AdminClient;
  currentUserId: number;
  onUnauthorized: () => void;
}

interface PolicyDraft {
  role: UserRole;
  maxBitrateBps: string;
  maxActiveSessions: string;
  allowTranscode: boolean;
  allowDownload: boolean;
  maxParentalRating: string;
  clearMaxParental: boolean;
  blockedTags: string;
  allowedLibraries: string;
}

function userToPolicyDraft(user: AdminUser): PolicyDraft {
  return {
    role: user.role,
    maxBitrateBps: String(user.max_bitrate_bps ?? 0),
    maxActiveSessions: String(user.max_active_sessions ?? 0),
    allowTranscode: user.allow_transcode,
    allowDownload: user.allow_download,
    maxParentalRating:
      user.max_parental_rating !== undefined && user.max_parental_rating !== null
        ? String(user.max_parental_rating)
        : '',
    clearMaxParental: false,
    blockedTags: (user.blocked_tags ?? []).join(', '),
    allowedLibraries: (user.allowed_libraries ?? []).join(', '),
  };
}

function parseCsvStrings(raw: string): string[] {
  return raw
    .split(',')
    .map((part) => part.trim())
    .filter((part) => part.length > 0);
}

function parseCsvIds(raw: string): number[] | null {
  const parts = parseCsvStrings(raw);
  const ids: number[] = [];
  for (const part of parts) {
    const parsed = Number.parseInt(part, 10);
    if (!Number.isSafeInteger(parsed) || parsed <= 0) {
      return null;
    }
    ids.push(parsed);
  }
  return ids;
}

export function UsersPage({ client, currentUserId, onUnauthorized }: UsersPageProps) {
  const [users, setUsers] = useState<AdminUser[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);

  // Create user form state
  const [newUsername, setNewUsername] = useState('');
  const [newPassword, setNewPassword] = useState('');
  const [newRole, setNewRole] = useState<UserRole>('user');
  const [newMaxBitrateBps, setNewMaxBitrateBps] = useState('0');
  const [newMaxActiveSessions, setNewMaxActiveSessions] = useState('0');
  const [newAllowTranscode, setNewAllowTranscode] = useState(true);
  const [newAllowDownload, setNewAllowDownload] = useState(false);
  const [newMaxParentalRating, setNewMaxParentalRating] = useState('');
  const [newBlockedTags, setNewBlockedTags] = useState('');
  const [newAllowedLibraries, setNewAllowedLibraries] = useState('');
  const [creating, setCreating] = useState(false);

  // Selected user policy editor
  const [editingUser, setEditingUser] = useState<AdminUser | null>(null);
  const [policyDraft, setPolicyDraft] = useState<PolicyDraft | null>(null);
  const [savingPolicy, setSavingPolicy] = useState(false);

  // Revoke session form
  const [sessionIdInput, setSessionIdInput] = useState('');
  const [revokingSession, setRevokingSession] = useState(false);

  const loadUsers = useCallback(async () => {
    setLoading(true);
    setError(null);
    try {
      const res = await client.listUsers();
      setUsers(res.users);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      setError(err instanceof Error ? err.message : 'Failed to load users.');
    } finally {
      setLoading(false);
    }
  }, [client, onUnauthorized]);

  useEffect(() => {
    void loadUsers();
  }, [loadUsers]);

  async function handleCreateUser(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    setError(null);
    setNotice(null);

    const maxBitrate = Number.parseInt(newMaxBitrateBps.trim() || '0', 10);
    const maxSessions = Number.parseInt(newMaxActiveSessions.trim() || '0', 10);
    if (!Number.isFinite(maxBitrate) || maxBitrate < 0) {
      setError('Max bitrate (bps) must be a non-negative integer.');
      return;
    }
    if (!Number.isFinite(maxSessions) || maxSessions < 0) {
      setError('Max active sessions must be a non-negative integer.');
      return;
    }
    const allowedLibs = parseCsvIds(newAllowedLibraries);
    if (allowedLibs === null) {
      setError('Allowed libraries must be a comma-separated list of positive integer IDs.');
      return;
    }

    const req: CreateUserRequest = {
      username: newUsername.trim(),
      password: newPassword,
      role: newRole,
      max_bitrate_bps: maxBitrate,
      max_active_sessions: maxSessions,
      allow_transcode: newAllowTranscode,
      allow_download: newAllowDownload,
      blocked_tags: parseCsvStrings(newBlockedTags),
      allowed_libraries: allowedLibs,
    };

    if (newMaxParentalRating.trim() !== '') {
      const parsedRating = Number.parseInt(newMaxParentalRating.trim(), 10);
      if (!Number.isFinite(parsedRating) || parsedRating < 0) {
        setError('Max parental rating must be a non-negative integer.');
        return;
      }
      req.max_parental_rating = parsedRating;
    }

    setCreating(true);
    try {
      const created = await client.createUser(req);
      setUsers((prev) => [...prev, created]);
      setNewUsername('');
      setNewPassword('');
      setNewBlockedTags('');
      setNewMaxParentalRating('');
      setNewAllowedLibraries('');
      setNotice(`Created user "${created.username}" (ID #${created.id}).`);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      setError(err instanceof Error ? err.message : 'Failed to create user.');
    } finally {
      setCreating(false);
    }
  }

  function startEditPolicy(user: AdminUser) {
    setEditingUser(user);
    setPolicyDraft(userToPolicyDraft(user));
    setError(null);
    setNotice(null);
  }

  async function handleSavePolicy(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!editingUser || !policyDraft) {
      return;
    }
    setError(null);
    setNotice(null);

    const maxBitrate = Number.parseInt(policyDraft.maxBitrateBps.trim() || '0', 10);
    const maxSessions = Number.parseInt(policyDraft.maxActiveSessions.trim() || '0', 10);
    if (!Number.isFinite(maxBitrate) || maxBitrate < 0) {
      setError('Max bitrate (bps) must be a non-negative integer.');
      return;
    }
    if (!Number.isFinite(maxSessions) || maxSessions < 0) {
      setError('Max active sessions must be a non-negative integer.');
      return;
    }
    const allowedLibs = parseCsvIds(policyDraft.allowedLibraries);
    if (allowedLibs === null) {
      setError('Allowed libraries must be a comma-separated list of positive integer IDs.');
      return;
    }

    const req: UpdateUserPolicyRequest = {
      role: policyDraft.role,
      max_bitrate_bps: maxBitrate,
      max_active_sessions: maxSessions,
      allow_transcode: policyDraft.allowTranscode,
      allow_download: policyDraft.allowDownload,
      blocked_tags: parseCsvStrings(policyDraft.blockedTags),
      allowed_libraries: allowedLibs,
    };

    if (policyDraft.clearMaxParental) {
      req.clear_max_parental = true;
    } else if (policyDraft.maxParentalRating.trim() !== '') {
      const parsedRating = Number.parseInt(policyDraft.maxParentalRating.trim(), 10);
      if (!Number.isFinite(parsedRating) || parsedRating < 0) {
        setError('Max parental rating must be a non-negative integer.');
        return;
      }
      req.max_parental_rating = parsedRating;
    }

    setSavingPolicy(true);
    try {
      const updated = await client.updateUserPolicy(editingUser.id, req);
      setUsers((prev) => prev.map((u) => (u.id === updated.id ? updated : u)));
      setEditingUser(updated);
      setPolicyDraft(userToPolicyDraft(updated));
      setNotice(
        `Updated RBAC policy for "${updated.username}" (policy_version=${updated.policy_version}).`,
      );
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      setError(err instanceof Error ? err.message : 'Failed to update user policy.');
    } finally {
      setSavingPolicy(false);
    }
  }

  async function handleDisableUser(user: AdminUser) {
    setError(null);
    setNotice(null);
    try {
      await client.disableUser(user.id);
      setUsers((prev) =>
        prev.map((u) => (u.id === user.id ? { ...u, disabled: true } : u)),
      );
      setNotice(
        `Disabled user "${user.username}" (#${user.id}) and broadcast cross-node revocation.`,
      );
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      setError(err instanceof Error ? err.message : 'Failed to disable user.');
    }
  }

  async function handleRevokeSession(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const sessionId = Number.parseInt(sessionIdInput.trim(), 10);
    if (!Number.isSafeInteger(sessionId) || sessionId <= 0) {
      setError('Enter a valid positive integer session ID.');
      return;
    }
    setRevokingSession(true);
    setError(null);
    setNotice(null);
    try {
      await client.revokeSession(sessionId);
      setSessionIdInput('');
      setNotice(`Revoked session #${sessionId} and broadcast ticket invalidation.`);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      setError(err instanceof Error ? err.message : 'Failed to revoke session.');
    } finally {
      setRevokingSession(false);
    }
  }

  return (
    <section className="page">
      <header className="page-header">
        <div>
          <h1 className="page-title">Users, RBAC Policies & Sessions</h1>
          <p className="page-subtitle">
            Manage normalized RBAC user policies, account status, and immediate cross-node session revocations.
          </p>
        </div>
        <div className="page-actions">
          <button
            type="button"
            className="btn btn-ghost"
            onClick={() => void loadUsers()}
            disabled={loading}
          >
            {loading ? 'Refreshing...' : 'Refresh'}
          </button>
        </div>
      </header>

      {error && <div className="alert alert-err" role="alert">{error}</div>}
      {notice && <div className="alert alert-ok" role="status">{notice}</div>}

      <div className="panel">
        <div className="panel-header">
          <div>
            <h2 className="panel-title">Managed Users ({users.length})</h2>
            <p className="panel-subtitle">
              Select a user to edit normalized RBAC policy fields or disable their account.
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
                  <th>Parental / Tags</th>
                  <th>Policy Ver</th>
                  <th>Actions</th>
                </tr>
              </thead>
              <tbody>
                {users.map((user) => (
                  <tr
                    key={user.id}
                    className={editingUser?.id === user.id ? 'is-selected' : undefined}
                  >
                    <td className="mono">{user.id}</td>
                    <td>
                      <strong>{user.username}</strong>
                      {user.id === currentUserId && <span className="badge badge-acc">you</span>}
                    </td>
                    <td>
                      <span className={`badge ${user.role === 'admin' ? 'badge-acc' : 'badge-neutral'}`}>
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
                        <span className={`badge ${user.allow_transcode ? 'badge-ok' : 'badge-neutral'}`}>
                          {user.allow_transcode ? 'transcode' : 'no-transcode'}
                        </span>
                        <span className={`badge ${user.allow_download ? 'badge-ok' : 'badge-neutral'}`}>
                          {user.allow_download ? 'download' : 'no-download'}
                        </span>
                      </div>
                    </td>
                    <td className="mono">
                      {user.max_parental_rating !== undefined && user.max_parental_rating !== null
                        ? `<= ${user.max_parental_rating}`
                        : 'Any'}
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
                          onClick={() => startEditPolicy(user)}
                        >
                          Edit Policy
                        </button>
                        <button
                          type="button"
                          className="btn btn-danger btn-sm"
                          disabled={user.disabled || user.id === currentUserId}
                          onClick={() => void handleDisableUser(user)}
                        >
                          Disable
                        </button>
                      </div>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </div>

      {editingUser && policyDraft && (
        <div className="panel panel-highlight">
          <div className="panel-header">
            <div>
              <h2 className="panel-title">
                Edit RBAC Policy: {editingUser.username} (#{editingUser.id})
              </h2>
              <p className="panel-subtitle">
                Calls <code>PATCH /admin/v1/users/{editingUser.id}/policy</code> and increments <code>policy_version</code>.
              </p>
            </div>
            <button
              type="button"
              className="btn btn-ghost btn-sm"
              onClick={() => {
                setEditingUser(null);
                setPolicyDraft(null);
              }}
            >
              Close
            </button>
          </div>

          <form className="form-grid" onSubmit={handleSavePolicy}>
            <div className="field">
              <label htmlFor="edit-role">Role</label>
              <select
                id="edit-role"
                value={policyDraft.role}
                onChange={(e) =>
                  setPolicyDraft({ ...policyDraft, role: e.target.value as UserRole })
                }
              >
                <option value="user">user</option>
                <option value="admin">admin</option>
              </select>
            </div>

            <div className="field">
              <label htmlFor="edit-max-bitrate">Max Bitrate (bps, 0 = unlimited)</label>
              <input
                id="edit-max-bitrate"
                type="number"
                min={0}
                step={100000}
                value={policyDraft.maxBitrateBps}
                onChange={(e) =>
                  setPolicyDraft({ ...policyDraft, maxBitrateBps: e.target.value })
                }
              />
            </div>

            <div className="field">
              <label htmlFor="edit-max-sessions">Max Active Sessions (0 = unlimited)</label>
              <input
                id="edit-max-sessions"
                type="number"
                min={0}
                step={1}
                value={policyDraft.maxActiveSessions}
                onChange={(e) =>
                  setPolicyDraft({ ...policyDraft, maxActiveSessions: e.target.value })
                }
              />
            </div>

            <div className="field">
              <label htmlFor="edit-parental">Max Parental Rating (optional integer)</label>
              <input
                id="edit-parental"
                type="number"
                min={0}
                step={1}
                disabled={policyDraft.clearMaxParental}
                value={policyDraft.maxParentalRating}
                onChange={(e) =>
                  setPolicyDraft({ ...policyDraft, maxParentalRating: e.target.value })
                }
              />
            </div>

            <div className="field field-wide">
              <label htmlFor="edit-blocked-tags">Blocked Tags (comma-separated)</label>
              <input
                id="edit-blocked-tags"
                type="text"
                placeholder="gore, spoiler, adult"
                value={policyDraft.blockedTags}
                onChange={(e) =>
                  setPolicyDraft({ ...policyDraft, blockedTags: e.target.value })
                }
              />
            </div>

            <div className="field field-wide">
              <label htmlFor="edit-allowed-libs">Allowed Library IDs (comma-separated)</label>
              <input
                id="edit-allowed-libs"
                type="text"
                placeholder="1, 2, 3"
                value={policyDraft.allowedLibraries}
                onChange={(e) =>
                  setPolicyDraft({ ...policyDraft, allowedLibraries: e.target.value })
                }
              />
            </div>

            <div className="checkbox-group field-wide">
              <label className="checkbox-row" htmlFor="edit-allow-transcode">
                <input
                  id="edit-allow-transcode"
                  type="checkbox"
                  checked={policyDraft.allowTranscode}
                  onChange={(e) =>
                    setPolicyDraft({ ...policyDraft, allowTranscode: e.target.checked })
                  }
                />
                <span>Allow transcode</span>
              </label>

              <label className="checkbox-row" htmlFor="edit-allow-download">
                <input
                  id="edit-allow-download"
                  type="checkbox"
                  checked={policyDraft.allowDownload}
                  onChange={(e) =>
                    setPolicyDraft({ ...policyDraft, allowDownload: e.target.checked })
                  }
                />
                <span>Allow direct download</span>
              </label>

              <label className="checkbox-row" htmlFor="edit-clear-parental">
                <input
                  id="edit-clear-parental"
                  type="checkbox"
                  checked={policyDraft.clearMaxParental}
                  onChange={(e) =>
                    setPolicyDraft({ ...policyDraft, clearMaxParental: e.target.checked })
                  }
                />
                <span>Clear max parental rating limit</span>
              </label>
            </div>

            <div className="form-actions field-wide">
              <button type="submit" className="btn btn-primary" disabled={savingPolicy}>
                {savingPolicy ? 'Saving Policy...' : 'Save Policy'}
              </button>
            </div>
          </form>
        </div>
      )}

      <div className="split-grid">
        <div className="panel">
          <div className="panel-header">
            <div>
              <h2 className="panel-title">Create Managed User</h2>
              <p className="panel-subtitle">
                <code>POST /admin/v1/users</code>
              </p>
            </div>
          </div>

          <form className="form-grid" onSubmit={handleCreateUser}>
            <div className="field">
              <label htmlFor="create-username">Username</label>
              <input
                id="create-username"
                type="text"
                value={newUsername}
                onChange={(e) => setNewUsername(e.target.value)}
                required
              />
            </div>

            <div className="field">
              <label htmlFor="create-password">Password</label>
              <input
                id="create-password"
                type="password"
                value={newPassword}
                onChange={(e) => setNewPassword(e.target.value)}
                required
              />
            </div>

            <div className="field">
              <label htmlFor="create-role">Role</label>
              <select
                id="create-role"
                value={newRole}
                onChange={(e) => setNewRole(e.target.value as UserRole)}
              >
                <option value="user">user</option>
                <option value="admin">admin</option>
              </select>
            </div>

            <div className="field">
              <label htmlFor="create-bitrate">Max Bitrate (bps)</label>
              <input
                id="create-bitrate"
                type="number"
                min={0}
                step={100000}
                value={newMaxBitrateBps}
                onChange={(e) => setNewMaxBitrateBps(e.target.value)}
              />
            </div>

            <div className="field">
              <label htmlFor="create-sessions">Max Active Sessions</label>
              <input
                id="create-sessions"
                type="number"
                min={0}
                step={1}
                value={newMaxActiveSessions}
                onChange={(e) => setNewMaxActiveSessions(e.target.value)}
              />
            </div>

            <div className="field">
              <label htmlFor="create-parental">Max Parental Rating</label>
              <input
                id="create-parental"
                type="number"
                min={0}
                step={1}
                placeholder="Unrestricted"
                value={newMaxParentalRating}
                onChange={(e) => setNewMaxParentalRating(e.target.value)}
              />
            </div>

            <div className="field field-wide">
              <label htmlFor="create-tags">Blocked Tags (comma-separated)</label>
              <input
                id="create-tags"
                type="text"
                value={newBlockedTags}
                onChange={(e) => setNewBlockedTags(e.target.value)}
              />
            </div>

            <div className="field field-wide">
              <label htmlFor="create-libs">Allowed Library IDs (comma-separated)</label>
              <input
                id="create-libs"
                type="text"
                value={newAllowedLibraries}
                onChange={(e) => setNewAllowedLibraries(e.target.value)}
              />
            </div>

            <div className="checkbox-group field-wide">
              <label className="checkbox-row" htmlFor="create-transcode">
                <input
                  id="create-transcode"
                  type="checkbox"
                  checked={newAllowTranscode}
                  onChange={(e) => setNewAllowTranscode(e.target.checked)}
                />
                <span>Allow transcode</span>
              </label>

              <label className="checkbox-row" htmlFor="create-download">
                <input
                  id="create-download"
                  type="checkbox"
                  checked={newAllowDownload}
                  onChange={(e) => setNewAllowDownload(e.target.checked)}
                />
                <span>Allow download</span>
              </label>
            </div>

            <div className="form-actions field-wide">
              <button type="submit" className="btn btn-primary" disabled={creating}>
                {creating ? 'Creating...' : 'Create User'}
              </button>
            </div>
          </form>
        </div>

        <div className="panel">
          <div className="panel-header">
            <div>
              <h2 className="panel-title">Revoke Auth Session</h2>
              <p className="panel-subtitle">
                <code>DELETE /admin/v1/sessions/&#123;id&#125;</code> broadcasts instant revocation to all nodes.
              </p>
            </div>
          </div>

          <form className="form-stack" onSubmit={handleRevokeSession}>
            <div className="field">
              <label htmlFor="revoke-session-id">Session ID</label>
              <input
                id="revoke-session-id"
                type="number"
                min={1}
                step={1}
                placeholder="e.g. 42"
                value={sessionIdInput}
                onChange={(e) => setSessionIdInput(e.target.value)}
                required
              />
            </div>
            <button type="submit" className="btn btn-danger" disabled={revokingSession}>
              {revokingSession ? 'Revoking...' : 'Revoke Session'}
            </button>
          </form>
        </div>
      </div>
    </section>
  );
}
