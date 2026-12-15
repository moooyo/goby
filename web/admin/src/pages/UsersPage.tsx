import { useCallback, useEffect, useRef, useState } from 'react';
import type { FormEvent } from 'react';
import { AdminApiError } from '../api/adminClient';
import type {
  AdminClient,
  AdminUser,
  LibrarySummary,
  UpdateUserPolicyRequest,
  UserRole,
  UserSession,
  UserStatusFilter,
} from '../api/adminClient';
import { useToast } from '../components/ToastStack';
import { buildUserPolicyUpdateRequest } from '../lib/adminHelpers';
import { UserConfirmDialog } from './users/UserConfirmDialog';
import { UserCreatePanel } from './users/UserCreatePanel';
import { UserEditPolicyPanel } from './users/UserEditPolicyPanel';
import { UserManualRevokePanel } from './users/UserManualRevokePanel';
import { UserResetPasswordPanel } from './users/UserResetPasswordPanel';
import { UsersTablePanel } from './users/UsersTablePanel';
import {
  advanceUsersPage,
  currentUsersCursor,
  DEFAULT_USERS_PAGE_SIZE,
  hasActiveUserFilters,
  initialUsersPaginationState,
  retreatUsersPage,
  userToPolicyDraft,
} from './users/usersHelpers';
import type {
  PendingUserConfirm,
  PolicyDraft,
  UsersPaginationState,
} from './users/usersHelpers';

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
  // Page-level load error only (action results use toasts; form validation errors live in each form).
  const [loadError, setLoadError] = useState<string | null>(null);

  // Collapsible create user panel toggled by header "+ New User" button
  const [createPanelOpen, setCreatePanelOpen] = useState(false);
  const [createFocusNonce, setCreateFocusNonce] = useState(0);

  // Server-side search, filters, and cursor pagination state
  const [searchInput, setSearchInput] = useState('');
  const [debouncedQuery, setDebouncedQuery] = useState('');
  const [roleFilter, setRoleFilter] = useState<UserRole | ''>('');
  const [statusFilter, setStatusFilter] = useState<UserStatusFilter | ''>('');
  const [pageSize, setPageSize] = useState<number>(DEFAULT_USERS_PAGE_SIZE);
  const [pagination, setPagination] = useState<UsersPaginationState>(initialUsersPaginationState);
  const [hasMore, setHasMore] = useState(false);
  const [nextCursor, setNextCursor] = useState('');
  const usersReqSeqRef = useRef(0);

  // Selected user policy editor
  const [editingUser, setEditingUser] = useState<AdminUser | null>(null);
  const [policyDraft, setPolicyDraft] = useState<PolicyDraft | null>(null);
  const [policyFormError, setPolicyFormError] = useState<string | null>(null);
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

  // Debounce username prefix search input and reset cursor to page 1 on query changes.
  useEffect(() => {
    const timer = window.setTimeout(() => {
      const next = searchInput.trim();
      setDebouncedQuery((prev) => {
        if (prev === next) {
          return prev;
        }
        setPagination(initialUsersPaginationState());
        setExpandedSessionsUserId(null);
        return next;
      });
    }, 250);
    return () => window.clearTimeout(timer);
  }, [searchInput]);

  const activeCursor = currentUsersCursor(pagination);

  const loadLibraries = useCallback(async () => {
    setLibrariesError(null);
    try {
      const res = await client.listLibraries();
      setLibraries(res.libraries);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      setLibrariesError(err instanceof Error ? err.message : 'Failed to load libraries.');
    }
  }, [client, onUnauthorized]);

  const loadUsersPage = useCallback(
    async (opts?: { silent?: boolean }) => {
      const reqSeq = ++usersReqSeqRef.current;
      if (!opts?.silent) {
        setLoading(true);
        setLoadError(null);
      }
      try {
        const res = await client.listUsers({
          q: debouncedQuery || undefined,
          role: roleFilter || undefined,
          status: statusFilter || undefined,
          limit: pageSize,
          cursor: activeCursor || undefined,
        });
        if (reqSeq !== usersReqSeqRef.current) {
          return;
        }
        const pageUsers = res.users ?? [];
        if (pageUsers.length === 0 && pagination.pageIndex > 0) {
          // Current page emptied after a mutation/filter change; step back cleanly.
          setPagination((prev) => retreatUsersPage(prev));
          return;
        }
        setUsers(pageUsers);
        setHasMore(Boolean(res.has_more));
        setNextCursor(res.next_cursor ?? '');
        if (opts?.silent) {
          setLoadError(null);
        }
      } catch (err: unknown) {
        if (reqSeq !== usersReqSeqRef.current) {
          return;
        }
        if (err instanceof AdminApiError && err.status === 401) {
          onUnauthorized();
          return;
        }
        setLoadError(err instanceof Error ? err.message : 'Failed to load users.');
      } finally {
        if (reqSeq === usersReqSeqRef.current && !opts?.silent) {
          setLoading(false);
        }
      }
    },
    [
      activeCursor,
      client,
      debouncedQuery,
      onUnauthorized,
      pageSize,
      pagination.pageIndex,
      roleFilter,
      statusFilter,
    ],
  );

  useEffect(() => {
    void loadLibraries();
  }, [loadLibraries]);

  useEffect(() => {
    void loadUsersPage();
  }, [loadUsersPage]);

  const handleRefreshAll = useCallback(async () => {
    await Promise.all([loadUsersPage(), loadLibraries()]);
  }, [loadLibraries, loadUsersPage]);

  function handleRoleFilterChange(next: UserRole | '') {
    setRoleFilter(next);
    setPagination(initialUsersPaginationState());
    setExpandedSessionsUserId(null);
  }

  function handleStatusFilterChange(next: UserStatusFilter | '') {
    setStatusFilter(next);
    setPagination(initialUsersPaginationState());
    setExpandedSessionsUserId(null);
  }

  function handlePageSizeChange(nextSize: number) {
    setPageSize(nextSize);
    setPagination(initialUsersPaginationState());
    setExpandedSessionsUserId(null);
  }

  function handleClearFilters() {
    setSearchInput('');
    setDebouncedQuery('');
    setRoleFilter('');
    setStatusFilter('');
    setPagination(initialUsersPaginationState());
    setExpandedSessionsUserId(null);
  }

  function handleToggleCreatePanel() {
    setCreatePanelOpen((open) => {
      const next = !open;
      if (next) {
        setEditingUser(null);
        setPolicyDraft(null);
        setPolicyFormError(null);
        setResetPasswordUser(null);
        setCreateFocusNonce((n) => n + 1);
      }
      return next;
    });
  }

  const loadUserSessions = useCallback(
    async (userId: number) => {
      setLoadingSessionsUserId(userId);
      try {
        const res = await client.listUserSessions(userId);
        setSessionsByUser((prev) => ({ ...prev, [userId]: res.sessions ?? [] }));
      } catch (err: unknown) {
        if (err instanceof AdminApiError && err.status === 401) {
          onUnauthorized();
          return;
        }
        const msg = err instanceof Error ? err.message : 'Failed to load user sessions.';
        pushToast('err', msg);
      } finally {
        setLoadingSessionsUserId(null);
      }
    },
    [client, onUnauthorized, pushToast],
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
    try {
      await client.revokeSession(sessionId);
      setSessionsByUser((prev) => ({
        ...prev,
        [userId]: (prev[userId] ?? []).filter((s) => s.id !== sessionId),
      }));
      setPendingConfirm(null);
      pushToast('ok', `Revoked session #${sessionId} and invalidated active playback tickets.`);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to revoke session.';
      pushToast('err', msg);
      setPendingConfirm(null);
    } finally {
      setRevokingSessionId(null);
    }
  }

  function startEditPolicy(user: AdminUser) {
    setCreatePanelOpen(false);
    setEditingUser(user);
    setPolicyDraft(userToPolicyDraft(user));
    setPolicyFormError(null);
    setResetPasswordUser(null);
    setEditPanelFocusNonce((n) => n + 1);
  }

  function startResetPassword(user: AdminUser) {
    setCreatePanelOpen(false);
    setResetPasswordUser(user);
    setEditingUser(null);
    setPolicyDraft(null);
    setPolicyFormError(null);
    setResetPanelFocusNonce((n) => n + 1);
  }

  async function executeResetPassword(targetUser: AdminUser, password: string) {
    setResettingPassword(true);
    try {
      await client.resetUserPassword(targetUser.id, password);
      setSessionsByUser((prev) =>
        targetUser.id in prev ? { ...prev, [targetUser.id]: [] } : prev,
      );
      setPendingConfirm(null);
      setResetPasswordUser(null);
      pushToast(
        'ok',
        `Reset password for "${targetUser.username}" (#${targetUser.id}) and revoked all active sessions.`,
      );
      await loadUsersPage({ silent: true });
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to reset user password.';
      pushToast('err', msg);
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
    setPolicyFormError(null);
    try {
      const updated = await client.updateUserPolicy(targetUser.id, req);
      setUsers((prev) => prev.map((u) => (u.id === updated.id ? updated : u)));
      setEditingUser(updated);
      setPolicyDraft(userToPolicyDraft(updated));
      setPendingConfirm(null);
      pushToast(
        'ok',
        `Updated RBAC policy for "${updated.username}" (policy_version=${updated.policy_version}).`,
      );
      await loadUsersPage({ silent: true });
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to update user policy.';
      pushToast('err', msg);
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
    setPolicyFormError(null);

    const built = buildUserPolicyUpdateRequest(editingUser.max_parental_rating, policyDraft);
    if (!built.ok) {
      setPolicyFormError(built.error);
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
    try {
      await client.disableUser(user.id);
      setUsers((prev) => prev.map((u) => (u.id === user.id ? { ...u, disabled: true } : u)));
      if (editingUser?.id === user.id) {
        setEditingUser((prev) => (prev ? { ...prev, disabled: true } : prev));
      }
      setPendingConfirm(null);
      pushToast('ok', `Disabled user "${user.username}" (#${user.id}) and revoked active sessions.`);
      await loadUsersPage({ silent: true });
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to disable user.';
      pushToast('err', msg);
      setPendingConfirm(null);
    } finally {
      setTogglingUserId(null);
    }
  }

  async function handleEnableUser(user: AdminUser) {
    setTogglingUserId(user.id);
    try {
      await client.enableUser(user.id);
      setUsers((prev) => prev.map((u) => (u.id === user.id ? { ...u, disabled: false } : u)));
      if (editingUser?.id === user.id) {
        setEditingUser((prev) => (prev ? { ...prev, disabled: false } : prev));
      }
      pushToast('ok', `Re-enabled user "${user.username}" (#${user.id}).`);
      await loadUsersPage({ silent: true });
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to re-enable user.';
      pushToast('err', msg);
    } finally {
      setTogglingUserId(null);
    }
  }

  async function executeManualRevokeSession(sessionId: number) {
    setRevokingSession(true);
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
      pushToast('ok', `Revoked session #${sessionId} and invalidated active playback tickets.`);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to revoke session.';
      pushToast('err', msg);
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

  const filtersActive = hasActiveUserFilters(searchInput, roleFilter, statusFilter);

  return (
    <section className="page">
      <header className="page-header">
        <div>
          <h1 className="page-title">Users, RBAC Policies &amp; Sessions</h1>
          <p className="page-subtitle">
            Manage user accounts, RBAC playback policies, password resets, and active session
            revocations.
          </p>
        </div>
        <div className="page-actions">
          <button
            type="button"
            className="btn btn-primary"
            aria-expanded={createPanelOpen}
            onClick={handleToggleCreatePanel}
          >
            {createPanelOpen ? 'Close Form' : '+ New User'}
          </button>
          <button
            type="button"
            className="btn btn-ghost"
            onClick={() => void handleRefreshAll()}
            disabled={loading}
          >
            {loading ? 'Refreshing...' : 'Refresh'}
          </button>
        </div>
      </header>

      {loadError && (
        <div className="alert alert-err" role="alert">
          {loadError}
        </div>
      )}

      {createPanelOpen && (
        <UserCreatePanel
          client={client}
          libraries={libraries}
          librariesError={librariesError}
          focusNonce={createFocusNonce}
          onUserCreated={(created) => {
            setCreatePanelOpen(false);
            pushToast('ok', `Created user "${created.username}" (ID #${created.id}).`);
            void loadUsersPage({ silent: true });
          }}
          onError={(msg) => pushToast('err', msg)}
          onClose={() => setCreatePanelOpen(false)}
          onUnauthorized={onUnauthorized}
        />
      )}

      <UsersTablePanel
        users={users}
        libraries={libraries}
        currentUserId={currentUserId}
        loading={loading}
        searchInput={searchInput}
        roleFilter={roleFilter}
        statusFilter={statusFilter}
        pageSize={pageSize}
        pageIndex={pagination.pageIndex}
        hasMore={hasMore}
        hasFilters={filtersActive}
        editingUserId={editingUser?.id ?? null}
        resetPasswordUserId={resetPasswordUser?.id ?? null}
        expandedSessionsUserId={expandedSessionsUserId}
        sessionsByUser={sessionsByUser}
        loadingSessionsUserId={loadingSessionsUserId}
        revokingSessionId={revokingSessionId}
        togglingUserId={togglingUserId}
        onSearchInputChange={setSearchInput}
        onRoleFilterChange={handleRoleFilterChange}
        onStatusFilterChange={handleStatusFilterChange}
        onPageSizeChange={handlePageSizeChange}
        onClearFilters={handleClearFilters}
        onFirstPage={() => {
          setPagination(initialUsersPaginationState());
          setExpandedSessionsUserId(null);
        }}
        onPrevPage={() => {
          setPagination((prev) => retreatUsersPage(prev));
          setExpandedSessionsUserId(null);
        }}
        onNextPage={() => {
          if (!hasMore || !nextCursor) {
            return;
          }
          setPagination((prev) => advanceUsersPage(prev, nextCursor));
          setExpandedSessionsUserId(null);
        }}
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
          formError={policyFormError}
          saving={savingPolicy}
          focusNonce={editPanelFocusNonce}
          onSubmit={handleSavePolicy}
          onClose={() => {
            setEditingUser(null);
            setPolicyDraft(null);
            setPolicyFormError(null);
          }}
        />
      )}

      <UserManualRevokePanel
        revoking={revokingSession}
        resetNonce={manualRevokeResetNonce}
        onRequestRevoke={(sessionId) =>
          setPendingConfirm({ kind: 'revoke_manual_session', sessionId })
        }
      />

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
