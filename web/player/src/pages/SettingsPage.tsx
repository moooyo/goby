import { useEffect, useState, type FormEvent } from 'react';
import { api, type ItemSummary, type PlayerAuthSession, type UserSessionItem } from '../lib/api.ts';
import {
  DEFAULT_USER_PREFS,
  LANGUAGE_OPTIONS,
  parseUserPrefs,
  toUiPrefsPatch,
  type UserPlaybackPrefs,
} from '../lib/preferences.ts';
import { effectiveDownloads } from '../lib/downloadMeter.ts';
import { availableExternalPlayers, readExternalPlayer, setExternalPlayer, type ExternalPlayerId } from '../lib/externalPlayback.ts';
import { setBackgroundMotion, useBackgroundMotion } from '../lib/backgroundMotion.ts';
import { backgroundSource, heroRotation, stagePreviewLabels, stagePreviewPriority, type StagePreviewKind } from '../lib/stagePreferences.ts';
import { Icon } from '../components/Icons';
import { RecentViewing } from './RecentViewing';
import { ViewingStatistics } from './ViewingStatistics';
import './settings-profile.css';

interface SettingsPageProps {
  session: PlayerAuthSession;
  onOpenRecentItem: (item: ItemSummary, series?: ItemSummary) => void;
  onPlayRecentItem: (item: ItemSummary) => void;
  onBack: () => void;
  onNotify: (message: string) => void;
  onLogout: () => void | Promise<void>;
}

function LocalPresentationSettings({ allowDownload }: { allowDownload: boolean }) {
  const enabled = useBackgroundMotion();
  const rotation = heroRotation.useValue();
  const source = backgroundSource.useValue();
  const priority = stagePreviewPriority.useValue().split(',') as StagePreviewKind[];
  const [priorityStatus, setPriorityStatus] = useState('');
  const [player, setPlayer] = useState(readExternalPlayer);

  function moveSource(index: number, step: number) {
    const next = index + step;
    if (next < 0 || next >= priority.length) return;
    const [kind] = priority.splice(index, 1);
    priority.splice(next, 0, kind!);
    stagePreviewPriority.setValue(priority.join(','));
    setPriorityStatus(`${stagePreviewLabels[kind!]}移至第 ${next + 1} 位`);
  }
  return (
    <section className="settings-section" aria-labelledby="settings-device-presentation-title">
      <h2 id="settings-device-presentation-title">此浏览器的显示与外部播放</h2>
      <div className="settings-group">
        <label className="settings-row settings-toggle-row">
          <span className="settings-row-label">首页精选自动轮播</span>
          <span className="settings-switch">
            <input type="checkbox" role="switch" checked={rotation} onChange={(event) => heroRotation.setValue(event.currentTarget.checked)} />
            <i aria-hidden="true" />
          </span>
        </label>
        <label className="settings-row settings-toggle-row">
          <span className="settings-row-label">动态背景</span>
          <span className="settings-switch">
            <input type="checkbox" role="switch" checked={enabled} onChange={(event) => setBackgroundMotion(event.currentTarget.checked)} />
            <i aria-hidden="true" />
          </span>
        </label>
        <div className="settings-row settings-stage-priority">
          <span className="settings-row-label" id="settings-stage-priority-title">背景素材优先级</span>
          <ol aria-labelledby="settings-stage-priority-title">
            {priority.map((kind, index) => <li key={kind}>
              <span className="settings-stage-priority-index" aria-hidden="true">{index + 1}</span>
              <span>{stagePreviewLabels[kind]}</span>
              <span className="settings-stage-priority-actions">
                <button type="button" className="btn btn--ghost btn--icon" aria-label={`提高${stagePreviewLabels[kind]}优先级`} disabled={index === 0} onClick={() => moveSource(index, -1)}><Icon name="arrowUp" size={15} /></button>
                <button type="button" className="btn btn--ghost btn--icon" aria-label={`降低${stagePreviewLabels[kind]}优先级`} disabled={index === priority.length - 1} onClick={() => moveSource(index, 1)}><Icon name="arrowDown" size={15} /></button>
              </span>
            </li>)}
            <li className="settings-stage-priority-fallback">
              <span className="settings-stage-priority-index" aria-hidden="true">{priority.length + 1}</span>
              <label>静态背景<select value={source} onChange={(event) => backgroundSource.setValue(event.currentTarget.value === 'poster' ? 'poster' : 'backdrop')}>
                <option value="backdrop">优先剧照</option><option value="poster">优先海报</option>
              </select></label>
            </li>
          </ol>
          <span className="sr-only" role="status">{priorityStatus}</span>
        </div>
        {allowDownload && (
          <label className="settings-row">
            <span className="settings-row-label">首选外部应用</span>
            <select value={player} onChange={(event) => {
              const selected = event.currentTarget.value as ExternalPlayerId;
              setPlayer(selected);
              setExternalPlayer(selected);
            }}>
              {availableExternalPlayers().map(({ id, label }) => <option key={id} value={id}>{label}</option>)}
            </select>
          </label>
        )}
      </div>
    </section>
  );
}

const playbackToggles = [
  { key: 'auto_play_next', label: '片尾开始时自动播放下一集' },
  { key: 'auto_skip_intro', label: '自动跳过片头' },
  { key: 'auto_skip_credits', label: '自动跳过片尾' },
] as const;

const subtitleSliders = [
  { key: 'subtitle_font_scale', label: '字号', min: 0.75, max: 1.75, step: 0.05, percentScale: 100 },
  { key: 'subtitle_bg_opacity', label: '背景不透明度', min: 0, max: 1, step: 0.05, percentScale: 100 },
  { key: 'subtitle_bottom_offset', label: '底部偏移', min: 0, max: 16, step: 1, percentScale: 1 },
  { key: 'subtitle_brightness', label: 'HDR 字幕亮度', min: 0.5, max: 1, step: 0.05, percentScale: 100 },
] as const;

const languageLabels: Readonly<Record<string, string>> = {
  eng: '英语', zho: '中文', jpn: '日语', kor: '韩语', spa: '西班牙语', fra: '法语', deu: '德语',
};

function formatSessionTime(iso: string): string {
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return iso;
  return date.toLocaleString('zh-CN');
}

export function SettingsPage({ session, onOpenRecentItem, onPlayRecentItem, onBack, onNotify, onLogout }: SettingsPageProps) {
  const [prefs, setPrefs] = useState<UserPlaybackPrefs>(() =>
    parseUserPrefs(session.user.ui_prefs as Record<string, unknown> | undefined),
  );
  const [savingPrefs, setSavingPrefs] = useState(false);
  const [signingOut, setSigningOut] = useState(false);
  const [parallelLimit, setParallelLimit] = useState<number | null>(null);
  useEffect(() => {
    const controller = new AbortController();
    void api.getPlaybackCapabilities(controller.signal).then((caps) => {
      if (!controller.signal.aborted) setParallelLimit(effectiveDownloads(4, caps.parallel_limit));
    }).catch(() => {
      if (!controller.signal.aborted) setParallelLimit(1);
    });
    return () => controller.abort();
  }, [session.sessionId]);

  const [sessions, setSessions] = useState<UserSessionItem[]>([]);
  const [sessionsLoading, setSessionsLoading] = useState(true);
  const [revokingId, setRevokingId] = useState<number | null>(null);

  const [currentPassword, setCurrentPassword] = useState('');
  const [newPassword, setNewPassword] = useState('');
  const [confirmPassword, setConfirmPassword] = useState('');
  const [pwSaving, setPwSaving] = useState(false);
  const [pwError, setPwError] = useState('');

  useEffect(() => {
    setPrefs(parseUserPrefs(session.user.ui_prefs as Record<string, unknown> | undefined));
  }, [session.user.ui_prefs]);

  useEffect(() => {
    const controller = new AbortController();
    setSessionsLoading(true);
    api
      .listOwnSessions(controller.signal)
      .then((res) => {
        if (!controller.signal.aborted) {
          setSessions(res.sessions ?? []);
        }
      })
      .catch(() => {
        if (!controller.signal.aborted) {
          onNotify('无法载入已登录设备。');
        }
      })
      .finally(() => {
        if (!controller.signal.aborted) {
          setSessionsLoading(false);
        }
      });
    return () => controller.abort();
  }, [session.sessionId, onNotify]);

  async function handleSavePreferences(event: FormEvent) {
    event.preventDefault();
    if (savingPrefs) return;
    setSavingPrefs(true);
    try {
      await api.updatePreferences(toUiPrefsPatch(prefs));
      onNotify('已保存偏好。');
    } catch (err) {
      onNotify(err instanceof Error ? err.message : '无法保存偏好。');
    } finally {
      setSavingPrefs(false);
    }
  }

  async function handleResetPreferences() {
    if (savingPrefs) return;
    setPrefs({ ...DEFAULT_USER_PREFS });
    setSavingPrefs(true);
    try {
      await api.updatePreferences(toUiPrefsPatch(DEFAULT_USER_PREFS));
      onNotify('已恢复默认偏好。');
    } catch (err) {
      onNotify(err instanceof Error ? err.message : '无法恢复默认偏好。');
    } finally {
      setSavingPrefs(false);
    }
  }

  async function handleRevokeSession(target: UserSessionItem) {
    if (revokingId !== null) return;
    setRevokingId(target.id);
    try {
      await api.revokeOwnSession(target.id);
      setSessions((prev) => prev.filter((s) => s.id !== target.id));
      onNotify('已让该设备退出登录。');
    } catch (err) {
      onNotify(err instanceof Error ? err.message : '无法让该设备退出登录。');
    } finally {
      setRevokingId(null);
    }
  }

  async function handleChangePassword(event: FormEvent) {
    event.preventDefault();
    setPwError('');
    if (!currentPassword) {
      setPwError('请输入当前密码。');
      return;
    }
    if (newPassword.length < 8) {
      setPwError('新密码至少需要 8 个字符。');
      return;
    }
    if (newPassword !== confirmPassword) {
      setPwError('两次输入的新密码不一致。');
      return;
    }
    setPwSaving(true);
    try {
      await api.changePassword(currentPassword, newPassword);
      setCurrentPassword('');
      setNewPassword('');
      setConfirmPassword('');
      onNotify('密码已更新，其他设备已退出登录。');
    } catch (err) {
      setPwError(err instanceof Error ? err.message : '无法修改密码。');
    } finally {
      setPwSaving(false);
    }
  }

  async function handleSignOut() {
    if (signingOut) return;
    setSigningOut(true);
    try {
      await onLogout();
    } catch (err) {
      onNotify(err instanceof Error ? err.message : '无法退出登录。');
    } finally {
      setSigningOut(false);
    }
  }

  const parallelStatus = parallelLimit === null ? '正在读取服务器策略…'
    : parallelLimit === 1 ? '服务器仅允许单路缓冲；你的偏好仍会保留。'
    : prefs.parallel_downloads > parallelLimit
      ? `服务器最多允许 ${parallelLimit} 路；已保留你的 ${prefs.parallel_downloads} 路偏好。`
      : null;

  return (
    <div className="player-settings">
      <button type="button" className="btn btn--ghost settings-back" onClick={onBack}>
        <Icon name="back" size={16} /> 返回
      </button>
      <header className="settings-profile" aria-label="个人中心">
        <span className="settings-avatar" aria-hidden="true">{Array.from(session.user.username || '用')[0]}</span>
        <div className="settings-identity">
          <h1>{session.user.username}</h1>
          <div className="settings-identity-meta">
            <span className="settings-role">{session.user.role === 'admin' ? '管理员' : '用户'}</span>
            {session.user.allow_download && <span>可下载原文件</span>}
          </div>
        </div>
        <ViewingStatistics key={`${session.user.id}:${session.sessionId}`} userId={session.user.id} />
      </header>
      <RecentViewing key={`${session.user.id}:${session.sessionId}`} userId={session.user.id}
        onOpenItem={onOpenRecentItem} onPlayItem={onPlayRecentItem} />

      <form className="settings-preferences" onSubmit={handleSavePreferences}>
        <section className="settings-section" aria-labelledby="settings-playback-title">
          <h2 id="settings-playback-title">播放</h2>
          <div className="settings-group">
            <label className="settings-row">
              <span className="settings-row-label">默认音轨</span>
              <select value={prefs.preferred_audio_lang}
                onChange={(e) => setPrefs((p) => ({ ...p, preferred_audio_lang: e.target.value }))}>
                <option value="">自动选择</option>
                {LANGUAGE_OPTIONS.map(({ code, label }) => <option key={code} value={code}>{languageLabels[code] ?? label}</option>)}
              </select>
            </label>
            <label className="settings-row">
              <span className="settings-row-label">默认字幕</span>
              <select value={prefs.preferred_sub_lang}
                onChange={(e) => setPrefs((p) => ({ ...p, preferred_sub_lang: e.target.value }))}>
                <option value="">自动选择</option>
                <option value="off">关闭</option>
                {LANGUAGE_OPTIONS.map(({ code, label }) => <option key={code} value={code}>{languageLabels[code] ?? label}</option>)}
              </select>
            </label>
            <div className="settings-row settings-buffer-row">
              <label className="settings-row-label" htmlFor="settings-parallel">并行视频缓冲</label>
              <select id="settings-parallel" aria-describedby={parallelStatus ? 'settings-parallel-help' : undefined}
                disabled={parallelLimit === null || parallelLimit === 1}
                value={effectiveDownloads(prefs.parallel_downloads, parallelLimit ?? 1)}
                onChange={(e) => setPrefs((p) => ({ ...p, parallel_downloads: Number(e.target.value) }))}>
                <option value={1}>关闭 · 单路</option>
                {[2, 3, 4].filter((n) => n <= (parallelLimit ?? 1)).map((n) => <option key={n} value={n}>{n} 路</option>)}
              </select>
              {parallelStatus && <small id="settings-parallel-help" role="status">{parallelStatus}</small>}
            </div>
            {playbackToggles.map(({ key, label }) => (
              <label key={key} className="settings-row settings-toggle-row">
                <span className="settings-row-label">{label}</span>
                <span className="settings-switch">
                  <input type="checkbox" role="switch" checked={prefs[key]}
                    onChange={(e) => setPrefs((p) => ({ ...p, [key]: e.target.checked }))} />
                  <i aria-hidden="true" />
                </span>
              </label>
            ))}
          </div>
        </section>

        <section className="settings-section" aria-labelledby="settings-subtitles-title">
          <h2 id="settings-subtitles-title">字幕外观 <small>WebVTT / SRT</small></h2>
          <div className="settings-group">
            <div className="settings-subtitle-preview" style={{ paddingBottom: `${12 + prefs.subtitle_bottom_offset * 2}px` }}>
              <span style={{
                fontSize: `${Math.round(16 * prefs.subtitle_font_scale)}px`,
                backgroundColor: `rgba(0, 0, 0, ${prefs.subtitle_bg_opacity})`,
                color: `hsl(0 0% ${Math.round(prefs.subtitle_brightness * 100)}%)`,
              }}>我们得在天亮之前离开这里。</span>
            </div>
            {subtitleSliders.map(({ key, label, min, max, step, percentScale }) => {
              const percent = `${Math.round(prefs[key] * percentScale)}%`;
              return (
                <label key={key} className="settings-row">
                  <span className="settings-row-label">{label}</span>
                  <span className="settings-slider">
                    <input type="range" aria-label={label} aria-valuetext={percent} min={min} max={max} step={step} value={prefs[key]}
                      onChange={(e) => setPrefs((p) => ({ ...p, [key]: Number(e.target.value) }))} />
                    <span aria-hidden="true">{percent}</span>
                  </span>
                </label>
              );
            })}
          </div>
        </section>

        <div className="settings-footer">
          <button type="button" className="btn btn--ghost" disabled={savingPrefs} onClick={() => void handleResetPreferences()}>
            恢复默认
          </button>
          <button type="submit" className="btn btn--primary" disabled={savingPrefs}>
            {savingPrefs ? '正在保存…' : '保存偏好'}
          </button>
        </div>
      </form>

      <LocalPresentationSettings allowDownload={Boolean(session.user.allow_download)} />

      <section className="settings-section" aria-labelledby="settings-devices-title">
        <h2 id="settings-devices-title">已登录设备</h2>
        <div className="settings-group">
          {sessionsLoading ? <p className="settings-empty" role="status">正在载入设备…</p>
            : sessions.length === 0 ? <p className="settings-empty">没有已登录的设备</p>
            : <ul className="settings-device-list">
                {sessions.map((device) => (
                  <li key={device.id} className="settings-row">
                    <div className="settings-device">
                      <div><strong>{device.client_name || 'Goby 客户端'}</strong>
                        {device.is_current && <span className="settings-device-badge">当前设备</span>}
                      </div>
                      <div className="settings-device-meta">
                        <span>{device.protocol}</span>
                        {device.device_id && <span>设备 {device.device_id.slice(0, 16)}</span>}
                        <span>最近活跃：{formatSessionTime(device.last_seen_at)}</span>
                      </div>
                    </div>
                    {!device.is_current && (
                      <button type="button" className="btn btn--ghost" disabled={revokingId !== null}
                        onClick={() => void handleRevokeSession(device)}>
                        {revokingId === device.id ? '正在退出…' : '退出此设备'}
                      </button>
                    )}
                  </li>
                ))}
              </ul>}
        </div>
      </section>

      <section className="settings-section" aria-labelledby="settings-account-title">
        <h2 id="settings-account-title">账户</h2>
        <div className="settings-group">
          <form onSubmit={handleChangePassword} aria-label="修改密码">
            <label className="settings-row">
              <span className="settings-row-label">当前密码</span>
              <input type="password" autoComplete="current-password" value={currentPassword}
                onChange={(e) => setCurrentPassword(e.target.value)} required />
            </label>
            <label className="settings-row">
              <span className="settings-row-label">新密码</span>
              <input type="password" autoComplete="new-password" minLength={8} placeholder="至少 8 个字符"
                value={newPassword} onChange={(e) => setNewPassword(e.target.value)} required />
            </label>
            <label className="settings-row">
              <span className="settings-row-label">确认新密码</span>
              <input type="password" autoComplete="new-password" minLength={8} value={confirmPassword}
                onChange={(e) => setConfirmPassword(e.target.value)} required />
            </label>
            {pwError && <p className="alert alert--error settings-password-error" role="alert">{pwError}</p>}
            <div className="settings-row settings-password-actions">
              <small>修改密码后，其他设备将退出登录。</small>
              <button type="submit" className="btn btn--ghost" disabled={pwSaving}>
                {pwSaving ? '正在修改…' : '修改密码'}
              </button>
            </div>
          </form>
          <div className="settings-row settings-account-actions">
            {session.user.role === 'admin' && <a className="btn btn--ghost" href="/admin/">管理后台</a>}
            <button type="button" className="btn btn--ghost settings-logout" disabled={signingOut}
              onClick={() => void handleSignOut()}>
              <Icon name="logout" size={17} /> {signingOut ? '正在退出…' : '退出登录'}
            </button>
          </div>
        </div>
      </section>
    </div>
  );
}
