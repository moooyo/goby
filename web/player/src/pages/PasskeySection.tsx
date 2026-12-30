import { useCallback, useEffect, useState, type FormEvent } from 'react';
import { isPasskeyCancelledError, isPasskeySupported } from '@goby/shared/passkey';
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
  const [nameInput, setNameInput] = useState('');
  const [registering, setRegistering] = useState(false);
  const [deletingId, setDeletingId] = useState<number | null>(null);
  const [confirmDeleteId, setConfirmDeleteId] = useState<number | null>(null);
  const [error, setError] = useState('');
  const supported = isPasskeySupported();

  const loadPasskeys = useCallback(async (signal?: AbortSignal) => {
    setLoading(true);
    try {
      const res = await api.listOwnPasskeys(signal);
      setPasskeys(res.passkeys ?? []);
      setError('');
    } catch (err) {
      if (signal?.aborted) return;
      setError(err instanceof Error ? err.message : '无法载入 Passkey 列表。');
    } finally {
      if (!signal?.aborted) {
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
    if (registering) return;
    setRegistering(true);
    setError('');
    try {
      const label = nameInput.trim() || defaultDeviceLabel || 'Passkey';
      const created = await api.registerPasskey(label);
      setPasskeys((prev) => [created, ...prev]);
      setNameInput('');
      onNotify(`已绑定 Passkey「${created.name}」，网页端现已启用无密码登录。`);
    } catch (err) {
      if (isPasskeyCancelledError(err)) {
        setError('已取消 Passkey 绑定。');
      } else if (err instanceof NativeApiError && err.status === 409) {
        setError('该 Passkey 已绑定到当前服务器。');
      } else if (err instanceof Error && err.message) {
        setError(err.message);
      } else {
        setError('绑定 Passkey 失败，请稍后重试。');
      }
    } finally {
      setRegistering(false);
    }
  }

  async function handleDelete(pk: PasskeySummary) {
    if (deletingId !== null) return;
    setDeletingId(pk.id);
    setError('');
    try {
      await api.deleteOwnPasskey(pk.id);
      const remaining = passkeys.filter((item) => item.id !== pk.id);
      setPasskeys(remaining);
      setConfirmDeleteId(null);
      if (remaining.length === 0) {
        onNotify(`已删除「${pk.name}」，网页端已恢复密码登录。`);
      } else {
        onNotify(`已删除 Passkey「${pk.name}」。`);
      }
    } catch (err) {
      setError(err instanceof Error ? err.message : '删除 Passkey 失败。');
    } finally {
      setDeletingId(null);
    }
  }

  const passwordlessActive = passkeys.length > 0;

  return (
    <section className="settings-section" aria-labelledby="settings-passkeys-title">
      <div className="settings-section-head">
        <h2 id="settings-passkeys-title">Passkey 通行密钥</h2>
        {!loading && (
          <span className={`settings-passkey-status${passwordlessActive ? ' is-active' : ''}`}>
            {passwordlessActive ? '已启用无密码登录' : '未启用'}
          </span>
        )}
      </div>
      <div className="settings-card">
        <div className="settings-row settings-passkey-policy">
          <span className="settings-row-description">
            {passwordlessActive
              ? '当前账号已绑定 Passkey：网页端（含管理后台）仅允许使用 Passkey 登录，Emby 第三方客户端仍可使用密码登录。删除全部 Passkey 后将自动恢复网页端密码登录。'
              : '绑定 Passkey 后，网页端（含管理后台）将自动切换为无密码登录并禁用网页密码登录；Emby 第三方客户端仍可继续使用密码登录。'}
          </span>
        </div>

        {loading ? (
          <p className="settings-empty" role="status">
            正在载入 Passkey…
          </p>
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
                          disabled={deletingId !== null}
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
                          disabled={deletingId !== null}
                          onClick={() => setConfirmDeleteId(null)}
                        >
                          取消
                        </button>
                      </>
                    ) : (
                      <button
                        type="button"
                        className="settings-pill-btn"
                        disabled={deletingId !== null}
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
              disabled={registering}
            />
            <button type="submit" className="settings-pill-btn" disabled={registering}>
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
