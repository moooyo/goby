import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import type { FormEvent } from 'react';
import { ConfirmDialog, type ConfirmDialogSpec } from '@goby/shared/ConfirmDialog';
import { useQuery, useQueryCache } from '@goby/shared/queryCache';
import type {
  AdminClient,
  PasskeySummary,
  UpdatePolicyRequest,
  User,
  UserRole,
  UserSessionSummary,
  UserStatusFilter,
} from '../api/adminClient';
import { AdminIcon } from '../components/AdminIcons';
import { useToast } from '../components/ToastStack';
import '../styles/users.css';
import { buildUserPolicyUpdateRequest } from '../lib/adminHelpers';
import {
  BatchDisableProgressModal,
  type BatchDisableState,
} from './users/BatchDisableProgressModal';
import { UserCreatePanel } from './users/UserCreatePanel';
import {
  UserDetailDrawer,
  type DrawerBanner,
  type UserDetailTab,
} from './users/UserDetailDrawer';
import { UsersTablePanel } from './users/UsersTablePanel';
import {
  advanceUsersPage,
  currentUsersCursor,
  DEFAULT_USERS_PAGE_SIZE,
  filtersToSegment,
  getRoleChangeBannerText,
  hasActiveUserFilters,
  initialUsersPaginationState,
  isUserSelectableForBatchDisable,
  orderSessionsForRevokeAll,
  retreatUsersPage,
  segmentToFilters,
  userToPolicyDraft,
  validatePolicyDraftZh,
} from './users/usersHelpers';
import type { PolicyDraft, UsersPaginationState, UsersSegment } from './users/usersHelpers';

export interface UsersPageProps {
  client: AdminClient;
  currentUserId: number;
  onSessionInvalidated: (notice?: string) => void;
}

export function UsersPage({ client, currentUserId, onSessionInvalidated }: UsersPageProps) {
  const queryCache = useQueryCache();
  const { pushToast } = useToast();

  // Centered create-user modal
  const [createModalOpen, setCreateModalOpen] = useState(false);

  // Server-side search, segmented filters, and cursor pagination
  const [searchInput, setSearchInput] = useState('');
  const [debouncedQuery, setDebouncedQuery] = useState('');
  const [roleFilter, setRoleFilter] = useState<UserRole | ''>('');
  const [statusFilter, setStatusFilter] = useState<UserStatusFilter | ''>('');
  const [pageSize, setPageSize] = useState<number>(DEFAULT_USERS_PAGE_SIZE);
  const [pagination, setPagination] = useState<UsersPaginationState>(initialUsersPaginationState);

  // Batch selection & interruptible batch disable modal
  const [selectedUserIds, setSelectedUserIds] = useState<number[]>([]);
  const [batchDisableState, setBatchDisableState] = useState<BatchDisableState | null>(null);
  const batchStopRef = useRef(false);
  const mountedRef = useRef(true);
  const sessionsReqSeqRef = useRef(0);
  const sessionsAbortRef = useRef<AbortController | null>(null);
  const passkeysReqSeqRef = useRef(0);
  const passkeysAbortRef = useRef<AbortController | null>(null);
  const clearingPasskeysRef = useRef(false);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      batchStopRef.current = true;
      sessionsAbortRef.current?.abort();
      sessionsAbortRef.current = null;
      passkeysAbortRef.current?.abort();
      passkeysAbortRef.current = null;
    };
  }, []);

  // Right-side 4-tab user detail drawer
  const [editingUser, setEditingUser] = useState<User | null>(null);
  const editingUserRef = useRef<User | null>(editingUser);
  editingUserRef.current = editingUser;
  const [drawerTab, setDrawerTab] = useState<UserDetailTab>('permissions');
  const [drawerBanner, setDrawerBanner] = useState<DrawerBanner | null>(null);
  const [policyDraft, setPolicyDraft] = useState<PolicyDraft | null>(null);
  const [policyFormError, setPolicyFormError] = useState<string | null>(null);
  const [savingPolicy, setSavingPolicy] = useState(false);

  // Password reset & Passkey recovery state inside Tab 4
  const [resettingPassword, setResettingPassword] = useState(false);
  const [passwordResetNonce, setPasswordResetNonce] = useState(0);
  const [passkeysByUser, setPasskeysByUser] = useState<Record<number, PasskeySummary[]>>({});
  const [passkeysErrorByUser, setPasskeysErrorByUser] = useState<Record<number, string>>({});
  const [loadingPasskeysUserId, setLoadingPasskeysUserId] = useState<number | null>(null);
  const [clearingPasskeys, setClearingPasskeys] = useState(false);

  // Per-user sessions state inside Tab 3
  const [sessionsByUser, setSessionsByUser] = useState<Record<number, UserSessionSummary[]>>({});
  const [loadingSessionsUserId, setLoadingSessionsUserId] = useState<number | null>(null);
  const [revokingSessionId, setRevokingSessionId] = useState<number | null>(null);
  const [revokingAllSessions, setRevokingAllSessions] = useState(false);

  // Status toggle & manual revoke busy indicators
  const [togglingUserId, setTogglingUserId] = useState<number | null>(null);
  const [revokingManualSession, setRevokingManualSession] = useState(false);
  const [manualRevokeResetNonce, setManualRevokeResetNonce] = useState(0);

  // Unified destructive confirmation dialog
  const [pendingConfirm, setPendingConfirm] = useState<ConfirmDialogSpec | null>(null);

  // Debounce username prefix search input and reset cursor to page 1 on query changes.
  useEffect(() => {
    const timer = window.setTimeout(() => {
      const next = searchInput.trim();
      setDebouncedQuery((prev) => {
        if (prev === next) {
          return prev;
        }
        setPagination(initialUsersPaginationState());
        setSelectedUserIds([]);
        return next;
      });
    }, 250);
    return () => window.clearTimeout(timer);
  }, [searchInput]);

  const activeCursor = currentUsersCursor(pagination);

  const meQuery = useQuery(['auth', 'me'] as const, (signal) => client.getMe(signal), {
    staleTimeMs: 60_000,
  });
  const currentSessionId = meQuery.data?.session_id ?? null;

  const librariesQuery = useQuery('libraries', (signal) => client.listLibraries(signal), {
    staleTimeMs: 30_000,
  });

  const usersQueryKey = useMemo(
    () => ['users', 'page', debouncedQuery, roleFilter, statusFilter, pageSize, activeCursor] as const,
    [debouncedQuery, roleFilter, statusFilter, pageSize, activeCursor],
  );

  const usersQuery = useQuery(
    usersQueryKey,
    (signal) =>
      client.listUsers(
        {
          q: debouncedQuery || undefined,
          role: roleFilter || undefined,
          status: statusFilter || undefined,
          limit: pageSize,
          cursor: activeCursor || undefined,
        },
        signal,
      ),
    {
      staleTimeMs: 15_000,
      keepPreviousData: true,
      onSuccess: (res) => {
        if ((res.users ?? []).length === 0 && pagination.pageIndex > 0) {
          setPagination((prev) => retreatUsersPage(prev));
        }
      },
    },
  );

  const libraries = librariesQuery.data?.libraries ?? [];
  const librariesError = librariesQuery.error?.message ?? null;
  const users = usersQuery.data?.users ?? [];
  const hasMore = Boolean(usersQuery.data?.has_more);
  const nextCursor = usersQuery.data?.next_cursor ?? '';
  const loading = usersQuery.isLoading || usersQuery.isRefreshing;
  const loadError = usersQuery.error?.message ?? null;

  // Prune selection when visible users change (e.g., disabled or navigated).
  useEffect(() => {
    setSelectedUserIds((prev) => {
      if (prev.length === 0) {
        return prev;
      }
      const eligible = new Set(
        users
          .filter((u) => isUserSelectableForBatchDisable(u, currentUserId))
          .map((u) => u.id),
      );
      const next = prev.filter((id) => eligible.has(id));
      return next.length === prev.length ? prev : next;
    });
  }, [users, currentUserId]);

  const patchCachedUsers = useCallback(
    (updater: (prev: User[]) => User[]) => {
      queryCache.setQueryData(usersQueryKey, (prev: typeof usersQuery.data) =>
        prev ? { ...prev, users: updater(prev.users ?? []) } : prev,
      );
    },
    [queryCache, usersQueryKey],
  );

  const loadUserPasskeys = useCallback(
    async (userId: number) => {
      if (clearingPasskeysRef.current) {
        return;
      }
      passkeysAbortRef.current?.abort();
      const controller = new AbortController();
      passkeysAbortRef.current = controller;
      const reqSeq = ++passkeysReqSeqRef.current;
      setLoadingPasskeysUserId(userId);
      setPasskeysErrorByUser((prev) => {
        if (!(userId in prev)) return prev;
        const next = { ...prev };
        delete next[userId];
        return next;
      });
      try {
        const res = await client.listUserPasskeys(userId, controller.signal);
        if (!mountedRef.current || reqSeq !== passkeysReqSeqRef.current || controller.signal.aborted) {
          return;
        }
        setPasskeysByUser((prev) => ({ ...prev, [userId]: res.passkeys ?? [] }));
      } catch (err: unknown) {
        if (!mountedRef.current || reqSeq !== passkeysReqSeqRef.current || controller.signal.aborted) {
          return;
        }
        const msg = err instanceof Error ? err.message : '加载 Passkey 状态失败。';
        setPasskeysByUser((prev) => {
          if (!(userId in prev)) return prev;
          const next = { ...prev };
          delete next[userId];
          return next;
        });
        setPasskeysErrorByUser((prev) => ({ ...prev, [userId]: msg }));
        pushToast('err', msg);
      } finally {
        if (mountedRef.current && reqSeq === passkeysReqSeqRef.current) {
          setLoadingPasskeysUserId((prev) => (prev === userId ? null : prev));
        }
      }
    },
    [client, pushToast],
  );

  const handleRefreshAll = useCallback(async () => {
    await Promise.all([usersQuery.refetch(), librariesQuery.refetch()]);
  }, [usersQuery.refetch, librariesQuery.refetch]);

  const redirectToLoginCleanly = useCallback(
    (notice?: string) => {
      onSessionInvalidated(notice);
    },
    [onSessionInvalidated],
  );

  const loadUserSessions = useCallback(
    async (userId: number) => {
      sessionsAbortRef.current?.abort();
      const controller = new AbortController();
      sessionsAbortRef.current = controller;
      const reqSeq = ++sessionsReqSeqRef.current;
      setLoadingSessionsUserId(userId);
      try {
        const res = await client.listUserSessions(userId, controller.signal);
        if (!mountedRef.current || reqSeq !== sessionsReqSeqRef.current || controller.signal.aborted) {
          return;
        }
        setSessionsByUser((prev) => ({ ...prev, [userId]: res.sessions ?? [] }));
      } catch (err: unknown) {
        if (!mountedRef.current || reqSeq !== sessionsReqSeqRef.current || controller.signal.aborted) {
          return;
        }
        const msg = err instanceof Error ? err.message : '加载登录设备失败。';
        pushToast('err', msg);
      } finally {
        if (mountedRef.current && reqSeq === sessionsReqSeqRef.current) {
          setLoadingSessionsUserId((prev) => (prev === userId ? null : prev));
        }
      }
    },
    [client, pushToast],
  );

  function handleSegmentChange(segment: UsersSegment) {
    const next = segmentToFilters(segment);
    setRoleFilter(next.role);
    setStatusFilter(next.status);
    setPagination(initialUsersPaginationState());
    setSelectedUserIds([]);
  }

  function handlePageSizeChange(nextSize: number) {
    setPageSize(nextSize);
    setPagination(initialUsersPaginationState());
    setSelectedUserIds([]);
  }

  function handleClearFilters() {
    setSearchInput('');
    setDebouncedQuery('');
    setRoleFilter('');
    setStatusFilter('');
    setPagination(initialUsersPaginationState());
    setSelectedUserIds([]);
  }

  function handleOpenUserDetail(user: User) {
    passkeysAbortRef.current?.abort();
    passkeysAbortRef.current = null;
    passkeysReqSeqRef.current += 1;
    setLoadingPasskeysUserId(null);
    setEditingUser(user);
    setDrawerTab('permissions');
    setDrawerBanner(null);
    setPolicyDraft(userToPolicyDraft(user));
    setPolicyFormError(null);
  }

  const handleCloseDrawer = useCallback(() => {
    if (pendingConfirm !== null) {
      return;
    }
    passkeysAbortRef.current?.abort();
    passkeysAbortRef.current = null;
    passkeysReqSeqRef.current += 1;
    setLoadingPasskeysUserId(null);
    setEditingUser(null);
    setDrawerBanner(null);
    setPolicyDraft(null);
    setPolicyFormError(null);
  }, [pendingConfirm]);

  const cancelInFlightPasskeysLoad = useCallback(() => {
    passkeysAbortRef.current?.abort();
    passkeysAbortRef.current = null;
    passkeysReqSeqRef.current += 1;
  }, []);

  async function executeClearUserPasskeys(targetUser: User) {
    if (clearingPasskeysRef.current) return;
    clearingPasskeysRef.current = true;
    setClearingPasskeys(true);
    cancelInFlightPasskeysLoad();
    setLoadingPasskeysUserId((prev) => (prev === targetUser.id ? null : prev));
    try {
      await client.clearUserPasskeys(targetUser.id);
      if (targetUser.id === currentUserId) {
        redirectToLoginCleanly('已清除当前管理员的全部 Passkey 并结束所有登录，请使用密码重新登录。');
        return;
      }
      queryCache.invalidate('users');
      if (!mountedRef.current) return;
      setPendingConfirm(null);
      setPasskeysByUser((prev) => ({ ...prev, [targetUser.id]: [] }));
      setPasskeysErrorByUser((prev) => {
        if (!(targetUser.id in prev)) return prev;
        const next = { ...prev };
        delete next[targetUser.id];
        return next;
      });
      setSessionsByUser((prev) =>
        targetUser.id in prev ? { ...prev, [targetUser.id]: [] } : prev,
      );
      const msg = `已清除「${targetUser.username}」的全部 Passkey 并强制退出其已登录设备，该账户网页端现已恢复密码登录。`;
      pushToast('ok', msg);
      if (editingUserRef.current?.id === targetUser.id) {
        setDrawerBanner({ tone: 'ok', text: msg });
      }
    } catch (err: unknown) {
      if (!mountedRef.current) return;
      setPendingConfirm(null);
      const msg = err instanceof Error ? err.message : '清除 Passkey 失败。';
      pushToast('err', msg);
    } finally {
      clearingPasskeysRef.current = false;
      if (mountedRef.current) {
        setClearingPasskeys(false);
      }
    }
  }

  function handleDrawerTabChange(nextTab: UserDetailTab) {
    setDrawerTab(nextTab);
    if (nextTab === 'sessions' && editingUser && !(editingUser.id in sessionsByUser)) {
      void loadUserSessions(editingUser.id);
    }
    // Always fetch fresh Passkey state when entering Tab 4 so newly enrolled
    // credentials or clone_warning lockouts are never hidden by stale cache.
    if (nextTab === 'password' && editingUser) {
      void loadUserPasskeys(editingUser.id);
    }
  }

  function handleToggleSelectUser(userId: number) {
    setSelectedUserIds((prev) =>
      prev.includes(userId) ? prev.filter((id) => id !== userId) : [...prev, userId],
    );
  }

  function handleToggleSelectAllVisible(eligibleIds: number[], allSelected: boolean) {
    if (allSelected) {
      setSelectedUserIds([]);
    } else {
      setSelectedUserIds(eligibleIds);
    }
  }

  async function runBatchDisable(targets: User[]) {
    setPendingConfirm(null);
    batchStopRef.current = false;
    setBatchDisableState({
      total: targets.length,
      completed: 0,
      succeeded: 0,
      skipped: 0,
      currentUsername: targets[0]?.username ?? '',
      running: true,
      stopped: false,
    });

    let completed = 0;
    let succeeded = 0;
    let skipped = 0;
    let stopped = false;

    for (const target of targets) {
      if (batchStopRef.current || !mountedRef.current) {
        stopped = true;
        break;
      }

      setBatchDisableState({
        total: targets.length,
        completed,
        succeeded,
        skipped,
        currentUsername: target.username,
        running: true,
        stopped: false,
      });

      try {
        await client.disableUser(target.id);
        succeeded += 1;
        patchCachedUsers((prev) =>
          prev.map((u) => (u.id === target.id ? { ...u, disabled: true } : u)),
        );
        if (mountedRef.current) {
          setEditingUser((prev) => (prev?.id === target.id ? { ...prev, disabled: true } : prev));
          setSelectedUserIds((prev) => prev.filter((id) => id !== target.id));
        }
      } catch {
        skipped += 1;
      }

      completed += 1;
      if (mountedRef.current) {
        setBatchDisableState({
          total: targets.length,
          completed,
          succeeded,
          skipped,
          currentUsername: target.username,
          running: !batchStopRef.current && completed < targets.length,
          stopped: batchStopRef.current && completed < targets.length,
        });
      }
    }

    if (batchStopRef.current && completed < targets.length) {
      stopped = true;
    }

    if (mountedRef.current) {
      setBatchDisableState({
        total: targets.length,
        completed,
        succeeded,
        skipped,
        currentUsername: '',
        running: false,
        stopped,
      });
    }

    if (succeeded > 0) {
      queryCache.invalidate('users');
    }
  }

  function handleRequestBatchDisable() {
    const selectedSet = new Set(selectedUserIds);
    const targets = users.filter(
      (u) => selectedSet.has(u.id) && isUserSelectableForBatchDisable(u, currentUserId),
    );
    if (targets.length === 0) {
      return;
    }
    setPendingConfirm({
      title: `停用已选的 ${targets.length} 位用户？`,
      description: (
        <>
          停用会立即结束这些账户的全部登录并禁止再次登录。账户信息、权限配置和观看记录均会保留，后续可随时重新启用。
        </>
      ),
      confirmLabel: `确认停用 (${targets.length})`,
      cancelLabel: '取消',
      variant: 'danger',
      onConfirm: () => void runBatchDisable(targets),
    });
  }

  async function executeSavePolicy(
    targetUser: User,
    req: UpdatePolicyRequest,
    roleChanged: boolean,
  ) {
    setSavingPolicy(true);
    setPolicyFormError(null);
    try {
      const updated = await client.updateUserPolicy(targetUser.id, req);
      if (mountedRef.current) {
        setPendingConfirm(null);
      }

      // Self-demotion invalidates admin console privileges cleanly.
      if (
        targetUser.id === currentUserId &&
        targetUser.role === 'admin' &&
        updated.role !== 'admin'
      ) {
        redirectToLoginCleanly(`已将「${updated.username}」改为普通用户，请使用管理员账户重新登录。`);
        return;
      }

      patchCachedUsers((prev) => prev.map((u) => (u.id === updated.id ? updated : u)));
      queryCache.invalidate('users');
      if (!mountedRef.current) {
        return;
      }

      const message = roleChanged
        ? getRoleChangeBannerText(updated.username, updated.role)
        : `已保存「${updated.username}」的权限设置。`;
      if (editingUserRef.current?.id === targetUser.id) {
        setEditingUser(updated);
        setPolicyDraft(userToPolicyDraft(updated));
        setDrawerBanner({ tone: 'ok', text: message });
      }
      pushToast('ok', message);
    } catch (err: unknown) {
      if (!mountedRef.current) {
        return;
      }
      const msg = err instanceof Error ? err.message : '保存用户权限失败。';
      if (editingUserRef.current?.id === targetUser.id) {
        setPolicyFormError(msg);
      }
      pushToast('err', msg);
      setPendingConfirm(null);
    } finally {
      if (mountedRef.current) {
        setSavingPolicy(false);
      }
    }
  }

  function handleSavePolicy(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!editingUser || !policyDraft) {
      return;
    }
    setPolicyFormError(null);

    const validationError = validatePolicyDraftZh(policyDraft);
    if (validationError) {
      setPolicyFormError(validationError);
      return;
    }

    const built = buildUserPolicyUpdateRequest(editingUser.max_parental_rating, policyDraft);
    if (!built.ok) {
      setPolicyFormError(built.error);
      return;
    }

    const req = built.request;
    const targetUser = editingUser;
    const roleChanged = policyDraft.role !== targetUser.role;

    if (roleChanged) {
      if (policyDraft.role === 'admin') {
        setPendingConfirm({
          title: `将「${targetUser.username}」设为管理员？`,
          description: (
            <>
              <strong translate="no">{targetUser.username}</strong>{' '}
              将可以登录管理端，管理服务器、所有用户和全部设置，并可访问全部媒体库。
            </>
          ),
          confirmLabel: '设为管理员',
          cancelLabel: '取消',
          variant: 'primary',
          onConfirm: () => void executeSavePolicy(targetUser, req, true),
        });
        return;
      }

      if (targetUser.id === currentUserId) {
        setPendingConfirm({
          title: '将当前账户改为普通用户？',
          description: (
            <>
              <p style={{ margin: '0 0 10px' }}>
                <strong translate="no">{targetUser.username}</strong>{' '}
                的管理端权限会立即失效；客户端登录保留，之后按普通用户的权限访问媒体库。
              </p>
              <div className="alert alert-warn">
                你正在修改自己的账户。保存后会立即退出管理端，之后需要由其他管理员管理服务器。
              </div>
            </>
          ),
          confirmLabel: '改为普通用户并退出',
          cancelLabel: '取消',
          variant: 'danger',
          onConfirm: () => void executeSavePolicy(targetUser, req, true),
        });
        return;
      }

      setPendingConfirm({
        title: `将「${targetUser.username}」改为普通用户？`,
        description: (
          <>
            <strong translate="no">{targetUser.username}</strong>{' '}
            的管理端登录会立即失效；客户端登录保留，之后按普通用户的权限访问媒体库。
          </>
        ),
        confirmLabel: '改为普通用户',
        cancelLabel: '取消',
        variant: 'danger',
        onConfirm: () => void executeSavePolicy(targetUser, req, true),
      });
      return;
    }

    void executeSavePolicy(targetUser, req, false);
  }

  async function executeDisableUser(user: User) {
    setTogglingUserId(user.id);
    try {
      await client.disableUser(user.id);
      patchCachedUsers((prev) => prev.map((u) => (u.id === user.id ? { ...u, disabled: true } : u)));
      queryCache.invalidate('users');
      if (!mountedRef.current) {
        return;
      }
      if (editingUserRef.current?.id === user.id) {
        setEditingUser((prev) => (prev?.id === user.id ? { ...prev, disabled: true } : prev));
        setDrawerBanner({
          tone: 'ok',
          text: `已停用「${user.username}」，其全部有效登录已结束。`,
        });
      }
      setSessionsByUser((prev) => (user.id in prev ? { ...prev, [user.id]: [] } : prev));
      setPendingConfirm(null);
      pushToast('ok', `已停用用户「${user.username}」并结束其全部有效登录。`);
    } catch (err: unknown) {
      if (!mountedRef.current) {
        return;
      }
      const msg = err instanceof Error ? err.message : '停用用户失败。';
      pushToast('err', msg);
      setPendingConfirm(null);
    } finally {
      if (mountedRef.current) {
        setTogglingUserId((prev) => (prev === user.id ? null : prev));
      }
    }
  }

  async function handleEnableUser(user: User) {
    setTogglingUserId(user.id);
    try {
      await client.enableUser(user.id);
      patchCachedUsers((prev) => prev.map((u) => (u.id === user.id ? { ...u, disabled: false } : u)));
      queryCache.invalidate('users');
      if (!mountedRef.current) {
        return;
      }
      if (editingUserRef.current?.id === user.id) {
        setEditingUser((prev) => (prev?.id === user.id ? { ...prev, disabled: false } : prev));
        setDrawerBanner({
          tone: 'ok',
          text: `已重新启用「${user.username}」。`,
        });
      }
      setPendingConfirm(null);
      pushToast('ok', `已重新启用用户「${user.username}」。`);
    } catch (err: unknown) {
      if (!mountedRef.current) {
        return;
      }
      const msg = err instanceof Error ? err.message : '重新启用用户失败。';
      pushToast('err', msg);
      setPendingConfirm(null);
    } finally {
      if (mountedRef.current) {
        setTogglingUserId((prev) => (prev === user.id ? null : prev));
      }
    }
  }

  async function executeRevokeUserSession(user: User, session: UserSessionSummary) {
    setRevokingSessionId(session.id);
    try {
      await client.revokeSession(session.id);
      if (currentSessionId !== null && session.id === currentSessionId) {
        redirectToLoginCleanly('已退出当前管理端会话，请重新登录。');
        return;
      }
      if (!mountedRef.current) return;
      setPendingConfirm(null);
      setSessionsByUser((prev) => ({
        ...prev,
        [user.id]: (prev[user.id] ?? []).filter((s) => s.id !== session.id),
      }));
      const msg = `已退出「${user.username}」的设备登录（#${session.id}）。`;
      setDrawerBanner({ tone: 'ok', text: msg });
      pushToast('ok', msg);
    } catch (err: unknown) {
      if (!mountedRef.current) return;
      const msg = err instanceof Error ? err.message : '退出登录失败。';
      pushToast('err', msg);
      setPendingConfirm(null);
    } finally {
      if (mountedRef.current) {
        setRevokingSessionId(null);
      }
    }
  }

  async function executeRevokeAllSessions(user: User, sessions: UserSessionSummary[]) {
    setPendingConfirm(null);
    setRevokingAllSessions(true);
    const ordered = orderSessionsForRevokeAll(sessions, currentSessionId);
    let revokedCount = 0;
    let failedCount = 0;
    let revokedCurrent = false;

    try {
      for (const session of ordered) {
        if (!mountedRef.current) {
          break;
        }
        try {
          await client.revokeSession(session.id);
          revokedCount += 1;
          if (mountedRef.current) {
            setSessionsByUser((prev) => ({
              ...prev,
              [user.id]: (prev[user.id] ?? []).filter((s) => s.id !== session.id),
            }));
          }
          if (currentSessionId !== null && session.id === currentSessionId) {
            revokedCurrent = true;
          }
        } catch {
          failedCount += 1;
        }
      }

      if (revokedCurrent) {
        redirectToLoginCleanly('已退出全部登录设备，请重新登录。');
        return;
      }
      if (!mountedRef.current) return;

      if (failedCount > 0) {
        const msg = `已退出 ${revokedCount} 个登录设备，另有 ${failedCount} 个未能注销。`;
        setDrawerBanner({ tone: 'warn', text: msg });
        pushToast('warn', msg);
      } else {
        const msg = `已退出「${user.username}」的全部 ${revokedCount} 个登录设备。`;
        setDrawerBanner({ tone: 'ok', text: msg });
        pushToast('ok', msg);
      }
    } finally {
      if (mountedRef.current) {
        setRevokingAllSessions(false);
      }
    }
  }

  async function executeManualRevokeSession(sessionId: number) {
    setRevokingManualSession(true);
    try {
      await client.revokeSession(sessionId);
      if (currentSessionId !== null && sessionId === currentSessionId) {
        redirectToLoginCleanly('已注销当前管理端会话，请重新登录。');
        return;
      }
      if (!mountedRef.current) return;
      setManualRevokeResetNonce((n) => n + 1);
      setPendingConfirm(null);
      setSessionsByUser((prev) => {
        const next: Record<number, UserSessionSummary[]> = {};
        for (const [uid, list] of Object.entries(prev)) {
          next[Number(uid)] = list.filter((s) => s.id !== sessionId);
        }
        return next;
      });
      const msg = `已注销会话 #${sessionId} 并使其播放凭据立即失效。`;
      setDrawerBanner({ tone: 'ok', text: msg });
      pushToast('ok', msg);
    } catch (err: unknown) {
      if (!mountedRef.current) return;
      const msg = err instanceof Error ? err.message : '注销会话失败。';
      pushToast('err', msg);
      setPendingConfirm(null);
    } finally {
      if (mountedRef.current) {
        setRevokingManualSession(false);
      }
    }
  }

  async function executeResetPassword(targetUser: User, password: string) {
    setResettingPassword(true);
    try {
      await client.resetUserPassword(targetUser.id, password);
      if (targetUser.id === currentUserId) {
        const passkeysLoaded =
          targetUser.id in passkeysByUser && !(targetUser.id in passkeysErrorByUser);
        const hasOwnPasskeys = passkeysLoaded && (passkeysByUser[targetUser.id]?.length ?? 0) > 0;
        const notice = hasOwnPasskeys
          ? '已重置当前管理员密码，所有登录已失效；网页端仍需使用 Passkey 登录（Emby 客户端可使用新密码）。'
          : passkeysLoaded
            ? '已重置当前管理员密码，所有登录已失效，请使用新密码重新登录。'
            : '已重置当前管理员密码，所有登录已失效；如已绑定 Passkey，网页端仍需使用 Passkey 登录，否则请使用新密码重新登录。';
        redirectToLoginCleanly(notice);
        return;
      }
      queryCache.invalidate('users');
      if (!mountedRef.current) return;
      setPendingConfirm(null);
      setSessionsByUser((prev) =>
        targetUser.id in prev ? { ...prev, [targetUser.id]: [] } : prev,
      );
      setPasswordResetNonce((n) => n + 1);
      const msg = `已重置「${targetUser.username}」的密码，其全部已登录设备已强制退出。`;
      setDrawerBanner({ tone: 'ok', text: msg });
      pushToast('ok', msg);
    } catch (err: unknown) {
      if (!mountedRef.current) return;
      const msg = err instanceof Error ? err.message : '重置密码失败。';
      pushToast('err', msg);
      setPendingConfirm(null);
    } finally {
      if (mountedRef.current) {
        setResettingPassword(false);
      }
    }
  }

  function handleSubmitResetPassword(targetUser: User, password: string) {
    const passkeysLoaded =
      targetUser.id in passkeysByUser && !(targetUser.id in passkeysErrorByUser);
    const targetHasPasskeys = passkeysLoaded && (passkeysByUser[targetUser.id]?.length ?? 0) > 0;

    if (targetUser.id === currentUserId) {
      setPendingConfirm({
        title: '重置当前管理员密码？',
        description: (
          <>
            重置当前账户 <strong translate="no">{targetUser.username}</strong>{' '}
            的密码会立即结束你的全部登录设备（包括当前浏览器管理端会话）
            {targetHasPasskeys
              ? '。由于当前账户已绑定 Passkey，退出后网页端仍需使用 Passkey 登录（除非先清除 Passkey），Emby 客户端可使用新密码登录。'
              : passkeysLoaded
                ? '，之后需要使用新密码重新登录。'
                : '。如果该账户已绑定 Passkey，退出后网页端仍需使用 Passkey 登录，否则请使用新密码重新登录。'}
          </>
        ),
        confirmLabel: '确认重置并退出',
        cancelLabel: '取消',
        variant: 'danger',
        onConfirm: () => void executeResetPassword(targetUser, password),
      });
      return;
    }

    setPendingConfirm({
      title: `重置「${targetUser.username}」的密码？`,
      description: (
        <>
          重置后，<strong translate="no">{targetUser.username}</strong>{' '}
          的所有已登录设备将被强制退出
          {targetHasPasskeys
            ? '。该账户已绑定 Passkey，网页端仍需使用 Passkey 登录（除非清除 Passkey），Emby 客户端可使用新密码登录。'
            : passkeysLoaded
              ? '，需要使用新密码重新登录。'
              : '。如该账户已绑定 Passkey，网页端仍需使用 Passkey 登录，否则使用新密码重新登录。'}
        </>
      ),
      confirmLabel: '确认重置密码',
      cancelLabel: '取消',
      variant: 'danger',
      onConfirm: () => void executeResetPassword(targetUser, password),
    });
  }

  const confirmBusy =
    togglingUserId !== null ||
    revokingSessionId !== null ||
    revokingManualSession ||
    savingPolicy ||
    resettingPassword ||
    clearingPasskeys;

  const filtersActive = hasActiveUserFilters(searchInput, roleFilter, statusFilter);
  const activeSegment = filtersToSegment(roleFilter, statusFilter);
  const editingSessions = editingUser ? (sessionsByUser[editingUser.id] ?? []) : [];
  const editingSessionsLoaded = Boolean(editingUser && editingUser.id in sessionsByUser);
  const editingPasskeys = editingUser ? (passkeysByUser[editingUser.id] ?? []) : [];
  const editingPasskeysLoaded = Boolean(editingUser && editingUser.id in passkeysByUser);
  const editingPasskeysError = editingUser ? (passkeysErrorByUser[editingUser.id] ?? null) : null;

  return (
    <section className="page">
      <header className="page-header">
        <div>
          <h1 className="page-title">用户</h1>
          <p className="page-subtitle">管理账户、访问权限与登录设备。</p>
        </div>
        <div className="page-actions">
          <button
            type="button"
            className="btn btn-primary"
            onClick={() => setCreateModalOpen(true)}
          >
            <AdminIcon name="plus" size={15} />
            添加用户
          </button>
          <button
            type="button"
            className="btn btn-ghost"
            onClick={() => void handleRefreshAll()}
            disabled={loading}
            aria-busy={loading}
          >
            <AdminIcon
              name="refresh"
              size={15}
              className={loading ? 'icon-spin' : undefined}
            />
            <span>刷新</span>
          </button>
        </div>
      </header>

      {loadError && (
        <div className="alert alert-err" role="alert">
          {loadError}
        </div>
      )}

      <UsersTablePanel
        users={users}
        libraries={libraries}
        currentUserId={currentUserId}
        loading={loading}
        searchInput={searchInput}
        activeSegment={activeSegment}
        pageSize={pageSize}
        pageIndex={pagination.pageIndex}
        hasMore={hasMore}
        hasFilters={filtersActive}
        editingUserId={editingUser?.id ?? null}
        selectedUserIds={selectedUserIds}
        batchBusy={Boolean(batchDisableState?.running)}
        onSearchInputChange={setSearchInput}
        onSegmentChange={handleSegmentChange}
        onPageSizeChange={handlePageSizeChange}
        onClearFilters={handleClearFilters}
        onFirstPage={() => {
          setPagination(initialUsersPaginationState());
          setSelectedUserIds([]);
        }}
        onPrevPage={() => {
          setPagination((prev) => retreatUsersPage(prev));
          setSelectedUserIds([]);
        }}
        onNextPage={() => {
          if (!hasMore || !nextCursor) {
            return;
          }
          setPagination((prev) => advanceUsersPage(prev, nextCursor));
          setSelectedUserIds([]);
        }}
        onToggleSelectUser={handleToggleSelectUser}
        onToggleSelectAllVisible={handleToggleSelectAllVisible}
        onClearSelection={() => setSelectedUserIds([])}
        onRequestBatchDisable={handleRequestBatchDisable}
        onOpenUserDetail={handleOpenUserDetail}
      />

      <p className="users-footnote">
        点击任意用户行可打开右侧详情抽屉，调整角色、媒体库访问权限、查看登录设备或重置密码。客户端登录 30 天后、管理端登录 24 小时后自动失效。
      </p>

      <UserCreatePanel
        open={createModalOpen}
        client={client}
        libraries={libraries}
        librariesError={librariesError}
        onUserCreated={(created) => {
          setCreateModalOpen(false);
          pushToast(
            'ok',
            created.role === 'admin'
              ? `已添加管理员「${created.username}」。`
              : `已添加用户「${created.username}」。`,
          );
          queryCache.invalidate('users');
        }}
        onError={(msg) => pushToast('err', msg)}
        onClose={() => setCreateModalOpen(false)}
      />

      <UserDetailDrawer
        user={editingUser}
        currentUserId={currentUserId}
        currentSessionId={currentSessionId}
        activeTab={drawerTab}
        onTabChange={handleDrawerTabChange}
        onClose={handleCloseDrawer}
        banner={drawerBanner}
        onDismissBanner={() => setDrawerBanner(null)}
        draft={policyDraft}
        setDraft={setPolicyDraft}
        libraries={libraries}
        librariesError={librariesError}
        policyFormError={policyFormError}
        savingPolicy={savingPolicy}
        onSubmitPolicy={handleSavePolicy}
        onDiscardPolicy={() => {
          if (editingUser) {
            setPolicyDraft(userToPolicyDraft(editingUser));
            setPolicyFormError(null);
          }
        }}
        togglingStatus={Boolean(editingUser && togglingUserId === editingUser.id)}
        onRequestDisableUser={(user) =>
          setPendingConfirm({
            title: `停用账户「${user.username}」？`,
            description: (
              <>
                停用 <strong translate="no">{user.username}</strong>{' '}
                将立即结束其全部有效登录并禁止再次登录。账户信息与观看记录会保留，后续可随时重新启用。
              </>
            ),
            confirmLabel: '确认停用',
            cancelLabel: '取消',
            variant: 'danger',
            onConfirm: () => void executeDisableUser(user),
          })
        }
        onRequestEnableUser={(user) =>
          setPendingConfirm({
            title: `重新启用账户「${user.username}」？`,
            description: (
              <>
                重新启用后，<strong translate="no">{user.username}</strong>{' '}
                将恢复正常登录与媒体访问权限。
              </>
            ),
            confirmLabel: '确认启用',
            cancelLabel: '取消',
            variant: 'primary',
            onConfirm: () => void handleEnableUser(user),
          })
        }
        sessions={editingSessions}
        sessionsLoaded={editingSessionsLoaded}
        loadingSessions={Boolean(editingUser && loadingSessionsUserId === editingUser.id)}
        revokingSessionId={revokingSessionId}
        revokingAllSessions={revokingAllSessions}
        manualRevokeBusy={revokingManualSession}
        manualRevokeResetNonce={manualRevokeResetNonce}
        onRefreshSessions={(uid) => void loadUserSessions(uid)}
        onRequestRevokeSession={(user, session) => {
          const isCurrent = currentSessionId !== null && session.id === currentSessionId;
          setPendingConfirm({
            title: isCurrent ? '退出当前登录设备？' : `退出会话 #${session.id}？`,
            description: (
              <>
                退出 <strong translate="no">{user.username}</strong> 在{' '}
                <strong>{session.client_name || '该设备'}</strong>{' '}
                的登录后，该设备需重新输入密码，正在进行的播放会随之中断。
                {isCurrent && ' 这是你当前正在使用的管理端登录，退出后需要重新登录。'}
              </>
            ),
            confirmLabel: isCurrent ? '退出并返回登录' : '确认退出',
            cancelLabel: '取消',
            variant: 'danger',
            onConfirm: () => void executeRevokeUserSession(user, session),
          });
        }}
        onRequestRevokeAllSessions={(user, userSessions) => {
          const includesCurrent =
            currentSessionId !== null && userSessions.some((s) => s.id === currentSessionId);
          setPendingConfirm({
            title: `退出「${user.username}」的全部登录？`,
            description: (
              <>
                将依次注销 <strong translate="no">{user.username}</strong> 的全部{' '}
                <strong>{userSessions.length}</strong> 个有效登录设备，正在进行的播放会随之中断。
                {includesCurrent &&
                  ' 其中包含你当前正在使用的管理端登录，完成后需要重新登录。'}
              </>
            ),
            confirmLabel: '退出全部登录',
            cancelLabel: '取消',
            variant: 'danger',
            onConfirm: () => void executeRevokeAllSessions(user, userSessions),
          });
        }}
        onRequestManualRevoke={(sessionId) =>
          setPendingConfirm({
            title: `注销会话 #${sessionId}？`,
            description: (
              <>
                注销会话 <code className="mono">#{sessionId}</code>{' '}
                将使对应客户端立即退出，并终止其正在进行的播放凭据。
              </>
            ),
            confirmLabel: '确认注销',
            cancelLabel: '取消',
            variant: 'danger',
            onConfirm: () => void executeManualRevokeSession(sessionId),
          })
        }
        passkeys={editingPasskeys}
        passkeysLoaded={editingPasskeysLoaded}
        passkeysError={editingPasskeysError}
        loadingPasskeys={Boolean(editingUser && loadingPasskeysUserId === editingUser.id)}
        clearingPasskeys={clearingPasskeys}
        onRefreshPasskeys={(uid) => void loadUserPasskeys(uid)}
        onRequestClearPasskeys={(user, userPasskeys) => {
          const isSelf = user.id === currentUserId;
          setPendingConfirm({
            title: isSelf ? '清除当前管理员的全部 Passkey？' : `清除「${user.username}」的全部 Passkey？`,
            description: (
              <>
                将删除 <strong translate="no">{user.username}</strong> 已绑定的全部{' '}
                <strong>{userPasskeys.length}</strong>{' '}
                个 Passkey，并立即结束该账户的全部已登录设备（使既有播放凭据失效）。清除后，该账户网页端将恢复使用密码登录。
                {isSelf && ' 这会同时退出当前管理端会话，之后需要使用密码重新登录。'}
              </>
            ),
            confirmLabel: isSelf ? '确认清除并退出' : '确认清除 Passkey',
            cancelLabel: '取消',
            variant: 'danger',
            onConfirm: () => void executeClearUserPasskeys(user),
          });
        }}
        resettingPassword={resettingPassword}
        passwordResetNonce={passwordResetNonce}
        onSubmitResetPassword={handleSubmitResetPassword}
      />

      <BatchDisableProgressModal
        state={batchDisableState}
        onStop={() => {
          batchStopRef.current = true;
        }}
        onClose={() => setBatchDisableState(null)}
      />

      <ConfirmDialog
        open={pendingConfirm !== null}
        title={pendingConfirm?.title ?? ''}
        description={pendingConfirm?.description ?? null}
        confirmLabel={pendingConfirm?.confirmLabel}
        cancelLabel={pendingConfirm?.cancelLabel ?? '取消'}
        variant={pendingConfirm?.variant ?? 'danger'}
        busy={confirmBusy}
        onConfirm={() => pendingConfirm?.onConfirm()}
        onCancel={() => setPendingConfirm(null)}
      />
    </section>
  );
}
