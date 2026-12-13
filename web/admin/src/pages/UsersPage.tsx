import { Fragment, useCallback, useEffect, useRef, useState } from 'react';
import type { FormEvent } from 'react';
import {
  AdminApiError,
  BITRATE_PRESETS_MBPS,
  bpsToMbpsInput,
  formatBitrate,
  formatParentalRatingLabel,
  mbpsInputToBps,
  PARENTAL_RATING_PRESETS,
} from '../api/adminClient';
import type {
  AdminClient,
  AdminUser,
  CreateUserRequest,
  LibrarySummary,
  UpdateUserPolicyRequest,
  UserRole,
  UserSession,
} from '../api/adminClient';
import { ConfirmDialog } from '../components/ConfirmDialog';
import { useToast } from '../components/ToastStack';
import { buildUserPolicyUpdateRequest } from '../lib/adminHelpers';
import type { LibraryAccessMode } from '../lib/adminHelpers';

export interface UsersPageProps {
  client: AdminClient;
  currentUserId: number;
  onUnauthorized: () => void;
}

interface PolicyDraft {
  role: UserRole;
  maxBitrateMbps: string;
  maxActiveSessions: string;
  allowTranscode: boolean;
  allowDownload: boolean;
  maxParentalRating: string;
  blockedTags: string;
  libraryAccessMode: LibraryAccessMode;
  allowedLibraryIds: number[];
}

type PendingConfirm =
  | { kind: 'disable_user'; user: AdminUser }
  | { kind: 'revoke_user_session'; userId: number; username: string; sessionId: number }
  | { kind: 'revoke_manual_session'; sessionId: number }
  | { kind: 'self_demote'; user: AdminUser; req: UpdateUserPolicyRequest }
  | { kind: 'self_reset_password'; user: AdminUser; password: string };

function userToPolicyDraft(user: AdminUser): PolicyDraft {
  const allowedIds = [...(user.allowed_libraries ?? [])].sort((a, b) => a - b);
  return {
    role: user.role,
    maxBitrateMbps: bpsToMbpsInput(user.max_bitrate_bps ?? 0),
    maxActiveSessions: String(user.max_active_sessions ?? 0),
    allowTranscode: user.allow_transcode,
    allowDownload: user.allow_download,
    maxParentalRating:
      user.max_parental_rating !== undefined && user.max_parental_rating !== null
        ? String(user.max_parental_rating)
        : '',
    blockedTags: (user.blocked_tags ?? []).join(', '),
    libraryAccessMode: allowedIds.length > 0 ? 'restricted' : 'all',
    allowedLibraryIds: allowedIds,
  };
}

function parseCsvStrings(raw: string): string[] {
  return raw
    .split(',')
    .map((part) => part.trim())
    .filter((part) => part.length > 0);
}

function toggleLibraryId(selected: number[], libraryId: number): number[] {
  if (selected.includes(libraryId)) {
    return selected.filter((id) => id !== libraryId);
  }
  return [...selected, libraryId].sort((a, b) => a - b);
}

function formatTimestamp(iso: string): string {
  if (!iso) {
    return '—';
  }
  const parsed = Date.parse(iso);
  if (!Number.isFinite(parsed)) {
    return iso;
  }
  return new Date(parsed).toLocaleString();
}

function ratingPresetValue(raw: string): string {
  const trimmed = raw.trim();
  if (PARENTAL_RATING_PRESETS.some((p) => p.value === trimmed)) {
    return trimmed;
  }
  return '__custom__';
}

export function UsersPage({ client, currentUserId, onUnauthorized }: UsersPageProps) {
  const { pushToast } = useToast();
  const [users, setUsers] = useState<AdminUser[]>([]);
  const [libraries, setLibraries] = useState<LibrarySummary[]>([]);
  const [librariesError, setLibrariesError] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);

  // Create user form state
  const [newUsername, setNewUsername] = useState('');
  const [newPassword, setNewPassword] = useState('');
  const [newRole, setNewRole] = useState<UserRole>('user');
  const [newMaxBitrateMbps, setNewMaxBitrateMbps] = useState('');
  const [newMaxActiveSessions, setNewMaxActiveSessions] = useState('0');
  const [newAllowTranscode, setNewAllowTranscode] = useState(true);
  const [newAllowDownload, setNewAllowDownload] = useState(false);
  const [newMaxParentalRating, setNewMaxParentalRating] = useState('');
  const [newBlockedTags, setNewBlockedTags] = useState('');
  const [newLibraryAccessMode, setNewLibraryAccessMode] = useState<LibraryAccessMode>('all');
  const [newAllowedLibraryIds, setNewAllowedLibraryIds] = useState<number[]>([]);
  const [creating, setCreating] = useState(false);

  // Selected user policy editor
  const [editingUser, setEditingUser] = useState<AdminUser | null>(null);
  const [policyDraft, setPolicyDraft] = useState<PolicyDraft | null>(null);
  const [savingPolicy, setSavingPolicy] = useState(false);
  const [editPanelFocusNonce, setEditPanelFocusNonce] = useState(0);
  const editPolicyPanelRef = useRef<HTMLDivElement | null>(null);
  const editRoleSelectRef = useRef<HTMLSelectElement | null>(null);

  // Reset password inline form
  const [resetPasswordUser, setResetPasswordUser] = useState<AdminUser | null>(null);
  const [resetPasswordValue, setResetPasswordValue] = useState('');
  const [resetPasswordConfirm, setResetPasswordConfirm] = useState('');
  const [resettingPassword, setResettingPassword] = useState(false);
  const [resetPanelFocusNonce, setResetPanelFocusNonce] = useState(0);
  const resetPasswordPanelRef = useRef<HTMLDivElement | null>(null);
  const resetPasswordInputRef = useRef<HTMLInputElement | null>(null);

  // Per-user active sessions expandable panel
  const [expandedSessionsUserId, setExpandedSessionsUserId] = useState<number | null>(null);
  const [sessionsByUser, setSessionsByUser] = useState<Record<number, UserSession[]>>({});
  const [loadingSessionsUserId, setLoadingSessionsUserId] = useState<number | null>(null);
  const [revokingSessionId, setRevokingSessionId] = useState<number | null>(null);

  // Status toggle busy indicator
  const [togglingUserId, setTogglingUserId] = useState<number | null>(null);

  // Manual revoke session fallback form
  const [sessionIdInput, setSessionIdInput] = useState('');
  const [revokingSession, setRevokingSession] = useState(false);

  // Unified destructive confirmation dialog
  const [pendingConfirm, setPendingConfirm] = useState<PendingConfirm | null>(null);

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

  // Smoothly scroll below-table Edit Policy panel into view and focus its first control.
  useEffect(() => {
    if (!editingUser || editPanelFocusNonce === 0) {
      return;
    }
    editPolicyPanelRef.current?.scrollIntoView({ behavior: 'smooth', block: 'nearest' });
    editRoleSelectRef.current?.focus({ preventScroll: true });
  }, [editingUser, editPanelFocusNonce]);

  // Smoothly scroll below-table Reset Password panel into view and focus its first control.
  useEffect(() => {
    if (!resetPasswordUser || resetPanelFocusNonce === 0) {
      return;
    }
    resetPasswordPanelRef.current?.scrollIntoView({ behavior: 'smooth', block: 'nearest' });
    resetPasswordInputRef.current?.focus({ preventScroll: true });
  }, [resetPasswordUser, resetPanelFocusNonce]);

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
        setError(msg);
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
    setError(null);
    setNotice(null);
    try {
      await client.revokeSession(sessionId);
      setSessionsByUser((prev) => ({
        ...prev,
        [userId]: (prev[userId] ?? []).filter((s) => s.id !== sessionId),
      }));
      const msg = `Revoked session #${sessionId} and broadcast ticket invalidation.`;
      setNotice(msg);
      pushToast('ok', msg);
      setPendingConfirm(null);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to revoke session.';
      setError(msg);
      pushToast('err', msg);
      setPendingConfirm(null);
    } finally {
      setRevokingSessionId(null);
    }
  }

  async function handleCreateUser(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    setError(null);
    setNotice(null);

    const maxBitrate = mbpsInputToBps(newMaxBitrateMbps);
    const maxSessions = Number.parseInt(newMaxActiveSessions.trim() || '0', 10);
    if (maxBitrate === null) {
      setError('Max bitrate (Mbps) must be a valid non-negative number (or blank for unlimited).');
      return;
    }
    if (!Number.isFinite(maxSessions) || maxSessions < 0) {
      setError('Max active sessions must be a non-negative integer.');
      return;
    }

    if (newLibraryAccessMode === 'restricted' && newAllowedLibraryIds.length === 0) {
      setError(
        'Select at least one library when restricting library access, or choose "All libraries (unrestricted)".',
      );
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
      allowed_libraries: newLibraryAccessMode === 'all' ? [] : newAllowedLibraryIds,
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
      setNewMaxBitrateMbps('');
      setNewBlockedTags('');
      setNewMaxParentalRating('');
      setNewLibraryAccessMode('all');
      setNewAllowedLibraryIds([]);
      const msg = `Created user "${created.username}" (ID #${created.id}).`;
      setNotice(msg);
      pushToast('ok', msg);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to create user.';
      setError(msg);
      pushToast('err', msg);
    } finally {
      setCreating(false);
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
    setResetPasswordValue('');
    setResetPasswordConfirm('');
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
      // Clear cached active sessions for this user because password reset revokes all sessions.
      setSessionsByUser((prev) => {
        if (!(targetUser.id in prev)) {
          return prev;
        }
        return { ...prev, [targetUser.id]: [] };
      });
      setPendingConfirm(null);
      const msg = `Reset password for "${targetUser.username}" (#${targetUser.id}) and revoked all active sessions.`;
      setNotice(msg);
      pushToast('ok', msg);
      setResetPasswordUser(null);
      setResetPasswordValue('');
      setResetPasswordConfirm('');
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to reset user password.';
      setError(msg);
      pushToast('err', msg);
      setPendingConfirm(null);
    } finally {
      setResettingPassword(false);
    }
  }

  async function handleResetPassword(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!resetPasswordUser) {
      return;
    }
    if (resetPasswordValue.length < 8) {
      setError('New password must be at least 8 characters.');
      return;
    }
    if (resetPasswordValue !== resetPasswordConfirm) {
      setError('Password confirmation does not match.');
      return;
    }

    if (resetPasswordUser.id === currentUserId) {
      setPendingConfirm({
        kind: 'self_reset_password',
        user: resetPasswordUser,
        password: resetPasswordValue,
      });
      return;
    }

    await executeResetPassword(resetPasswordUser, resetPasswordValue);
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
      const msg = `Updated RBAC policy for "${updated.username}" (policy_version=${updated.policy_version}).`;
      setNotice(msg);
      pushToast('ok', msg);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to update user policy.';
      setError(msg);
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
      setUsers((prev) =>
        prev.map((u) => (u.id === user.id ? { ...u, disabled: true } : u)),
      );
      if (editingUser?.id === user.id) {
        setEditingUser((prev) => (prev ? { ...prev, disabled: true } : prev));
      }
      setPendingConfirm(null);
      const msg = `Disabled user "${user.username}" (#${user.id}) and broadcast cross-node revocation.`;
      setNotice(msg);
      pushToast('ok', msg);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to disable user.';
      setError(msg);
      pushToast('err', msg);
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
      setUsers((prev) =>
        prev.map((u) => (u.id === user.id ? { ...u, disabled: false } : u)),
      );
      if (editingUser?.id === user.id) {
        setEditingUser((prev) => (prev ? { ...prev, disabled: false } : prev));
      }
      const msg = `Re-enabled user "${user.username}" (#${user.id}).`;
      setNotice(msg);
      pushToast('ok', msg);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to re-enable user.';
      setError(msg);
      pushToast('err', msg);
    } finally {
      setTogglingUserId(null);
    }
  }

  function handleRequestManualRevoke(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const sessionId = Number.parseInt(sessionIdInput.trim(), 10);
    if (!Number.isSafeInteger(sessionId) || sessionId <= 0) {
      setError('Enter a valid positive integer session ID.');
      return;
    }
    setPendingConfirm({ kind: 'revoke_manual_session', sessionId });
  }

  async function executeManualRevokeSession(sessionId: number) {
    setRevokingSession(true);
    setError(null);
    setNotice(null);
    try {
      await client.revokeSession(sessionId);
      setSessionIdInput('');
      setSessionsByUser((prev) => {
        const next: Record<number, UserSession[]> = {};
        for (const [uid, list] of Object.entries(prev)) {
          next[Number(uid)] = list.filter((s) => s.id !== sessionId);
        }
        return next;
      });
      setPendingConfirm(null);
      const msg = `Revoked session #${sessionId} and broadcast ticket invalidation.`;
      setNotice(msg);
      pushToast('ok', msg);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to revoke session.';
      setError(msg);
      pushToast('err', msg);
      setPendingConfirm(null);
    } finally {
      setRevokingSession(false);
    }
  }

  function renderBitrateField(
    inputId: string,
    valueMbps: string,
    onChange: (next: string) => void,
  ) {
    const previewBps = mbpsInputToBps(valueMbps);
    return (
      <div className="field">
        <label htmlFor={inputId}>
          Max Bitrate (Mbps)
          <span className="muted-mono" style={{ marginLeft: 6 }}>
            {previewBps !== null ? `· ${formatBitrate(previewBps)}` : '· invalid'}
          </span>
        </label>
        <input
          id={inputId}
          type="number"
          min={0}
          step="0.5"
          placeholder="Unlimited"
          value={valueMbps}
          onChange={(e) => onChange(e.target.value)}
        />
        <div className="preset-row" role="group" aria-label="Bitrate presets">
          {BITRATE_PRESETS_MBPS.map((preset) => {
            const active =
              (preset.mbps === '' && (valueMbps.trim() === '' || valueMbps.trim() === '0')) ||
              valueMbps.trim() === preset.mbps;
            return (
              <button
                key={preset.label}
                type="button"
                className={`preset-btn${active ? ' is-active' : ''}`}
                onClick={() => onChange(preset.mbps)}
              >
                {preset.label}
              </button>
            );
          })}
        </div>
      </div>
    );
  }

  function renderParentalField(
    inputId: string,
    selectId: string,
    value: string,
    disabled: boolean,
    onChange: (next: string) => void,
  ) {
    const selectedPreset = ratingPresetValue(value);
    return (
      <div className="field">
        <label htmlFor={inputId}>Max Parental Rating</label>
        <div className="parental-input-row">
          <select
            id={selectId}
            aria-label="Parental rating preset"
            disabled={disabled}
            value={selectedPreset}
            onChange={(e) => {
              const v = e.target.value;
              if (v !== '__custom__') {
                onChange(v);
              }
            }}
          >
            {PARENTAL_RATING_PRESETS.map((p) => (
              <option key={p.label} value={p.value}>
                {p.label}
              </option>
            ))}
            <option value="__custom__">Custom score...</option>
          </select>
          <input
            id={inputId}
            type="number"
            min={0}
            max={100}
            step={1}
            placeholder="Any"
            disabled={disabled}
            value={value}
            onChange={(e) => onChange(e.target.value)}
          />
        </div>
        <span className="muted-mono">
          Scale: 0=G · 7=TV-Y7 · 10=PG · 13=PG-13 · 14=TV-14 · 17=R · 18=NC-17
        </span>
      </div>
    );
  }

  function renderLibraryPicker(
    prefixId: string,
    mode: LibraryAccessMode,
    selectedIds: number[],
    onModeChange: (nextMode: LibraryAccessMode) => void,
    onIdsChange: (nextIds: number[]) => void,
  ) {
    const allIds = libraries.map((lib) => lib.id).sort((a, b) => a - b);
    const unknownIds = selectedIds.filter((id) => !libraries.some((lib) => lib.id === id));

    return (
      <div className="field field-wide">
        <div className="picker-header">
          <span className="field-group-label">
            Allowed Libraries (
            {mode === 'all'
              ? 'All libraries (unrestricted)'
              : `${selectedIds.length} selected`}
            )
          </span>
          {mode === 'restricted' && libraries.length > 0 && (
            <div className="action-row">
              <button
                type="button"
                className="btn btn-ghost btn-sm"
                onClick={() => onIdsChange(allIds)}
              >
                Select All
              </button>
              <button
                type="button"
                className="btn btn-ghost btn-sm"
                onClick={() => {
                  onModeChange('all');
                  onIdsChange([]);
                }}
              >
                Allow All Libraries
              </button>
            </div>
          )}
        </div>

        <div
          className="checkbox-group"
          role="radiogroup"
          aria-label="Allowed libraries access mode"
        >
          <label className="checkbox-row" htmlFor={`${prefixId}-lib-mode-all`}>
            <input
              id={`${prefixId}-lib-mode-all`}
              type="radio"
              name={`${prefixId}-lib-access-mode`}
              checked={mode === 'all'}
              onChange={() => {
                onModeChange('all');
                onIdsChange([]);
              }}
            />
            <span>All libraries (unrestricted)</span>
          </label>
          <label className="checkbox-row" htmlFor={`${prefixId}-lib-mode-restricted`}>
            <input
              id={`${prefixId}-lib-mode-restricted`}
              type="radio"
              name={`${prefixId}-lib-access-mode`}
              checked={mode === 'restricted'}
              onChange={() => onModeChange('restricted')}
            />
            <span>Restrict to selected libraries</span>
          </label>
        </div>

        {mode === 'all' ? (
          <div className="muted-mono">
            This user has unrestricted access to all current and future libraries.
          </div>
        ) : librariesError ? (
          <div className="alert alert-warn" role="alert">
            Unable to load libraries ({librariesError}). Refresh the page to configure library
            grants.
          </div>
        ) : libraries.length === 0 ? (
          <div className="muted-mono">
            No libraries configured yet. Create a library in the Libraries tab or choose &ldquo;All
            libraries (unrestricted)&rdquo;.
          </div>
        ) : (
          <>
            <div className="library-picker-grid">
              {libraries.map((lib) => {
                const checked = selectedIds.includes(lib.id);
                const inputId = `${prefixId}-lib-${lib.id}`;
                return (
                  <label
                    key={lib.id}
                    htmlFor={inputId}
                    className={`library-picker-item${checked ? ' is-checked' : ''}`}
                  >
                    <input
                      id={inputId}
                      type="checkbox"
                      checked={checked}
                      onChange={() => onIdsChange(toggleLibraryId(selectedIds, lib.id))}
                    />
                    <span className="library-picker-name">{lib.name}</span>
                    <span className="badge badge-acc">{lib.kind}</span>
                    <span className="muted-mono">#{lib.id}</span>
                  </label>
                );
              })}
              {unknownIds.map((id) => {
                const inputId = `${prefixId}-lib-${id}`;
                return (
                  <label key={id} htmlFor={inputId} className="library-picker-item is-checked">
                    <input
                      id={inputId}
                      type="checkbox"
                      checked
                      onChange={() => onIdsChange(toggleLibraryId(selectedIds, id))}
                    />
                    <span className="library-picker-name">Library #{id}</span>
                    <span className="badge badge-neutral">unlisted</span>
                  </label>
                );
              })}
            </div>
            {selectedIds.length === 0 && (
              <div className="field-error" role="alert">
                Select at least one library, or switch to &ldquo;All libraries (unrestricted)&rdquo;.
              </div>
            )}
          </>
        )}
      </div>
    );
  }

  function renderUserLibrariesCell(user: AdminUser) {
    const allowed = user.allowed_libraries ?? [];
    if (allowed.length === 0) {
      return <span className="badge badge-ok">All</span>;
    }
    const resolvedNames = allowed.map((id) => {
      const lib = libraries.find((entry) => entry.id === id);
      return lib ? lib.name : `#${id}`;
    });
    const label =
      allowed.length === 1
        ? resolvedNames[0]
        : `${allowed.length} libraries`;
    return (
      <span className="badge badge-acc" title={resolvedNames.join(', ')}>
        {label}
      </span>
    );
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
            Manage normalized RBAC user policies, account status, password resets, and immediate cross-node session revocations.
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

      {error && <div className="alert alert-err" role="alert">{error}</div>}
      {notice && <div className="alert alert-ok" role="status">{notice}</div>}

      <div className="panel">
        <div className="panel-header">
          <div>
            <h2 className="panel-title">Managed Users ({users.length})</h2>
            <p className="panel-subtitle">
              Edit RBAC policies, inspect active sessions, reset passwords, or disable/re-enable accounts.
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
                          editingUser?.id === user.id || resetPasswordUser?.id === user.id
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
                        <td>{renderUserLibrariesCell(user)}</td>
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
                              onClick={() => startEditPolicy(user)}
                            >
                              Edit Policy
                            </button>
                            <button
                              type="button"
                              className="btn btn-ghost btn-sm"
                              aria-expanded={sessionsExpanded}
                              onClick={() => toggleSessionsPanel(user.id)}
                            >
                              {sessionsExpanded ? 'Hide Sessions' : 'Sessions'}
                            </button>
                            <button
                              type="button"
                              className="btn btn-ghost btn-sm"
                              onClick={() => startResetPassword(user)}
                            >
                              Reset Password
                            </button>
                            {user.disabled ? (
                              <button
                                type="button"
                                className="btn btn-primary btn-sm"
                                disabled={statusBusy}
                                onClick={() => void handleEnableUser(user)}
                              >
                                {statusBusy ? 'Enabling...' : 'Re-enable'}
                              </button>
                            ) : (
                              <button
                                type="button"
                                className="btn btn-danger btn-sm"
                                disabled={statusBusy || user.id === currentUserId}
                                onClick={() => setPendingConfirm({ kind: 'disable_user', user })}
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
                                  onClick={() => void loadUserSessions(user.id)}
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
                                            <td className="mono">{formatTimestamp(sess.last_seen_at)}</td>
                                            <td className="mono">{formatTimestamp(sess.expires_at)}</td>
                                            <td>
                                              <button
                                                type="button"
                                                className="btn btn-danger btn-sm"
                                                disabled={revoking}
                                                onClick={() =>
                                                  setPendingConfirm({
                                                    kind: 'revoke_user_session',
                                                    userId: user.id,
                                                    username: user.username,
                                                    sessionId: sess.id,
                                                  })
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

      {resetPasswordUser && (
        <div ref={resetPasswordPanelRef} className="panel panel-highlight">
          <div className="panel-header">
            <div>
              <h2 className="panel-title">
                Reset Password: {resetPasswordUser.username} (#{resetPasswordUser.id})
              </h2>
              <p className="panel-subtitle">
                Calls <code>POST /admin/v1/users/{resetPasswordUser.id}/password</code>. Resetting
                a password immediately revokes all active sessions for this user across the cluster.
              </p>
            </div>
            <button
              type="button"
              className="btn btn-ghost btn-sm"
              onClick={() => {
                setResetPasswordUser(null);
                setResetPasswordValue('');
                setResetPasswordConfirm('');
              }}
            >
              Close
            </button>
          </div>

          {resetPasswordUser.id === currentUserId && (
            <div className="alert alert-warn" role="status">
              You are resetting your own administrator password. All of your active sessions
              (including this browser session) will be revoked immediately.
            </div>
          )}

          <form className="form-grid" onSubmit={handleResetPassword}>
            <div className="field">
              <label htmlFor="reset-password-input">New Password (min 8 chars)</label>
              <input
                ref={resetPasswordInputRef}
                id="reset-password-input"
                type="password"
                autoComplete="new-password"
                minLength={8}
                value={resetPasswordValue}
                onChange={(e) => setResetPasswordValue(e.target.value)}
                required
              />
            </div>

            <div className="field">
              <label htmlFor="reset-password-confirm">Confirm New Password</label>
              <input
                id="reset-password-confirm"
                type="password"
                autoComplete="new-password"
                minLength={8}
                value={resetPasswordConfirm}
                onChange={(e) => setResetPasswordConfirm(e.target.value)}
                required
              />
            </div>

            <div className="form-actions field-wide">
              <button type="submit" className="btn btn-primary" disabled={resettingPassword}>
                {resettingPassword ? 'Resetting Password...' : 'Set New Password'}
              </button>
            </div>
          </form>
        </div>
      )}

      {editingUser && policyDraft && (
        <div ref={editPolicyPanelRef} className="panel panel-highlight">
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
                ref={editRoleSelectRef}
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

            {renderBitrateField('edit-max-bitrate', policyDraft.maxBitrateMbps, (next) =>
              setPolicyDraft({ ...policyDraft, maxBitrateMbps: next }),
            )}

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

            {renderParentalField(
              'edit-parental',
              'edit-parental-preset',
              policyDraft.maxParentalRating,
              false,
              (next) => setPolicyDraft({ ...policyDraft, maxParentalRating: next }),
            )}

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

            {renderLibraryPicker(
              'edit',
              policyDraft.libraryAccessMode,
              policyDraft.allowedLibraryIds,
              (nextMode) =>
                setPolicyDraft((prev) =>
                  prev ? { ...prev, libraryAccessMode: nextMode } : prev,
                ),
              (nextIds) =>
                setPolicyDraft((prev) =>
                  prev ? { ...prev, allowedLibraryIds: nextIds } : prev,
                ),
            )}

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
            </div>

            <div className="form-actions field-wide">
              <button
                type="submit"
                className="btn btn-primary"
                disabled={
                  savingPolicy ||
                  (policyDraft.libraryAccessMode === 'restricted' &&
                    policyDraft.allowedLibraryIds.length === 0)
                }
              >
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
                autoComplete="new-password"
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

            {renderBitrateField('create-bitrate', newMaxBitrateMbps, setNewMaxBitrateMbps)}

            <div className="field">
              <label htmlFor="create-sessions">Max Active Sessions (0 = unlimited)</label>
              <input
                id="create-sessions"
                type="number"
                min={0}
                step={1}
                value={newMaxActiveSessions}
                onChange={(e) => setNewMaxActiveSessions(e.target.value)}
              />
            </div>

            {renderParentalField(
              'create-parental',
              'create-parental-preset',
              newMaxParentalRating,
              false,
              setNewMaxParentalRating,
            )}

            <div className="field field-wide">
              <label htmlFor="create-tags">Blocked Tags (comma-separated)</label>
              <input
                id="create-tags"
                type="text"
                placeholder="gore, spoiler"
                value={newBlockedTags}
                onChange={(e) => setNewBlockedTags(e.target.value)}
              />
            </div>

            {renderLibraryPicker(
              'create',
              newLibraryAccessMode,
              newAllowedLibraryIds,
              setNewLibraryAccessMode,
              setNewAllowedLibraryIds,
            )}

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
              <button
                type="submit"
                className="btn btn-primary"
                disabled={
                  creating ||
                  (newLibraryAccessMode === 'restricted' && newAllowedLibraryIds.length === 0)
                }
              >
                {creating ? 'Creating...' : 'Create User'}
              </button>
            </div>
          </form>
        </div>

        <div className="panel">
          <div className="panel-header">
            <div>
              <h2 className="panel-title">Revoke Session by ID</h2>
              <p className="panel-subtitle">
                Manual fallback for <code>DELETE /admin/v1/sessions/&#123;id&#125;</code>. Use the per-user Sessions panel above for one-click revocation.
              </p>
            </div>
          </div>

          <form className="form-stack" onSubmit={handleRequestManualRevoke}>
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

      <ConfirmDialog
        open={pendingConfirm !== null}
        title={
          pendingConfirm?.kind === 'disable_user'
            ? `Disable User "${pendingConfirm.user.username}"?`
            : pendingConfirm?.kind === 'revoke_user_session'
              ? `Revoke Session #${pendingConfirm.sessionId}?`
              : pendingConfirm?.kind === 'revoke_manual_session'
                ? `Revoke Session #${pendingConfirm.sessionId}?`
                : pendingConfirm?.kind === 'self_demote'
                  ? 'Demote Your Own Administrator Account?'
                  : pendingConfirm?.kind === 'self_reset_password'
                    ? 'Reset Your Own Administrator Password?'
                    : ''
        }
        description={
          pendingConfirm?.kind === 'disable_user' ? (
            <>
              Disabling <strong>{pendingConfirm.user.username}</strong> (
              <code>#{pendingConfirm.user.id}</code>) immediately invalidates all active sessions
              and broadcasts cross-node ticket revocation.
            </>
          ) : pendingConfirm?.kind === 'revoke_user_session' ? (
            <>
              Revoking session <code>#{pendingConfirm.sessionId}</code> for{' '}
              <strong>{pendingConfirm.username}</strong> signs out that client and invalidates its
              active playback tickets across the cluster.
            </>
          ) : pendingConfirm?.kind === 'revoke_manual_session' ? (
            <>
              Revoking session <code>#{pendingConfirm.sessionId}</code> signs out the associated
              client and broadcasts cross-node ticket invalidation.
            </>
          ) : pendingConfirm?.kind === 'self_demote' ? (
            <>
              Changing your own account (<strong>{pendingConfirm.user.username}</strong>) from{' '}
              <code>admin</code> to <code>user</code> will immediately remove your administrator
              privileges for subsequent <code>/admin/v1</code> requests.
            </>
          ) : pendingConfirm?.kind === 'self_reset_password' ? (
            <>
              Resetting your own password (<strong>{pendingConfirm.user.username}</strong>)
              immediately revokes all of your active sessions across the cluster, including this
              administration session. You will need to sign in again with the new password.
            </>
          ) : null
        }
        confirmLabel={
          pendingConfirm?.kind === 'disable_user'
            ? 'Disable User'
            : pendingConfirm?.kind === 'self_demote'
              ? 'Demote Self'
              : pendingConfirm?.kind === 'self_reset_password'
                ? 'Reset Own Password'
                : 'Revoke Session'
        }
        variant="danger"
        busy={confirmBusy}
        onConfirm={() => {
          if (!pendingConfirm) {
            return;
          }
          if (pendingConfirm.kind === 'disable_user') {
            void executeDisableUser(pendingConfirm.user);
          } else if (pendingConfirm.kind === 'revoke_user_session') {
            void executeRevokeUserSession(pendingConfirm.userId, pendingConfirm.sessionId);
          } else if (pendingConfirm.kind === 'revoke_manual_session') {
            void executeManualRevokeSession(pendingConfirm.sessionId);
          } else if (pendingConfirm.kind === 'self_demote') {
            void executeSavePolicy(pendingConfirm.user, pendingConfirm.req);
          } else if (pendingConfirm.kind === 'self_reset_password') {
            void executeResetPassword(pendingConfirm.user, pendingConfirm.password);
          }
        }}
        onCancel={() => setPendingConfirm(null)}
      />
    </section>
  );
}
