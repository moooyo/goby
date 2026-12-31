import type { Dispatch, FormEvent, SetStateAction } from 'react';
import type { LibrarySummary, PasskeySummary, User, UserSessionSummary } from '../../api/adminClient';
import { AdminIcon } from '../../components/AdminIcons';
import { SheetDrawer, type SheetDrawerTab } from '../../components/SheetDrawer';
import { UserEditPolicyPanel } from './UserEditPolicyPanel';
import { UserManualRevokePanel } from './UserManualRevokePanel';
import { UserResetPasswordPanel } from './UserResetPasswordPanel';
import {
  formatProtocolLabel,
  formatTimestamp,
  formatUserRoleLabel,
  hasPolicyDraftChanges,
} from './usersHelpers';
import type { PolicyDraft } from './usersHelpers';

export type UserDetailTab = 'permissions' | 'profile' | 'sessions' | 'password';

export interface DrawerBanner {
  tone: 'ok' | 'warn';
  text: string;
}

export interface UserDetailDrawerProps {
  user: User | null;
  currentUserId: number;
  currentSessionId: number | null;
  activeTab: UserDetailTab;
  onTabChange: (tab: UserDetailTab) => void;
  onClose: () => void;
  banner: DrawerBanner | null;
  onDismissBanner: () => void;

  // Tab 1: Permissions
  draft: PolicyDraft | null;
  setDraft: Dispatch<SetStateAction<PolicyDraft | null>>;
  libraries: LibrarySummary[];
  librariesError: string | null;
  policyFormError: string | null;
  savingPolicy: boolean;
  onSubmitPolicy: (event: FormEvent<HTMLFormElement>) => void;
  onDiscardPolicy: () => void;

  // Tab 2: Profile & status toggle
  togglingStatus: boolean;
  onRequestDisableUser: (user: User) => void;
  onRequestEnableUser: (user: User) => void;

  // Tab 3: Sessions
  sessions: UserSessionSummary[];
  sessionsLoaded: boolean;
  loadingSessions: boolean;
  revokingSessionId: number | null;
  revokingAllSessions: boolean;
  manualRevokeBusy: boolean;
  manualRevokeResetNonce: number;
  onRefreshSessions: (userId: number) => void;
  onRequestRevokeSession: (user: User, session: UserSessionSummary) => void;
  onRequestRevokeAllSessions: (user: User, sessions: UserSessionSummary[]) => void;
  onRequestManualRevoke: (sessionId: number) => void;

  // Tab 4: Password & Passkeys
  passkeys: PasskeySummary[];
  passkeysLoaded: boolean;
  passkeysError: string | null;
  loadingPasskeys: boolean;
  clearingPasskeys: boolean;
  onRefreshPasskeys: (userId: number) => void;
  onRequestClearPasskeys: (user: User, passkeys: PasskeySummary[]) => void;
  resettingPassword: boolean;
  passwordResetNonce: number;
  onSubmitResetPassword: (user: User, password: string) => void;
}

const POLICY_FORM_ID = 'users-drawer-policy-form';

export function UserDetailDrawer({
  user,
  currentUserId,
  currentSessionId,
  activeTab,
  onTabChange,
  onClose,
  banner,
  onDismissBanner,
  draft,
  setDraft,
  libraries,
  librariesError,
  policyFormError,
  savingPolicy,
  onSubmitPolicy,
  onDiscardPolicy,
  togglingStatus,
  onRequestDisableUser,
  onRequestEnableUser,
  sessions,
  sessionsLoaded,
  loadingSessions,
  revokingSessionId,
  revokingAllSessions,
  manualRevokeBusy,
  manualRevokeResetNonce,
  onRefreshSessions,
  onRequestRevokeSession,
  onRequestRevokeAllSessions,
  onRequestManualRevoke,
  passkeys,
  passkeysLoaded,
  passkeysError,
  loadingPasskeys,
  clearingPasskeys,
  onRefreshPasskeys,
  onRequestClearPasskeys,
  resettingPassword,
  passwordResetNonce,
  onSubmitResetPassword,
}: UserDetailDrawerProps) {
  const isCurrentUser = Boolean(user && user.id === currentUserId);
  const isDirty = Boolean(user && draft && hasPolicyDraftChanges(user, draft));
  const restrictedEmpty = Boolean(
    draft && draft.libraryAccessMode === 'restricted' && draft.allowedLibraryIds.length === 0,
  );

  const tabs: SheetDrawerTab[] = [
    { id: 'permissions', label: '权限' },
    { id: 'profile', label: '个人资料' },
    {
      id: 'sessions',
      label: '登录设备',
      badge:
        sessionsLoaded && sessions.length > 0 ? (
          <span className="users-tab-count">{sessions.length}</span>
        ) : undefined,
    },
    { id: 'password', label: '密码' },
  ];

  const subtitle = user ? (
    <div className="users-drawer-meta">
      <span className={`badge ${user.role === 'admin' ? 'badge-acc' : 'badge-neutral'}`}>
        {formatUserRoleLabel(user.role)}
      </span>
      <span className={`badge ${user.disabled ? 'badge-neutral' : 'badge-ok'}`}>
        {user.disabled ? '已停用' : '正常'}
      </span>
      {isCurrentUser && <span className="badge badge-acc">当前账户</span>}
    </div>
  ) : null;

  const footer =
    user && activeTab === 'permissions' && draft ? (
      <>
        <span className="sheet-footer-note">
          {isDirty ? (
            <>
              <span className="users-dirty-dot" aria-hidden="true" />
              <span>有未保存的更改</span>
            </>
          ) : (
            <span>当前权限已同步</span>
          )}
        </span>
        <button
          type="button"
          className="btn btn-ghost"
          disabled={!isDirty || savingPolicy}
          onClick={onDiscardPolicy}
        >
          放弃更改
        </button>
        <button
          type="submit"
          form={POLICY_FORM_ID}
          className="btn btn-primary"
          disabled={!isDirty || savingPolicy || restrictedEmpty}
        >
          {savingPolicy ? '保存中…' : '保存权限'}
        </button>
      </>
    ) : null;

  return (
    <SheetDrawer
      open={Boolean(user)}
      onClose={onClose}
      eyebrow="管理用户"
      title={user?.username ?? ''}
      subtitle={subtitle}
      width={560}
      tabs={tabs}
      activeTab={activeTab}
      onTabChange={(id) => onTabChange(id as UserDetailTab)}
      footer={footer}
    >
      {user && (
        <div className="users-drawer-content">
          {banner && (
            <div
              className={`alert ${banner.tone === 'ok' ? 'alert-ok' : 'alert-warn'} users-drawer-banner`}
              role="status"
            >
              <AdminIcon name={banner.tone === 'ok' ? 'check' : 'alert'} size={16} />
              <span className="users-drawer-banner-text">{banner.text}</span>
              <button
                type="button"
                className="users-banner-dismiss"
                aria-label="关闭提示"
                onClick={onDismissBanner}
              >
                <AdminIcon name="close" size={14} />
              </button>
            </div>
          )}

          {activeTab === 'permissions' && draft && (
            <UserEditPolicyPanel
              formId={POLICY_FORM_ID}
              user={user}
              isCurrentUser={isCurrentUser}
              draft={draft}
              setDraft={setDraft}
              libraries={libraries}
              librariesError={librariesError}
              formError={policyFormError}
              saving={savingPolicy}
              onSubmit={onSubmitPolicy}
            />
          )}

          {activeTab === 'profile' && (
            <div className="users-tab-stack">
              <dl className="users-kv">
                <div>
                  <dt>用户名</dt>
                  <dd>
                    <strong translate="no">{user.username}</strong>
                    {isCurrentUser && <span className="badge badge-acc">当前账户</span>}
                  </dd>
                </div>
                <div>
                  <dt>用户编号</dt>
                  <dd className="mono">#{user.id}</dd>
                </div>
                <div>
                  <dt>角色</dt>
                  <dd>
                    <span>{formatUserRoleLabel(user.role)}</span>
                    <button
                      type="button"
                      className="users-inline-link"
                      onClick={() => onTabChange('permissions')}
                    >
                      调整角色
                    </button>
                  </dd>
                </div>
                <div>
                  <dt>账户状态</dt>
                  <dd>
                    <span className={`badge ${user.disabled ? 'badge-neutral' : 'badge-ok'}`}>
                      {user.disabled ? '已停用' : '正常'}
                    </span>
                  </dd>
                </div>
                <div>
                  <dt>权限修订</dt>
                  <dd className="mono">第 {user.policy_version} 版</dd>
                </div>
                <div>
                  <dt>创建时间</dt>
                  <dd className="mono">{formatTimestamp(user.created_at)}</dd>
                </div>
                <div>
                  <dt>最近更新</dt>
                  <dd className="mono">{formatTimestamp(user.updated_at)}</dd>
                </div>
              </dl>

              <div className="users-status-card">
                <div className="users-status-card-copy">
                  <strong>{user.disabled ? '重新启用账户' : '停用账户'}</strong>
                  <small>
                    {user.disabled
                      ? '该账户目前已停用，无法登录或播放媒体。重新启用后即可恢复正常访问。'
                      : isCurrentUser
                        ? '不能停用当前正在使用的管理员账户。'
                        : '停用将立即结束此账户的全部登录并禁止再次登录。账户数据与观看记录会保留，可随时重新启用。'}
                  </small>
                </div>

                {user.disabled ? (
                  <button
                    type="button"
                    className="btn btn-primary btn-sm"
                    disabled={togglingStatus}
                    onClick={() => onRequestEnableUser(user)}
                  >
                    {togglingStatus ? '启用中…' : '重新启用'}
                  </button>
                ) : (
                  <button
                    type="button"
                    className="btn btn-danger btn-sm"
                    disabled={togglingStatus || isCurrentUser}
                    onClick={() => onRequestDisableUser(user)}
                  >
                    {togglingStatus ? '停用中…' : '停用账户'}
                  </button>
                )}
              </div>
            </div>
          )}

          {activeTab === 'sessions' && (
            <div className="users-tab-stack">
              <div className="users-sessions-toolbar">
                <span className="users-sessions-summary">
                  {loadingSessions && !sessionsLoaded
                    ? '正在读取登录设备…'
                    : sessions.length > 0
                      ? `共 ${sessions.length} 个有效登录`
                      : '没有有效登录'}
                </span>
                <div className="action-row">
                  <button
                    type="button"
                    className="btn btn-ghost btn-sm"
                    disabled={loadingSessions || revokingAllSessions}
                    aria-busy={loadingSessions}
                    onClick={() => onRefreshSessions(user.id)}
                  >
                    <AdminIcon
                      name="refresh"
                      size={14}
                      className={loadingSessions ? 'icon-spin' : undefined}
                    />
                    <span>刷新</span>
                  </button>
                  <button
                    type="button"
                    className="btn btn-danger btn-sm"
                    disabled={sessions.length === 0 || revokingAllSessions || loadingSessions}
                    onClick={() => onRequestRevokeAllSessions(user, sessions)}
                  >
                    <AdminIcon name="logout" size={14} />
                    {revokingAllSessions ? '退出中…' : '退出全部登录'}
                  </button>
                </div>
              </div>

              {loadingSessions && !sessionsLoaded ? (
                <div className="users-sessions-empty" role="status" aria-busy="true">
                  正在读取登录设备…
                </div>
              ) : sessions.length === 0 ? (
                <div className="users-sessions-empty">
                  <AdminIcon name="users" size={20} />
                  <p>
                    {user.disabled
                      ? '该账户已停用，无有效登录设备。'
                      : '当前没有已登录的设备。'}
                  </p>
                </div>
              ) : (
                <div className="users-session-list">
                  {sessions.map((sess) => {
                    const isCurrent = currentSessionId !== null && sess.id === currentSessionId;
                    const busy = revokingSessionId === sess.id || revokingAllSessions;
                    return (
                      <div key={sess.id} className="users-session-row">
                        <div className="users-session-main">
                          <div className="users-session-title-row">
                            <strong className="users-session-client">
                              {sess.client_name || '未知客户端'}
                            </strong>
                            <span className="badge badge-neutral">
                              {formatProtocolLabel(sess.protocol)}
                            </span>
                            {isCurrent && <span className="badge badge-acc">当前登录</span>}
                          </div>
                          <div className="users-session-meta">
                            <span>设备 {sess.device_id || '—'}</span>
                            <span>·</span>
                            <span>最近活动 {formatTimestamp(sess.last_seen_at)}</span>
                            <span>·</span>
                            <span>{formatTimestamp(sess.expires_at)} 失效</span>
                            <span>·</span>
                            <span className="mono">#{sess.id}</span>
                          </div>
                        </div>
                        <button
                          type="button"
                          className="btn btn-ghost btn-sm"
                          disabled={busy}
                          onClick={() => onRequestRevokeSession(user, sess)}
                        >
                          {revokingSessionId === sess.id ? '退出中…' : '退出'}
                        </button>
                      </div>
                    );
                  })}
                </div>
              )}

              <p className="field-help" style={{ margin: 0 }}>
                客户端登录 30 天后自动失效，管理端登录 24 小时后自动失效。退出登录后，该设备需要重新输入密码，正在进行的播放会随之中断。
              </p>

              <UserManualRevokePanel
                revoking={manualRevokeBusy}
                resetNonce={manualRevokeResetNonce}
                onRequestRevoke={onRequestManualRevoke}
              />
            </div>
          )}

          {activeTab === 'password' && (
            <div className="users-tab-stack">
              <div className="users-status-card">
                <div className="users-status-card-copy">
                  <strong>
                    Passkey 无密码登录
                    {passkeysLoaded && !passkeysError && passkeys.length > 0 && (
                      <span className="badge badge-acc" style={{ marginLeft: 8 }}>
                        已绑定 {passkeys.length} 个
                      </span>
                    )}
                    {passkeysLoaded && !passkeysError && passkeys.some((pk) => pk.clone_warning) && (
                      <span className="badge badge-warn" style={{ marginLeft: 6 }}>
                        检测到计数异常
                      </span>
                    )}
                  </strong>
                  <small>
                    {loadingPasskeys && !passkeysLoaded
                      ? '正在读取 Passkey 状态…'
                      : passkeysError || !passkeysLoaded
                        ? '无法读取 Passkey 状态，请点击右侧「刷新」重试。'
                        : passkeys.length > 0
                          ? `该用户已启用网页端无密码登录（${passkeys.map((pk) => pk.name).join('、')}）。如设备丢失或密钥异常无法登录，可清除全部 Passkey 以恢复网页密码登录。`
                          : '该用户尚未绑定 Passkey，当前网页端使用密码登录。'}
                  </small>
                </div>
                <div className="action-row">
                  <button
                    type="button"
                    className="btn btn-ghost btn-sm"
                    disabled={loadingPasskeys || clearingPasskeys}
                    aria-busy={loadingPasskeys}
                    onClick={() => onRefreshPasskeys(user.id)}
                  >
                    <AdminIcon
                      name="refresh"
                      size={14}
                      className={loadingPasskeys ? 'icon-spin' : undefined}
                    />
                    <span>刷新</span>
                  </button>
                  {passkeysLoaded && !passkeysError && passkeys.length > 0 && (
                    <button
                      type="button"
                      className="btn btn-danger btn-sm"
                      disabled={clearingPasskeys || loadingPasskeys}
                      onClick={() => onRequestClearPasskeys(user, passkeys)}
                    >
                      <AdminIcon name="key" size={14} />
                      {clearingPasskeys ? '清除中…' : '清除 Passkey'}
                    </button>
                  )}
                </div>
              </div>

              <UserResetPasswordPanel
                user={user}
                isCurrentUser={isCurrentUser}
                resetting={resettingPassword}
                resetNonce={passwordResetNonce}
                onSubmitPassword={onSubmitResetPassword}
              />
            </div>
          )}
        </div>
      )}
    </SheetDrawer>
  );
}
