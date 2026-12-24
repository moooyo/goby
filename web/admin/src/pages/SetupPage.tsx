import { useState } from 'react';
import type { FormEvent } from 'react';
import gobyIcon from '../assets/goby.svg';
import { AdminApiError } from '../api/adminClient';
import type {
  AdminClient,
  HealthResponse,
  InitializeSetupRequest,
  InitializeSetupResponse,
  LibraryKind,
} from '../api/adminClient';
import { AdminIcon } from '../components/AdminIcons';
import '../styles/setup.css';

export interface SetupPageProps {
  client: AdminClient;
  health: HealthResponse | null;
  theme?: 'dark' | 'light';
  onToggleTheme?: () => void;
  onInitialized: (session: InitializeSetupResponse) => void;
  onAlreadyInitialized: () => void;
}

const LIBRARY_KINDS: ReadonlyArray<{ value: LibraryKind; label: string }> = [
  { value: 'movie', label: '电影' },
  { value: 'tv', label: '剧集' },
  { value: 'music', label: '音乐' },
  { value: 'mixed', label: '混合媒体' },
];

const STEP_LABELS = ['创建管理员', '添加媒体库', '确认并初始化'] as const;

export function SetupPage({
  client,
  health,
  theme = 'dark',
  onToggleTheme,
  onInitialized,
  onAlreadyInitialized,
}: SetupPageProps) {
  const [step, setStep] = useState<0 | 1 | 2>(0);
  const [username, setUsername] = useState('admin');
  const [password, setPassword] = useState('');
  const [confirmPassword, setConfirmPassword] = useState('');
  const [showPassword, setShowPassword] = useState(false);
  const [showConfirmPassword, setShowConfirmPassword] = useState(false);
  const [includeLibrary, setIncludeLibrary] = useState(true);
  const [libraryName, setLibraryName] = useState('电影');
  const [libraryKind, setLibraryKind] = useState<LibraryKind>('movie');
  const [libraryPath, setLibraryPath] = useState('/media');
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const selectedKindLabel =
    LIBRARY_KINDS.find((opt) => opt.value === libraryKind)?.label ?? libraryKind;

  function validateStep0(): string | null {
    if (!username.trim()) {
      return '请输入管理员用户名。';
    }
    if (password.length < 8) {
      return '密码长度至少为 8 位字符。';
    }
    if (password !== confirmPassword) {
      return '两次输入的密码不一致，请检查。';
    }
    return null;
  }

  function validateStep1(): string | null {
    if (!includeLibrary) {
      return null;
    }
    if (!libraryName.trim() || !libraryPath.trim()) {
      return '请填写媒体库名称和媒体目录路径，或选择跳过此步骤。';
    }
    return null;
  }

  function handleNextFromStep0() {
    const err = validateStep0();
    if (err) {
      setError(err);
      return;
    }
    setError(null);
    setStep(1);
  }

  function handleNextFromStep1() {
    const err = validateStep1();
    if (err) {
      setError(err);
      return;
    }
    setError(null);
    setStep(2);
  }

  function handleSkipLibrary() {
    setIncludeLibrary(false);
    setError(null);
    setStep(2);
  }

  async function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (step === 0) {
      handleNextFromStep0();
      return;
    }
    if (step === 1) {
      handleNextFromStep1();
      return;
    }

    const step0Err = validateStep0();
    if (step0Err) {
      setError(step0Err);
      setStep(0);
      return;
    }
    const step1Err = validateStep1();
    if (step1Err) {
      setError(step1Err);
      setStep(1);
      return;
    }

    const req: InitializeSetupRequest = {
      username: username.trim(),
      password,
    };

    if (includeLibrary) {
      req.library_name = libraryName.trim();
      req.library_kind = libraryKind;
      req.library_path = libraryPath.trim();
    }

    setSubmitting(true);
    setError(null);
    try {
      const result = await client.initializeSetup(req);
      onInitialized(result);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 409) {
        onAlreadyInitialized();
        return;
      }
      if (err instanceof AdminApiError) {
        setError(err.message);
      } else if (err instanceof Error) {
        setError(err.message);
      } else {
        setError('服务器初始化失败，请稍后重试。');
      }
    } finally {
      setSubmitting(false);
    }
  }

  const healthDotClass =
    health === null ? 'is-idle' : health.status === 'ok' ? 'is-ok' : 'is-warn';
  const healthLabel =
    health === null
      ? '正在检查服务器状态…'
      : health.status === 'ok'
        ? `服务运行正常 · ${health.node_id}`
        : `服务状态异常 · ${health.node_id}`;

  return (
    <div className="auth-page">
      <div className="auth-glow" aria-hidden="true" />

      <div className="auth-brand">
        <img src={gobyIcon} alt="" className="brand-icon" width={28} height={28} />
        <div>
          <strong>Goby</strong>
          <small>服务器管理</small>
        </div>
      </div>

      {onToggleTheme && (
        <div className="auth-prefs">
          <button
            type="button"
            className="topbar-icon-btn"
            aria-label={theme === 'dark' ? '切换到浅色主题' : '切换到深色主题'}
            title={theme === 'dark' ? '切换到浅色主题' : '切换到深色主题'}
            onClick={onToggleTheme}
          >
            <AdminIcon name={theme === 'dark' ? 'sun' : 'moon'} size={17} />
          </button>
        </div>
      )}

      <section className="auth-card auth-card--wide" aria-labelledby="setup-title">
        <ol className="steps" aria-label="首次设置进度">
          {STEP_LABELS.map((label, idx) => (
            <li
              key={label}
              data-on={idx === step ? 'true' : undefined}
              data-done={idx < step ? 'true' : undefined}
              aria-current={idx === step ? 'step' : undefined}
            >
              {idx + 1}. {label}
            </li>
          ))}
        </ol>

        <div className="auth-eyebrow">首次设置</div>

        {error && (
          <div className="alert alert-err" role="alert">
            {error}
          </div>
        )}

        <form className="auth-form" onSubmit={handleSubmit} noValidate>
          {step === 0 && (
            <>
              <div>
                <h1 id="setup-title" className="auth-title">
                  创建管理员账户
                </h1>
                <p className="auth-sub">设置首个服务器管理员账户与独立的安全密码。</p>
              </div>

              <div className="field">
                <label htmlFor="setup-username">管理员用户名</label>
                <input
                  id="setup-username"
                  className="input"
                  type="text"
                  autoComplete="username"
                  spellCheck={false}
                  value={username}
                  onChange={(e) => {
                    setUsername(e.target.value);
                    if (error) setError(null);
                  }}
                  disabled={submitting}
                  required
                />
              </div>

              <div className="form-grid">
                <div className="field">
                  <label htmlFor="setup-password">密码（至少 8 位）</label>
                  <div className="password-field-wrap">
                    <input
                      id="setup-password"
                      className="input"
                      type={showPassword ? 'text' : 'password'}
                      autoComplete="new-password"
                      minLength={8}
                      value={password}
                      aria-invalid={password.length > 0 && password.length < 8 ? 'true' : undefined}
                      onChange={(e) => {
                        setPassword(e.target.value);
                        if (error) setError(null);
                      }}
                      disabled={submitting}
                      required
                    />
                    <button
                      type="button"
                      className="password-toggle-btn"
                      aria-label={showPassword ? '隐藏密码' : '显示密码'}
                      aria-pressed={showPassword}
                      onClick={() => setShowPassword((prev) => !prev)}
                      disabled={submitting}
                    >
                      <AdminIcon name={showPassword ? 'eyeOff' : 'eye'} size={16} />
                    </button>
                  </div>
                  {password.length > 0 && password.length < 8 && (
                    <span className="field-hint" role="alert" style={{ color: 'var(--err)' }}>
                      密码长度至少为 8 位字符（当前 {password.length} 位）。
                    </span>
                  )}
                </div>

                <div className="field">
                  <label htmlFor="setup-confirm-password">确认密码</label>
                  <div className="password-field-wrap">
                    <input
                      id="setup-confirm-password"
                      className="input"
                      type={showConfirmPassword ? 'text' : 'password'}
                      autoComplete="new-password"
                      minLength={8}
                      value={confirmPassword}
                      aria-invalid={
                        confirmPassword.length > 0 && password !== confirmPassword
                          ? 'true'
                          : undefined
                      }
                      onChange={(e) => {
                        setConfirmPassword(e.target.value);
                        if (error) setError(null);
                      }}
                      disabled={submitting}
                      required
                    />
                    <button
                      type="button"
                      className="password-toggle-btn"
                      aria-label={showConfirmPassword ? '隐藏确认密码' : '显示确认密码'}
                      aria-pressed={showConfirmPassword}
                      onClick={() => setShowConfirmPassword((prev) => !prev)}
                      disabled={submitting}
                    >
                      <AdminIcon name={showConfirmPassword ? 'eyeOff' : 'eye'} size={16} />
                    </button>
                  </div>
                  {confirmPassword.length > 0 && password !== confirmPassword && (
                    <span className="field-hint" role="alert" style={{ color: 'var(--err)' }}>
                      两次输入的密码不一致，请检查。
                    </span>
                  )}
                </div>
              </div>

              <button type="submit" className="auth-submit" disabled={submitting}>
                下一步：添加媒体库
              </button>
            </>
          )}

          {step === 1 && (
            <>
              <div>
                <h1 id="setup-title" className="auth-title">
                  添加首个媒体库（可选）
                </h1>
                <p className="auth-sub">
                  可现在注册一个媒体库并在初始化后立即开始首次扫描，也可以稍后在控制台添加。
                </p>
              </div>

              <label className="checkbox-row" htmlFor="setup-include-library">
                <input
                  id="setup-include-library"
                  type="checkbox"
                  checked={includeLibrary}
                  onChange={(e) => {
                    setIncludeLibrary(e.target.checked);
                    if (error) setError(null);
                  }}
                  disabled={submitting}
                />
                <span>创建初始媒体库并立即开始首次扫描</span>
              </label>

              {includeLibrary && (
                <div className="form-grid">
                  <div className="field">
                    <label htmlFor="setup-library-name">媒体库名称</label>
                    <input
                      id="setup-library-name"
                      className="input"
                      type="text"
                      value={libraryName}
                      onChange={(e) => {
                        setLibraryName(e.target.value);
                        if (error) setError(null);
                      }}
                      disabled={submitting}
                      required
                    />
                  </div>

                  <div className="field">
                    <label htmlFor="setup-library-kind">内容类型</label>
                    <select
                      id="setup-library-kind"
                      className="select"
                      value={libraryKind}
                      onChange={(e) => setLibraryKind(e.target.value as LibraryKind)}
                      disabled={submitting}
                    >
                      {LIBRARY_KINDS.map((opt) => (
                        <option key={opt.value} value={opt.value}>
                          {opt.label}
                        </option>
                      ))}
                    </select>
                  </div>

                  <div className="field field-wide">
                    <label htmlFor="setup-library-path">媒体目录路径</label>
                    <input
                      id="setup-library-path"
                      className="input mono"
                      type="text"
                      placeholder="/media"
                      value={libraryPath}
                      onChange={(e) => {
                        setLibraryPath(e.target.value);
                        if (error) setError(null);
                      }}
                      disabled={submitting}
                      required
                    />
                    <span className="field-help">填写服务器可读取的媒体目录绝对路径。</span>
                  </div>
                </div>
              )}

              <div className="setup-step-actions">
                <button
                  type="button"
                  className="btn btn-ghost"
                  onClick={() => {
                    setError(null);
                    setStep(0);
                  }}
                  disabled={submitting}
                >
                  上一步
                </button>
                <div className="setup-step-actions-right">
                  {includeLibrary && (
                    <button
                      type="button"
                      className="btn btn-ghost"
                      onClick={handleSkipLibrary}
                      disabled={submitting}
                    >
                      暂时跳过
                    </button>
                  )}
                  <button type="submit" className="btn btn-primary" disabled={submitting}>
                    下一步：确认配置
                  </button>
                </div>
              </div>
            </>
          )}

          {step === 2 && (
            <>
              <div>
                <h1 id="setup-title" className="auth-title">
                  确认并初始化
                </h1>
                <p className="auth-sub">请确认以下初始配置，初始化完成后将自动进入管理控制台。</p>
              </div>

              <dl className="auth-kv">
                <div>
                  <dt>管理员账户</dt>
                  <dd>{username.trim()}</dd>
                </div>
                <div>
                  <dt>初始媒体库</dt>
                  <dd>
                    {includeLibrary ? (
                      <>
                        {libraryName.trim()}（{selectedKindLabel}）
                        <div className="muted-mono">{libraryPath.trim()}</div>
                      </>
                    ) : (
                      <span className="muted">暂不创建，登录后再添加</span>
                    )}
                  </dd>
                </div>
                <div>
                  <dt>服务器状态</dt>
                  <dd style={{ display: 'inline-flex', alignItems: 'center', gap: '8px' }}>
                    <span className={`status-dot ${healthDotClass}`} />
                    <span>{healthLabel}</span>
                  </dd>
                </div>
              </dl>

              <div className="setup-step-actions">
                <button
                  type="button"
                  className="btn btn-ghost"
                  onClick={() => {
                    setError(null);
                    setStep(1);
                  }}
                  disabled={submitting}
                >
                  上一步
                </button>
                <button type="submit" className="btn btn-primary" disabled={submitting}>
                  {submitting ? '正在初始化服务器…' : '完成设置并登录'}
                </button>
              </div>
            </>
          )}
        </form>

        <div className="auth-foot">
          <span>仅首次启动时需要初始化</span>
          <span className="mono">Goby</span>
        </div>
      </section>
    </div>
  );
}
