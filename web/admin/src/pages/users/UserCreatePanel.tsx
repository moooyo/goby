import { useCallback, useEffect, useId, useRef, useState } from 'react';
import type { FormEvent } from 'react';
import { useModalFocusTrap } from '@goby/shared/modalFocusTrap';
import { mbpsInputToBps } from '../../lib/presets';
import type {
  AdminClient,
  CreateUserRequest,
  LibrarySummary,
  User,
  UserRole,
} from '../../api/adminClient';
import type { LibraryAccessMode } from '../../lib/adminHelpers';
import { AdminIcon } from '../../components/AdminIcons';
import {
  BitrateField,
  LibraryAccessPicker,
  ParentalRatingField,
  RoleChoiceCards,
} from './UserPolicyFields';
import { parseCsvStrings } from './usersHelpers';

export interface UserCreatePanelProps {
  open: boolean;
  client: AdminClient;
  libraries: LibrarySummary[];
  librariesError: string | null;
  onUserCreated: (user: User) => void;
  onError: (message: string) => void;
  onClose: () => void;
}

export function UserCreatePanel({
  open,
  client,
  libraries,
  librariesError,
  onUserCreated,
  onError,
  onClose,
}: UserCreatePanelProps) {
  const titleId = useId();
  const modalRef = useRef<HTMLDivElement | null>(null);
  const usernameInputRef = useRef<HTMLInputElement | null>(null);

  const [newUsername, setNewUsername] = useState('');
  const [newPassword, setNewPassword] = useState('');
  const [showPassword, setShowPassword] = useState(false);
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
  const [formError, setFormError] = useState<string | null>(null);

  const handleClose = useCallback(() => {
    if (!creating) {
      onClose();
    }
  }, [creating, onClose]);

  useModalFocusTrap({
    active: open,
    containerRef: modalRef,
    initialFocusRef: usernameInputRef,
    onEscape: handleClose,
  });

  useEffect(() => {
    if (!open) {
      return undefined;
    }
    setFormError(null);
    setShowPassword(false);
    const prevOverflow = document.body.style.overflow;
    document.body.style.overflow = 'hidden';
    return () => {
      document.body.style.overflow = prevOverflow;
    };
  }, [open]);

  if (!open) {
    return null;
  }

  async function handleCreateUser(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    setFormError(null);

    const trimmedName = newUsername.trim();
    if (!trimmedName) {
      setFormError('请输入用户名。');
      return;
    }
    if (newPassword.length < 8) {
      setFormError('密码至少需要 8 个字符。');
      return;
    }
    if (new TextEncoder().encode(newPassword).length > 72) {
      setFormError('密码长度不能超过 72 个 UTF-8 字节。');
      return;
    }

    const maxBitrate = mbpsInputToBps(newMaxBitrateMbps);
    const maxSessions = Number.parseInt(newMaxActiveSessions.trim() || '0', 10);
    if (maxBitrate === null) {
      setFormError('最大码率必须为非负数字（留空表示不限制）。');
      return;
    }
    if (!Number.isFinite(maxSessions) || maxSessions < 0) {
      setFormError('同时在线会话上限必须为非负整数。');
      return;
    }
    if (newLibraryAccessMode === 'restricted' && newAllowedLibraryIds.length === 0) {
      setFormError('限制访问范围时请至少选择一个媒体库，或切换为「全部媒体库」。');
      return;
    }

    const req: CreateUserRequest = {
      username: trimmedName,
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
        setFormError('最高分级必须为非负整数。');
        return;
      }
      req.max_parental_rating = parsedRating;
    }

    setCreating(true);
    try {
      const created = await client.createUser(req);
      setNewUsername('');
      setNewPassword('');
      setNewRole('user');
      setNewMaxBitrateMbps('');
      setNewMaxActiveSessions('0');
      setNewAllowTranscode(true);
      setNewAllowDownload(false);
      setNewBlockedTags('');
      setNewMaxParentalRating('');
      setNewLibraryAccessMode('all');
      setNewAllowedLibraryIds([]);
      onUserCreated(created);
    } catch (err: unknown) {
      const msg = err instanceof Error ? err.message : '创建用户失败，请稍后重试。';
      setFormError(msg);
      onError(msg);
    } finally {
      setCreating(false);
    }
  }

  const roleHint =
    newRole === 'admin'
      ? '管理员可以登录管理端、管理服务器与所有账户，并始终可访问全部媒体库。'
      : '普通用户默认可按下方配置的媒体库与播放权限访问，创建后可随时调整。';

  const submitDisabled =
    creating ||
    !newUsername.trim() ||
    !newPassword ||
    (newLibraryAccessMode === 'restricted' && newAllowedLibraryIds.length === 0);

  return (
    <div className="modal-backdrop" role="presentation" onClick={handleClose}>
      <div
        ref={modalRef}
        tabIndex={-1}
        className="modal-card users-create-modal"
        role="dialog"
        aria-modal="true"
        aria-labelledby={titleId}
        onClick={(e) => e.stopPropagation()}
      >
        <div className="users-modal-head">
          <div>
            <h2 id={titleId} className="users-modal-title">
              添加用户
            </h2>
            <p className="users-modal-sub">
              为其他成员创建账户。创建后也可在右侧详情抽屉中随时调整权限和角色。
            </p>
          </div>
          <button
            type="button"
            className="sheet-close"
            aria-label="关闭窗口"
            disabled={creating}
            onClick={handleClose}
          >
            <AdminIcon name="close" size={18} />
          </button>
        </div>

        <form className="users-modal-form" onSubmit={handleCreateUser}>
          <div className="users-modal-body">
            {formError && (
              <div className="alert alert-err" role="alert">
                {formError}
              </div>
            )}

            <div className="users-modal-section">
              <div className="users-section-label">基本账户信息</div>
              <div className="form-grid">
                <div className="field">
                  <label htmlFor="create-username">用户名</label>
                  <input
                    ref={usernameInputRef}
                    id="create-username"
                    type="text"
                    placeholder="输入登录用户名"
                    autoComplete="off"
                    value={newUsername}
                    onChange={(e) => setNewUsername(e.target.value)}
                    required
                  />
                </div>

                <div className="field">
                  <label htmlFor="create-password">密码</label>
                  <div className="users-password-wrap">
                    <input
                      id="create-password"
                      className="input"
                      type={showPassword ? 'text' : 'password'}
                      placeholder="至少 8 个字符"
                      autoComplete="new-password"
                      value={newPassword}
                      onChange={(e) => setNewPassword(e.target.value)}
                      required
                    />
                    <button
                      type="button"
                      className="users-password-toggle"
                      aria-label={showPassword ? '隐藏密码' : '显示密码'}
                      onClick={() => setShowPassword((v) => !v)}
                    >
                      <AdminIcon name={showPassword ? 'eyeOff' : 'eye'} size={16} />
                    </button>
                  </div>
                  <span className="field-help">至少 8 个字符，最多 72 个 UTF-8 字节。</span>
                </div>
              </div>
            </div>

            <div className="users-modal-section">
              <div className="users-section-label">角色</div>
              <RoleChoiceCards
                value={newRole}
                onChange={setNewRole}
                hintText={roleHint}
                hintTone="muted"
                ariaLabel="选择新用户角色"
              />
            </div>

            <div className="users-modal-section">
              <div className="users-section-label">媒体库访问</div>
              <LibraryAccessPicker
                prefixId="create"
                libraries={libraries}
                librariesError={librariesError}
                mode={newLibraryAccessMode}
                selectedIds={newAllowedLibraryIds}
                isAdmin={newRole === 'admin'}
                onModeChange={setNewLibraryAccessMode}
                onIdsChange={setNewAllowedLibraryIds}
              />
            </div>

            <div className="users-modal-section">
              <div className="users-section-label">播放与限制</div>
              <div className="users-toggle-card">
                <div className="users-toggle-row">
                  <div>
                    <strong>允许音视频转码</strong>
                    <small>关闭后仅允许直接播放或封装直出。</small>
                  </div>
                  <label className="users-switch">
                    <input
                      id="create-transcode"
                      type="checkbox"
                      aria-label="允许音视频转码"
                      checked={newAllowTranscode}
                      onChange={(e) => setNewAllowTranscode(e.target.checked)}
                    />
                    <span />
                  </label>
                </div>

                <div className="users-toggle-row">
                  <div>
                    <strong>允许直接下载媒体</strong>
                    <small>允许从客户端下载原始媒体文件。</small>
                  </div>
                  <label className="users-switch">
                    <input
                      id="create-download"
                      type="checkbox"
                      aria-label="允许直接下载媒体"
                      checked={newAllowDownload}
                      onChange={(e) => setNewAllowDownload(e.target.checked)}
                    />
                    <span />
                  </label>
                </div>
              </div>

              <div className="form-grid">
                <BitrateField
                  inputId="create-bitrate"
                  valueMbps={newMaxBitrateMbps}
                  onChange={setNewMaxBitrateMbps}
                />

                <div className="field">
                  <label htmlFor="create-sessions">同时在线会话上限</label>
                  <input
                    id="create-sessions"
                    type="number"
                    min={0}
                    step={1}
                    value={newMaxActiveSessions}
                    onChange={(e) => setNewMaxActiveSessions(e.target.value)}
                  />
                  <span className="field-help">0 表示不限制并发设备数。</span>
                </div>

                <ParentalRatingField
                  inputId="create-parental"
                  selectId="create-parental-preset"
                  value={newMaxParentalRating}
                  onChange={setNewMaxParentalRating}
                />

                <div className="field">
                  <label htmlFor="create-tags">屏蔽标签</label>
                  <input
                    id="create-tags"
                    type="text"
                    placeholder="多个标签用逗号分隔，如：恐怖, 剧透"
                    value={newBlockedTags}
                    onChange={(e) => setNewBlockedTags(e.target.value)}
                  />
                  <span className="field-help">包含这些标签的条目将对该用户隐藏。</span>
                </div>
              </div>
            </div>
          </div>

          <div className="users-modal-foot">
            <button
              type="button"
              className="btn btn-ghost"
              onClick={handleClose}
              disabled={creating}
            >
              取消
            </button>
            <button type="submit" className="btn btn-primary" disabled={submitDisabled}>
              <AdminIcon name="plus" size={15} />
              {creating ? '创建中…' : '添加用户'}
            </button>
          </div>
        </form>
      </div>
    </div>
  );
}
