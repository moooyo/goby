import { useCallback, useEffect, useRef, useState, type FormEvent } from 'react';
import {
  isPasskeyAlreadyRegisteredError,
  isPasskeyCancelledError,
  isPasskeySupported,
  isPasskeyUnsupportedError,
} from '@goby/shared/passkey';
import { api, NativeApiError, type PasskeySummary } from '../lib/api.ts';
import { Icon } from '../components/Icons';

interface PasskeySectionProps {
  userId: number;
  defaultDeviceLabel: string;
  onNotify: (message: string) => void;
}

function formatPasskeyTime(iso?: string): string {
  if (!iso) return '尚未使用';
  const ts = Date.parse(iso);
  if (!Number.isFinite(ts)) return iso;
  try {
    return new Intl.DateTimeFormat('zh-CN', {
      year: 'numeric',
      month: '2-digit',
      day: '2-digit',
      hour: '2-digit',
      minute: '2-digit',
    }).format(new Date(ts));
  } catch {
    return iso;
  }
}

export function PasskeySection({ userId, defaultDeviceLabel, onNotify }: PasskeySectionProps) {
  const [passkeys, setPasskeys] = useState<PasskeySummary[]>([]);
  const [loading, setLoading] = useState(true);
  const [loadFailed, setLoadFailed] = useState(false);
  const [nameInput, setNameInput] = useState('');
  const [registering, setRegistering] = useState(false);
  const [deletingId, setDeletingId] = useState<number | null>(null);
  const [confirmDeleteId, setConfirmDeleteId] = useState<number | null>(null);
  const [error, setError] = useState('');
  const mountedRef = useRef(true);
  const activeUserIdRef = useRef(userId);
  const actionAbortRef = useRef<AbortController | null>(null);
  const supported = isPasskeySupported();
  const actionBusy = registering || deletingId !== null;

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      actionAbortRef.current?.abort();
      actionAbortRef.current = null;
    };
  }, []);

  useEffect(() => {
    activeUserIdRef.current = userId;
    actionAbortRef.current?.abort();
    actionAbortRef.current = null;
  }, [userId]);

  const loadPasskeys = useCallback(async (signal?: AbortSignal) => {
    const reqUserId = activeUserIdRef.current;
    setLoading(true);
    setLoadFailed(false);
    try {
      const res = await api.listOwnPasskeys(signal);
      if (signal?.aborted || !mountedRef.current || activeUserIdRef.current !== reqUserId) {
        return;
      }
      setPasskeys(res.passkeys ?? []);
      setLoadFailed(false);
      setError('');
    } catch (err) {
      if (signal?.aborted || !mountedRef.current || activeUserIdRef.current !== reqUserId) {
        return;
      }
      setLoadFailed(true);
      setError(err instanceof Error ? err.message : '无法载入 Passkey 列表。');
    } finally {
      if (!signal?.aborted && mountedRef.current && activeUserIdRef.current === reqUserId) {
        setLoading(false);
      }
    }
  }, []);

  useEffect(() => {
    const controller = new AbortController();
    setConfirmDeleteId(null);
    void loadPasskeys(controller.signal);
    return () => controller.abort();
  }, [userId, loadPasskeys]);

  async function handleRegister(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (actionBusy) return;
    const reqUserId = activeUserIdRef.current;
    const controller = new AbortController();
    actionAbortRef.current = controller;
    setRegistering(true);
    setConfirmDeleteId(null);
    setError('');
    try {
      const label = nameInput.trim() || defaultDeviceLabel || 'Passkey';
      const created = await api.registerPasskey(label, controller.signal);
      if (controller.signal.aborted || !mountedRef.current || activeUserIdRef.current !== reqUserId) {
        return;
      }
      setPasskeys((prev) => [created, ...prev]);
      setLoadFailed(false);
      setNameInput('');
      onNotify(`已绑定 Passkey「${created.name}」，网页端现已启用无密码登录。`);
    } catch (err) {
      if (controller.signal.aborted || !mountedRef.current || activeUserIdRef.current !== reqUserId) {
        return;
      }
      if (isPasskeyCancelledError(err)) {
        setError('已取消 Passkey 绑定。');
      } else if (isPasskeyAlreadyRegisteredError(err) || (err instanceof NativeApiError && err.status === 409)) {
        setError('该 Passkey 已绑定到当前服务器。');
      } else if (isPasskeyUnsupportedError(err)) {
        setError('当前浏览器或非 HTTPS 访问环境不支持 Passkey。');
      } else if (err instanceof NativeApiError && err.status === 429) {
        setError('操作过于频繁，请稍后再试。');
      } else if (err instanceof NativeApiError && err.code === 'invalid_challenge') {
        setError('绑定验证已超时，请重新点击「绑定 Passkey」。');
      } else if (err instanceof NativeApiError && err.message) {
        setError(err.message);
      } else {
        setError('绑定 Passkey 失败，请稍后重试。');
      }
    } finally {
      if (actionAbortRef.current === controller) {
        actionAbortRef.current = null;
      }
      if (mountedRef.current && activeUserIdRef.current === reqUserId) {
        setRegistering(false);
      }
    }
  }

  async function handleDelete(pk: PasskeySummary) {
    if (actionBusy) return;
    const reqUserId = activeUserIdRef.current;
    const controller = new AbortController();
    actionAbortRef.current = controller;
    setDeletingId(pk.id);
    setError('');
    try {
      await api.deleteOwnPasskey(pk.id, controller.signal);
      if (controller.signal.aborted || !mountedRef.current || activeUserIdRef.current !== reqUserId) {
        return;
      }
      let remainingCount = 0;
      setPasskeys((prev) => {
        const next = prev.filter((item) => item.id !== pk.id);
        remainingCount = next.length;
        return next;
      });
      setConfirmDeleteId(null);
      if (remainingCount === 0) {
        onNotify(`已删除「${pk.name}」，网页端已恢复密码登录。`);
      } else {
        onNotify(`已删除 Passkey「${pk.name}」。`);
      }
    } catch (err) {
      if (controller.signal.aborted || !mountedRef.current || activeUserIdRef.current !== reqUserId) {
        return;
      }
      setError(err instanceof Error ? err.message : '删除 Passkey 失败。');
    } finally {
      if (actionAbortRef.current === controller) {
        actionAbortRef.current = null;
      }
      if (mountedRef.current && activeUserIdRef.current === reqUserId) {
        setDeletingId(null);
      }
    }
  }

  const passwordlessActive = !loadFailed && passkeys.length > 0;

  return (
    <section className="settings-section" aria-labelledby="settings-passkeys-title">
      <div className="settings-section-head">
        <h2 id="settings-passkeys-title">Passkey 通行密钥</h2>
        {!loading && !loadFailed && (
          <span className={`settings-passkey-status${passwordlessActive ? ' is-active' : ''}`}>
            {passwordlessActive ? '已启用无密码登录' : '未启用'}
          </span>
        )}
      </div>
      <div className="settings-card">
        {!loadFailed && (
          <div className="settings-row settings-passkey-policy">
            <span className="settings-row-description">
              {passwordlessActive
                ? '当前账号已绑定 Passkey：网页端（含管理后台）仅允许使用 Passkey 登录，Emby 第三方客户端仍可使用密码登录。删除全部 Passkey 后将自动恢复网页端密码登录。'
                : '绑定 Passkey 后，网页端（含管理后台）将自动切换为无密码登录并禁用网页密码登录；Emby 第三方客户端仍可继续使用密码登录。'}
            </span>
          </div>
        )}

        {loading ? (
          <p className="settings-empty" role="status">
            正在载入 Passkey…
          </p>
        ) : loadFailed ? (
          <div className="settings-row settings-passkey-add">
            <span className="settings-row-description">
              无法读取 Passkey 状态，请检查网络后重试。
            </span>
            <button
              type="button"
              className="settings-pill-btn"
              disabled={actionBusy}
              onClick={() => void loadPasskeys()}
            >
              重新加载
            </button>
          </div>
        ) : passkeys.length === 0 ? (
          <p className="settings-empty">尚未绑定任何 Passkey</p>
        ) : (
          <ul className="settings-device-list">
            {passkeys.map((pk) => {
              const confirming = confirmDeleteId === pk.id;
              const isLast = passkeys.length === 1;
              return (
                <li key={pk.id} className="settings-row">
                  <div className="settings-device">
                    <span className="settings-device-icon" aria-hidden="true">
                      <Icon name="key" size={18} strokeWidth={1.8} />
                    </span>
                    <div className="settings-device-main">
                      <div className="settings-device-name">
                        <strong>{pk.name}</strong>
                        {pk.backup_state && (
                          <span className="settings-device-badge">已同步</span>
                        )}
                        {pk.clone_warning && (
                          <span className="settings-device-badge settings-pill-btn--danger">
                            异常已拦截
                          </span>
                        )}
                      </div>
                      <div className="settings-device-meta">
                        <span>添加于 {formatPasskeyTime(pk.created_at)}</span>
                        <span aria-hidden="true">·</span>
                        <span>最近使用 {formatPasskeyTime(pk.last_used_at)}</span>
                      </div>
                    </div>
                  </div>
                  <div className="settings-passkey-row-actions">
                    {confirming ? (
                      <>
                        <button
                          type="button"
                          className="settings-pill-btn settings-pill-btn--danger"
                          disabled={actionBusy}
                          onClick={() => void handleDelete(pk)}
                        >
                          {deletingId === pk.id
                            ? '正在删除…'
                            : isLast
                              ? '确认删除并恢复密码登录'
                              : '确认删除'}
                        </button>
                        <button
                          type="button"
                          className="settings-text-btn"
                          disabled={actionBusy}
                          onClick={() => setConfirmDeleteId(null)}
                        >
                          取消
                        </button>
                      </>
                    ) : (
                      <button
                        type="button"
                        className="settings-pill-btn"
                        disabled={actionBusy}
                        onClick={() => setConfirmDeleteId(pk.id)}
                      >
                        删除
                      </button>
                    )}
                  </div>
                </li>
              );
            })}
          </ul>
        )}

        {error && (
          <p className="alert alert--error settings-password-error" role="alert">
            {error}
          </p>
        )}

        {supported ? (
          <form className="settings-row settings-passkey-add" onSubmit={handleRegister} aria-label="绑定 Passkey">
            <input
              type="text"
              className="settings-input"
              maxLength={64}
              placeholder={`密钥名称（默认：${defaultDeviceLabel || 'Passkey'}）`}
              aria-label="Passkey 名称"
              value={nameInput}
              onChange={(event) => setNameInput(event.currentTarget.value)}
              disabled={actionBusy}
            />
            <button type="submit" className="settings-pill-btn" disabled={actionBusy}>
              {registering ? '请在设备上验证…' : '绑定 Passkey'}
            </button>
          </form>
        ) : (
          <p className="settings-empty">
            当前浏览器或非 HTTPS 访问环境不支持 Passkey，请通过 HTTPS 打开页面后再绑定。
          </p>
        )}
      </div>
    </section>
  );
}
