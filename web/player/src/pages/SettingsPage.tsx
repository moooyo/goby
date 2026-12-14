import { useEffect, useState, type FormEvent } from 'react';
import { api, type PlayerAuthSession, type UserSessionItem } from '../lib/api.ts';
import {
  DEFAULT_USER_PREFS,
  LANGUAGE_OPTIONS,
  parseUserPrefs,
  toUiPrefsPatch,
  type UserPlaybackPrefs,
} from '../lib/preferences.ts';
import { effectiveDownloads } from '../lib/downloadMeter.ts';
import { Icon } from '../components/Icons';

interface SettingsPageProps {
  session: PlayerAuthSession;
  onBack: () => void;
  onNotify: (message: string) => void;
}

function formatSessionTime(iso: string): string {
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return iso;
  return date.toLocaleString();
}

export function SettingsPage({ session, onBack, onNotify }: SettingsPageProps) {
  const [prefs, setPrefs] = useState<UserPlaybackPrefs>(() =>
    parseUserPrefs(session.user.ui_prefs as Record<string, unknown> | undefined),
  );
  const [savingPrefs, setSavingPrefs] = useState(false);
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
          onNotify('Unable to load active sessions.');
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
      onNotify('Preferences saved.');
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Unable to save preferences.');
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
      onNotify('Preferences reset to defaults.');
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Unable to reset preferences.');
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
      onNotify('Device signed out.');
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Unable to sign out device.');
    } finally {
      setRevokingId(null);
    }
  }

  async function handleChangePassword(event: FormEvent) {
    event.preventDefault();
    setPwError('');
    if (!currentPassword) {
      setPwError('Current password is required.');
      return;
    }
    if (newPassword.length < 8) {
      setPwError('New password must be at least 8 characters.');
      return;
    }
    if (newPassword !== confirmPassword) {
      setPwError('New passwords do not match.');
      return;
    }
    setPwSaving(true);
    try {
      await api.changePassword(currentPassword, newPassword);
      setCurrentPassword('');
      setNewPassword('');
      setConfirmPassword('');
      onNotify('Password updated. Other devices have been signed out.');
    } catch (err) {
      setPwError(err instanceof Error ? err.message : 'Unable to change password.');
    } finally {
      setPwSaving(false);
    }
  }

  return (
    <div className="page page--settings">
      <header className="page-header">
        <div>
          <button type="button" className="btn btn--ghost settings-back-btn" onClick={onBack}>
            <Icon name="back" size={16} />
            <span>Back</span>
          </button>
          <h1>Account &amp; Playback Settings</h1>
          <p className="page-header__meta">
            Signed in as <strong>{session.user.username}</strong> ({session.user.role})
            {session.user.allow_download ? ' · Original downloads enabled' : ''}
          </p>
        </div>
      </header>

      <div className="settings-grid">
        <section className="settings-card" aria-label="Playback and subtitle preferences">
          <h2>Playback &amp; Subtitle Preferences</h2>
          <form className="settings-form" onSubmit={handleSavePreferences}>
            <div className="settings-row">
              <label className="settings-field">
                <span>Preferred Audio Language</span>
                <select
                  aria-label="Preferred Audio Language"
                  value={prefs.preferred_audio_lang}
                  onChange={(e) =>
                    setPrefs((p) => ({ ...p, preferred_audio_lang: e.target.value }))
                  }
                >
                  <option value="">Auto (track default)</option>
                  {LANGUAGE_OPTIONS.map((opt) => (
                    <option key={opt.code} value={opt.code}>
                      {opt.label}
                    </option>
                  ))}
                </select>
              </label>

              <label className="settings-field">
                <span>Preferred Subtitle Language</span>
                <select
                  aria-label="Preferred Subtitle Language"
                  value={prefs.preferred_sub_lang}
                  onChange={(e) =>
                    setPrefs((p) => ({ ...p, preferred_sub_lang: e.target.value }))
                  }
                >
                  <option value="">Auto (track default)</option>
                  <option value="off">Always Off</option>
                  {LANGUAGE_OPTIONS.map((opt) => (
                    <option key={opt.code} value={opt.code}>
                      {opt.label}
                    </option>
                  ))}
                </select>
              </label>
            </div>

            <label className="settings-field">
              <span>Parallel video buffering</span>
              <select
                aria-label="Parallel video buffering"
                aria-describedby="parallel-buffering-help"
                disabled={parallelLimit === null || parallelLimit === 1}
                value={effectiveDownloads(prefs.parallel_downloads, parallelLimit ?? 1)}
                onChange={(e) => setPrefs((p) => ({ ...p, parallel_downloads: Number(e.target.value) }))}
              >
                <option value={1}>Off — 1 download</option>
                {[2, 3, 4].filter((n) => n <= (parallelLimit ?? 1)).map((n) => (
                  <option key={n} value={n}>{n} downloads</option>
                ))}
              </select>
              <small id="parallel-buffering-help">
                {parallelLimit === null ? 'Checking server policy…' : parallelLimit === 1
                  ? 'Only one video download is available on this server. Your saved preference is unchanged.'
                  : <>
                      Server limit: {parallelLimit} downloads per playback.{' '}
                      {prefs.parallel_downloads > parallelLimit && `Your preference of ${prefs.parallel_downloads} is retained. `}
                      Compatible direct files over HTTPS and segmented video can use parallel downloads.
                      Seeking may use extra data. Transcoded video stays sequential.
                    </>}
              </small>
            </label>

            <div className="settings-toggles">
              <label className="settings-checkbox">
                <input
                  type="checkbox"
                  checked={prefs.auto_play_next}
                  onChange={(e) =>
                    setPrefs((p) => ({ ...p, auto_play_next: e.target.checked }))
                  }
                />
                <span>Auto-play next episode when credits start</span>
              </label>

              <label className="settings-checkbox">
                <input
                  type="checkbox"
                  checked={prefs.auto_skip_intro}
                  onChange={(e) =>
                    setPrefs((p) => ({ ...p, auto_skip_intro: e.target.checked }))
                  }
                />
                <span>Automatically skip Intro markers</span>
              </label>

              <label className="settings-checkbox">
                <input
                  type="checkbox"
                  checked={prefs.auto_skip_credits}
                  onChange={(e) =>
                    setPrefs((p) => ({ ...p, auto_skip_credits: e.target.checked }))
                  }
                />
                <span>Automatically skip Credits markers</span>
              </label>
            </div>

            <div className="settings-subtitle-style">
              <h3>Text Subtitle Appearance (WebVTT / SRT)</h3>
              <div className="settings-row">
                <label className="settings-field">
                  <span>Font Size ({Math.round(prefs.subtitle_font_scale * 100)}%)</span>
                  <input
                    type="range"
                    aria-label="Subtitle font size"
                    min={0.75}
                    max={1.75}
                    step={0.05}
                    value={prefs.subtitle_font_scale}
                    onChange={(e) =>
                      setPrefs((p) => ({ ...p, subtitle_font_scale: Number(e.target.value) }))
                    }
                  />
                </label>

                <label className="settings-field">
                  <span>Background Opacity ({Math.round(prefs.subtitle_bg_opacity * 100)}%)</span>
                  <input
                    type="range"
                    aria-label="Subtitle background opacity"
                    min={0}
                    max={1}
                    step={0.05}
                    value={prefs.subtitle_bg_opacity}
                    onChange={(e) =>
                      setPrefs((p) => ({ ...p, subtitle_bg_opacity: Number(e.target.value) }))
                    }
                  />
                </label>

                <label className="settings-field">
                  <span>Bottom Offset ({prefs.subtitle_bottom_offset}%)</span>
                  <input
                    type="range"
                    aria-label="Subtitle bottom offset"
                    min={0}
                    max={16}
                    step={1}
                    value={prefs.subtitle_bottom_offset}
                    onChange={(e) =>
                      setPrefs((p) => ({ ...p, subtitle_bottom_offset: Number(e.target.value) }))
                    }
                  />
                </label>

                <label className="settings-field">
                  <span>HDR Brightness ({Math.round(prefs.subtitle_brightness * 100)}%)</span>
                  <input
                    type="range"
                    aria-label="Subtitle brightness"
                    min={0.5}
                    max={1}
                    step={0.05}
                    value={prefs.subtitle_brightness}
                    onChange={(e) =>
                      setPrefs((p) => ({ ...p, subtitle_brightness: Number(e.target.value) }))
                    }
                  />
                </label>
              </div>

              <div
                className="subtitle-preview"
                style={{ paddingBottom: `${12 + prefs.subtitle_bottom_offset * 2}px` }}
              >
                <span
                  className="subtitle-preview__sample"
                  style={{
                    fontSize: `${Math.round(16 * prefs.subtitle_font_scale)}px`,
                    backgroundColor: `rgba(0, 0, 0, ${prefs.subtitle_bg_opacity})`,
                    color: `hsl(0 0% ${Math.round(prefs.subtitle_brightness * 100)}%)`,
                  }}
                >
                  Sample subtitle line · 示例字幕样式预览
                </span>
              </div>
            </div>

            <div className="settings-actions">
              <button type="submit" className="btn btn--primary" disabled={savingPrefs}>
                {savingPrefs ? 'Saving…' : 'Save Preferences'}
              </button>
              <button
                type="button"
                className="btn btn--ghost"
                disabled={savingPrefs}
                onClick={handleResetPreferences}
              >
                Reset Defaults
              </button>
            </div>
          </form>
        </section>

        <section className="settings-card" aria-label="Active devices and sessions">
          <h2>Active Devices &amp; Sessions</h2>
          <p className="muted">
            Signing out a remote device disconnects it immediately via real-time session revocation.
          </p>
          {sessionsLoading ? (
            <p className="muted">Loading sessions…</p>
          ) : sessions.length === 0 ? (
            <p className="muted">No active sessions found.</p>
          ) : (
            <ul className="session-list">
              {sessions.map((s) => (
                <li key={s.id} className="session-item">
                  <div className="session-item__info">
                    <div className="session-item__title">
                      <strong>{s.client_name || 'Goby Client'}</strong>
                      {s.is_current && <span className="session-badge">Current Device</span>}
                    </div>
                    <div className="session-item__meta">
                      <span>{s.protocol}</span>
                      {s.device_id ? <span>Device: {s.device_id.slice(0, 16)}</span> : null}
                      <span>Last active: {formatSessionTime(s.last_seen_at)}</span>
                    </div>
                  </div>
                  {!s.is_current && (
                    <button
                      type="button"
                      className="btn btn--ghost"
                      disabled={revokingId === s.id}
                      onClick={() => handleRevokeSession(s)}
                    >
                      {revokingId === s.id ? 'Signing out…' : 'Sign Out Device'}
                    </button>
                  )}
                </li>
              ))}
            </ul>
          )}
        </section>

        <section className="settings-card" aria-label="Change password">
          <h2>Change Password</h2>
          <p className="muted">
            Updating your password keeps this device signed in and signs out all other devices.
          </p>
          <form className="settings-form" onSubmit={handleChangePassword}>
            <label className="settings-field">
              <span>Current Password</span>
              <input
                type="password"
                autoComplete="current-password"
                value={currentPassword}
                onChange={(e) => setCurrentPassword(e.target.value)}
                required
              />
            </label>
            <label className="settings-field">
              <span>New Password (min 8 characters)</span>
              <input
                type="password"
                autoComplete="new-password"
                minLength={8}
                value={newPassword}
                onChange={(e) => setNewPassword(e.target.value)}
                required
              />
            </label>
            <label className="settings-field">
              <span>Confirm New Password</span>
              <input
                type="password"
                autoComplete="new-password"
                minLength={8}
                value={confirmPassword}
                onChange={(e) => setConfirmPassword(e.target.value)}
                required
              />
            </label>
            {pwError && (
              <p className="alert alert--error" role="alert">
                {pwError}
              </p>
            )}
            <div className="settings-actions">
              <button type="submit" className="btn btn--primary" disabled={pwSaving}>
                {pwSaving ? 'Updating…' : 'Update Password'}
              </button>
            </div>
          </form>
        </section>
      </div>
    </div>
  );
}
