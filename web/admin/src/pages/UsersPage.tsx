import { useCallback, useEffect, useState } from 'react';
import type { FormEvent } from 'react';
import { AdminApiError } from '../api/adminClient';
import type {
  AdminClient,
  AdminUser,
  LibrarySummary,
  UpdateUserPolicyRequest,
  UserSession,
} from '../api/adminClient';
import { useToast } from '../components/ToastStack';
import { buildUserPolicyUpdateRequest } from '../lib/adminHelpers';
import { UserConfirmDialog } from './users/UserConfirmDialog';
import { UserCreatePanel } from './users/UserCreatePanel';
import { UserEditPolicyPanel } from './users/UserEditPolicyPanel';
import { UserManualRevokePanel } from './users/UserManualRevokePanel';
import { UserResetPasswordPanel } from './users/UserResetPasswordPanel';
import { UsersTablePanel } from './users/UsersTablePanel';
import { userToPolicyDraft } from './users/usersHelpers';
import type { PendingUserConfirm, PolicyDraft } from './users/usersHelpers';

export interface UsersPageProps {
  client: AdminClient;
  currentUserId: number;
  onUnauthorized: () => void;
}

export function UsersPage({ client, currentUserId, onUnauthorized }: UsersPageProps) {
  const { pushToast } = useToast();
  const [users, setUsers] = useState<AdminUser[]>([]);
  const [libraries, setLibraries] = useState<LibrarySummary[]>([]);
  const [librariesError, setLibrariesError] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);

  // Selected user policy editor
  const [editingUser, setEditingUser] = useState<AdminUser | null>(null);
  const [policyDraft, setPolicyDraft] = useState<PolicyDraft | null>(null);
  const [savingPolicy, setSavingPolicy] = useState(false);
  const [editPanelFocusNonce, setEditPanelFocusNonce] = useState(0);

  // Reset password inline panel
  const [resetPasswordUser, setResetPasswordUser] = useState<AdminUser | null>(null);
  const [resettingPassword, setResettingPassword] = useState(false);
  const [resetPanelFocusNonce, setResetPanelFocusNonce] = useState(0);

  // Per-user active sessions expandable panel
  const [expandedSessionsUserId, setExpandedSessionsUserId] = useState<number | null>(null);
  const [sessionsByUser, setSessionsByUser] = useState<Record<number, UserSession[]>>({});
  const [loadingSessionsUserId, setLoadingSessionsUserId] = useState<number | null>(null);
  const [revokingSessionId, setRevokingSessionId] = useState<number | null>(null);

  // Status toggle & manual revoke busy indicators
  const [togglingUserId, setTogglingUserId] = useState<number | null>(null);
  const [revokingSession, setRevokingSession] = useState(false);
  const [manualRevokeResetNonce, setManualRevokeResetNonce] = useState(0);

  // Unified destructive confirmation dialog
  const [pendingConfirm, setPendingConfirm] = useState<PendingUserConfirm | null>(null);

  const reportError = useCallback(
    (msg: string | null, toast = false) => {
      setError(msg);
      if (msg && toast) {
        pushToast('err', msg);
      }
    },
    [pushToast],
  );

  const reportNotice = useCallback(
    (msg: string | null, toast = false) => {
      setNotice(msg);
      if (msg && toast) {
        pushToast('ok', msg);
      }
    },
    [pushToast],
  );

  const loadData = useCallback(async () => {
    setLoading(true);
    setError(null);
    setLibrariesError(null);
    try {
      const [usersSettled, libsSettled] = await Promise.allSettled([
        client.listUsers(),
        client.listLibraries(),
      ]);

      if (
        (usersSettled.status === 'rejected' &&
          usersSettled.reason instanceof AdminApiError &&
          usersSettled.reason.status === 401) ||
        (libsSettled.status === 'rejected' &&
          libsSettled.reason instanceof AdminApiError &&
          libsSettled.reason.status === 401)
      ) {
        onUnauthorized();
        return;
      }

      if (usersSettled.status === 'fulfilled') {
        setUsers(usersSettled.value.users);
      } else {
        setError(
          usersSettled.reason instanceof Error
            ? usersSettled.reason.message
            : 'Failed to load users.',
        );
      }

      if (libsSettled.status === 'fulfilled') {
        setLibraries(libsSettled.value.libraries);
        setLibrariesError(null);
      } else {
        setLibrariesError(
          libsSettled.reason instanceof Error
            ? libsSettled.reason.message
            : 'Failed to load libraries.',
        );
      }
    } finally {
      setLoading(false);
    }
  }, [client, onUnauthorized]);

  useEffect(() => {
    void loadData();
  }, [loadData]);

  const loadUserSessions = useCallback(
    async (userId: number) => {
      setLoadingSessionsUserId(userId);
      setError(null);
      try {
        const res = await client.listUserSessions(userId);
        setSessionsByUser((prev) => ({ ...prev, [userId]: res.sessions ?? [] }));
      } catch (err: unknown) {
        if (err instanceof AdminApiError && err.status === 401) {
          onUnauthorized();
          return;
        }
        const msg = err instanceof Error ? err.message : 'Failed to load user sessions.';
        reportError(msg, true);
      } finally {
        setLoadingSessionsUserId(null);
      }
    },
    [client, onUnauthorized, reportError],
  );

  function toggleSessionsPanel(userId: number) {
    if (expandedSessionsUserId === userId) {
      setExpandedSessionsUserId(null);
      return;
    }
    setExpandedSessionsUserId(userId);
    void loadUserSessions(userId);
  }

  async function executeRevokeUserSession(userId: number, sessionId: number) {
    setRevokingSessionId(sessionId);
    setError(null);
    setNotice(null);
    try {
      await client.revokeSession(sessionId);
      setSessionsByUser((prev) => ({
        ...prev,
        [userId]: (prev[userId] ?? []).filter((s) => s.id !== sessionId),
      }));
      setPendingConfirm(null);
      reportNotice(`Revoked session #${sessionId} and broadcast ticket invalidation.`, true);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to revoke session.';
      reportError(msg, true);
      setPendingConfirm(null);
    } finally {
      setRevokingSessionId(null);
    }
  }

  function startEditPolicy(user: AdminUser) {
    setEditingUser(user);
    setPolicyDraft(userToPolicyDraft(user));
    setResetPasswordUser(null);
    setError(null);
    setNotice(null);
    setEditPanelFocusNonce((n) => n + 1);
  }

  function startResetPassword(user: AdminUser) {
    setResetPasswordUser(user);
    setEditingUser(null);
    setPolicyDraft(null);
    setError(null);
    setNotice(null);
    setResetPanelFocusNonce((n) => n + 1);
  }

  async function executeResetPassword(targetUser: AdminUser, password: string) {
    setResettingPassword(true);
    setError(null);
    setNotice(null);
    try {
      await client.resetUserPassword(targetUser.id, password);
      setSessionsByUser((prev) =>
        targetUser.id in prev ? { ...prev, [targetUser.id]: [] } : prev,
      );
      setPendingConfirm(null);
      setResetPasswordUser(null);
      reportNotice(
        `Reset password for "${targetUser.username}" (#${targetUser.id}) and revoked all active sessions.`,
        true,
      );
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to reset user password.';
      reportError(msg, true);
      setPendingConfirm(null);
    } finally {
      setResettingPassword(false);
    }
  }

  function handleSubmitResetPassword(targetUser: AdminUser, password: string) {
    if (targetUser.id === currentUserId) {
      setPendingConfirm({
        kind: 'self_reset_password',
        user: targetUser,
        password,
      });
      return;
    }
    void executeResetPassword(targetUser, password);
  }

  async function executeSavePolicy(targetUser: AdminUser, req: UpdateUserPolicyRequest) {
    setSavingPolicy(true);
    setError(null);
    setNotice(null);
    try {
      const updated = await client.updateUserPolicy(targetUser.id, req);
      setUsers((prev) => prev.map((u) => (u.id === updated.id ? updated : u)));
      setEditingUser(updated);
      setPolicyDraft(userToPolicyDraft(updated));
      setPendingConfirm(null);
      reportNotice(
        `Updated RBAC policy for "${updated.username}" (policy_version=${updated.policy_version}).`,
        true,
      );
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to update user policy.';
      reportError(msg, true);
      setPendingConfirm(null);
    } finally {
      setSavingPolicy(false);
    }
  }

  async function handleSavePolicy(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!editingUser || !policyDraft) {
      return;
    }
    setError(null);
    setNotice(null);

    const built = buildUserPolicyUpdateRequest(editingUser.max_parental_rating, policyDraft);
    if (!built.ok) {
      setError(built.error);
      return;
    }
    const req = built.request;

    if (
      editingUser.id === currentUserId &&
      editingUser.role === 'admin' &&
      policyDraft.role !== 'admin'
    ) {
      setPendingConfirm({ kind: 'self_demote', user: editingUser, req });
      return;
    }

    await executeSavePolicy(editingUser, req);
  }

  async function executeDisableUser(user: AdminUser) {
    setTogglingUserId(user.id);
    setError(null);
    setNotice(null);
    try {
      await client.disableUser(user.id);
      setUsers((prev) => prev.map((u) => (u.id === user.id ? { ...u, disabled: true } : u)));
      if (editingUser?.id === user.id) {
        setEditingUser((prev) => (prev ? { ...prev, disabled: true } : prev));
      }
      setPendingConfirm(null);
      reportNotice(
        `Disabled user "${user.username}" (#${user.id}) and broadcast cross-node revocation.`,
        true,
      );
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to disable user.';
      reportError(msg, true);
      setPendingConfirm(null);
    } finally {
      setTogglingUserId(null);
    }
  }

  async function handleEnableUser(user: AdminUser) {
    setTogglingUserId(user.id);
    setError(null);
    setNotice(null);
    try {
      await client.enableUser(user.id);
      setUsers((prev) => prev.map((u) => (u.id === user.id ? { ...u, disabled: false } : u)));
      if (editingUser?.id === user.id) {
        setEditingUser((prev) => (prev ? { ...prev, disabled: false } : prev));
      }
      reportNotice(`Re-enabled user "${user.username}" (#${user.id}).`, true);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to re-enable user.';
      reportError(msg, true);
    } finally {
      setTogglingUserId(null);
    }
  }

  async function executeManualRevokeSession(sessionId: number) {
    setRevokingSession(true);
    setError(null);
    setNotice(null);
    try {
      await client.revokeSession(sessionId);
      setManualRevokeResetNonce((n) => n + 1);
      setSessionsByUser((prev) => {
        const next: Record<number, UserSession[]> = {};
        for (const [uid, list] of Object.entries(prev)) {
          next[Number(uid)] = list.filter((s) => s.id !== sessionId);
        }
        return next;
      });
      setPendingConfirm(null);
      reportNotice(`Revoked session #${sessionId} and broadcast ticket invalidation.`, true);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to revoke session.';
      reportError(msg, true);
      setPendingConfirm(null);
    } finally {
      setRevokingSession(false);
    }
  }

  const confirmBusy =
    togglingUserId !== null ||
    revokingSessionId !== null ||
    revokingSession ||
    savingPolicy ||
    resettingPassword;

  return (
    <section className="page">
      <header className="page-header">
        <div>
          <h1 className="page-title">Users, RBAC Policies &amp; Sessions</h1>
          <p className="page-subtitle">
            Manage normalized RBAC user policies, account status, password resets, and immediate
            cross-node session revocations.
          </p>
        </div>
        <div className="page-actions">
          <button
            type="button"
            className="btn btn-ghost"
            onClick={() => void loadData()}
            disabled={loading}
          >
            {loading ? 'Refreshing...' : 'Refresh'}
          </button>
        </div>
      </header>

      {error && (
        <div className="alert alert-err" role="alert">
          {error}
        </div>
      )}
      {notice && (
        <div className="alert alert-ok" role="status">
          {notice}
        </div>
      )}

      <UsersTablePanel
        users={users}
        libraries={libraries}
        currentUserId={currentUserId}
        loading={loading}
        editingUserId={editingUser?.id ?? null}
        resetPasswordUserId={resetPasswordUser?.id ?? null}
        expandedSessionsUserId={expandedSessionsUserId}
        sessionsByUser={sessionsByUser}
        loadingSessionsUserId={loadingSessionsUserId}
        revokingSessionId={revokingSessionId}
        togglingUserId={togglingUserId}
        onStartEditPolicy={startEditPolicy}
        onStartResetPassword={startResetPassword}
        onToggleSessionsPanel={toggleSessionsPanel}
        onRefreshUserSessions={(uid) => void loadUserSessions(uid)}
        onRequestRevokeUserSession={(userId, username, sessionId) =>
          setPendingConfirm({ kind: 'revoke_user_session', userId, username, sessionId })
        }
        onEnableUser={(user) => void handleEnableUser(user)}
        onRequestDisableUser={(user) => setPendingConfirm({ kind: 'disable_user', user })}
      />

      {resetPasswordUser && (
        <UserResetPasswordPanel
          user={resetPasswordUser}
          isCurrentUser={resetPasswordUser.id === currentUserId}
          resetting={resettingPassword}
          focusNonce={resetPanelFocusNonce}
          onSubmitPassword={handleSubmitResetPassword}
          onError={(msg) => setError(msg)}
          onClose={() => setResetPasswordUser(null)}
        />
      )}

      {editingUser && policyDraft && (
        <UserEditPolicyPanel
          user={editingUser}
          draft={policyDraft}
          setDraft={setPolicyDraft}
          libraries={libraries}
          librariesError={librariesError}
          saving={savingPolicy}
          focusNonce={editPanelFocusNonce}
          onSubmit={handleSavePolicy}
          onClose={() => {
            setEditingUser(null);
            setPolicyDraft(null);
          }}
        />
      )}

      <div className="split-grid">
        <UserCreatePanel
          client={client}
          libraries={libraries}
          librariesError={librariesError}
          onUserCreated={(created) => {
            setUsers((prev) => [...prev, created]);
            reportNotice(`Created user "${created.username}" (ID #${created.id}).`, true);
          }}
          onError={reportError}
          onClearNotice={() => setNotice(null)}
          onUnauthorized={onUnauthorized}
        />

        <UserManualRevokePanel
          revoking={revokingSession}
          resetNonce={manualRevokeResetNonce}
          onRequestRevoke={(sessionId) =>
            setPendingConfirm({ kind: 'revoke_manual_session', sessionId })
          }
          onError={(msg) => setError(msg)}
        />
      </div>

      <UserConfirmDialog
        pendingConfirm={pendingConfirm}
        busy={confirmBusy}
        onConfirm={(confirm) => {
          if (confirm.kind === 'disable_user') {
            void executeDisableUser(confirm.user);
          } else if (confirm.kind === 'revoke_user_session') {
            void executeRevokeUserSession(confirm.userId, confirm.sessionId);
          } else if (confirm.kind === 'revoke_manual_session') {
            void executeManualRevokeSession(confirm.sessionId);
          } else if (confirm.kind === 'self_demote') {
            void executeSavePolicy(confirm.user, confirm.req);
          } else if (confirm.kind === 'self_reset_password') {
            void executeResetPassword(confirm.user, confirm.password);
          }
        }}
        onCancel={() => setPendingConfirm(null)}
      />
    </section>
  );
}
