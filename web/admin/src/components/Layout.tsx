import { useCallback, useEffect, useRef, useState } from 'react';
import type { ReactNode } from 'react';
import { useModalFocusTrap } from '@goby/shared/modalFocusTrap';
import type { RealtimeStatus } from '@goby/shared/realtimeEvents';
import gobyIcon from '../assets/goby.svg';
import type { HealthResponse, User } from '../api/adminClient';
import type { AdminSection } from '../router';
import { AdminIcon, type AdminIconName } from './AdminIcons';

export type { AdminSection };

export interface NavBadges {
  readonly activeStreams?: number;
  readonly healthIssues?: number;
  readonly activeJobs?: number;
}

export interface PendingAttentionItem {
  readonly id: string;
  readonly severity: 'err' | 'warn';
  readonly title: string;
  readonly detail: string;
  readonly onAction?: () => void;
}

export interface LayoutProps {
  section: AdminSection;
  onSelectSection: (next: AdminSection) => void;
  onOpenCommandPalette?: () => void;
  badges?: NavBadges;
  pendingItems?: readonly PendingAttentionItem[];
  onRefreshPending?: () => void;
  dataUpdatedAt?: number | null;
  healthError?: boolean;
  healthUpdatedAt?: number | null;
  user: User;
  health: HealthResponse | null;
  realtimeStatus?: RealtimeStatus;
  theme: 'dark' | 'light';
  onToggleTheme: () => void;
  onLogout: () => void;
  children: ReactNode;
}

interface NavItemSpec {
  readonly id: AdminSection;
  readonly label: string;
  readonly icon: AdminIconName;
}

interface NavGroupSpec {
  readonly label?: string;
  readonly items: readonly NavItemSpec[];
}

const NAV_GROUPS: readonly NavGroupSpec[] = [
  {
    items: [{ id: 'overview', label: '概览', icon: 'overview' }],
  },
  {
    label: '内容管理',
    items: [
      { id: 'libraries', label: '媒体库', icon: 'libraries' },
      { id: 'metadata', label: '元数据与版本', icon: 'metadata' },
      { id: 'diagnostics', label: '媒体健康', icon: 'diagnostics' },
    ],
  },
  {
    label: '访问与运行',
    items: [
      { id: 'users', label: '用户与权限', icon: 'users' },
      { id: 'playback', label: '播放诊断', icon: 'playback' },
    ],
  },
];

const NAV_ITEM_MAP: Readonly<Record<AdminSection, NavItemSpec>> = {
  overview: { id: 'overview', label: '概览', icon: 'overview' },
  libraries: { id: 'libraries', label: '媒体库', icon: 'libraries' },
  metadata: { id: 'metadata', label: '元数据与版本', icon: 'metadata' },
  diagnostics: { id: 'diagnostics', label: '媒体健康', icon: 'diagnostics' },
  users: { id: 'users', label: '用户与权限', icon: 'users' },
  playback: { id: 'playback', label: '播放诊断', icon: 'playback' },
};

function detectCompactViewport(): boolean {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') {
    return false;
  }
  return window.matchMedia('(max-width: 1239px)').matches;
}

function formatClockHMS(ts: number): string {
  const d = new Date(ts);
  const hh = String(d.getHours()).padStart(2, '0');
  const mm = String(d.getMinutes()).padStart(2, '0');
  const ss = String(d.getSeconds()).padStart(2, '0');
  return `${hh}:${mm}:${ss}`;
}

function formatClockHM(ts: number): string {
  const d = new Date(ts);
  const hh = String(d.getHours()).padStart(2, '0');
  const mm = String(d.getMinutes()).padStart(2, '0');
  return `${hh}:${mm}`;
}

function setElementInert(el: HTMLElement | null, inert: boolean): void {
  if (!el) return;
  const target = el as HTMLElement & { inert: boolean };
  target.inert = inert;
  if (inert) {
    target.setAttribute('inert', '');
  } else {
    target.removeAttribute('inert');
  }
}

export function Layout({
  section,
  onSelectSection,
  onOpenCommandPalette,
  badges,
  pendingItems = [],
  onRefreshPending,
  dataUpdatedAt,
  healthError = false,
  healthUpdatedAt,
  user,
  health,
  realtimeStatus = 'disconnected',
  theme,
  onToggleTheme,
  onLogout,
  children,
}: LayoutProps) {
  const [drawerOpen, setDrawerOpen] = useState(false);
  const [isCompactViewport, setIsCompactViewport] = useState(detectCompactViewport);
  const [openMenu, setOpenMenu] = useState<'attn' | 'account' | null>(null);

  const sidebarRef = useRef<HTMLElement | null>(null);
  const workspaceRef = useRef<HTMLDivElement | null>(null);
  const topbarRef = useRef<HTMLElement | null>(null);

  const closeDrawer = useCallback(() => setDrawerOpen(false), []);

  useEffect(() => {
    if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') {
      return undefined;
    }
    const mq = window.matchMedia('(max-width: 1239px)');
    const handleChange = () => {
      const compact = mq.matches;
      setIsCompactViewport(compact);
      if (!compact) {
        setDrawerOpen(false);
      }
    };
    handleChange();
    mq.addEventListener('change', handleChange);
    return () => {
      mq.removeEventListener('change', handleChange);
    };
  }, []);

  const sidebarHiddenOnCompact = isCompactViewport && !drawerOpen;
  const workspaceInertOnCompact = isCompactViewport && drawerOpen;

  // Keep closed drawer unreachable by keyboard and make background workspace inert while drawer is open.
  useEffect(() => {
    setElementInert(sidebarRef.current, sidebarHiddenOnCompact);
  }, [sidebarHiddenOnCompact]);

  useEffect(() => {
    setElementInert(workspaceRef.current, workspaceInertOnCompact);
  }, [workspaceInertOnCompact]);

  useModalFocusTrap({
    active: isCompactViewport && drawerOpen,
    containerRef: sidebarRef,
    onEscape: closeDrawer,
  });

  // Close topbar popovers on outside click or Escape.
  useEffect(() => {
    if (!openMenu) {
      return undefined;
    }
    const handlePointerDown = (event: MouseEvent) => {
      if (topbarRef.current && !topbarRef.current.contains(event.target as Node)) {
        setOpenMenu(null);
      }
    };
    const handleKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') {
        event.preventDefault();
        setOpenMenu(null);
      }
    };
    document.addEventListener('mousedown', handlePointerDown);
    document.addEventListener('keydown', handleKeyDown);
    return () => {
      document.removeEventListener('mousedown', handlePointerDown);
      document.removeEventListener('keydown', handleKeyDown);
    };
  }, [openMenu]);

  const activeNav = NAV_ITEM_MAP[section] ?? NAV_ITEM_MAP.overview;
  const avatarInitial = (user.username.trim().charAt(0) || 'A').toUpperCase();
  const roleLabel = user.role === 'admin' ? '管理员' : '普通用户';
  const realtimeLabel =
    realtimeStatus === 'connected'
      ? '实时同步 (SSE)'
      : realtimeStatus === 'connecting'
        ? '连接实时同步…'
        : '定时刷新';

  const nodeRealtimeSummary = [health?.node_id?.trim(), realtimeLabel]
    .filter(Boolean)
    .join(' · ');

  // Fixes #4: neutral gray dot before first server health check completes; preserve previous timestamp on error.
  let statusDotClass = 'is-idle';
  let statusPrimary = '正在检查服务器状态…';
  let statusSecondary = '';
  if (health === null) {
    if (healthError) {
      statusDotClass = 'is-warn';
      statusPrimary = '服务状态异常';
      statusSecondary = '无法连接服务器';
    }
  } else if (healthError) {
    statusDotClass = 'is-warn';
    statusPrimary = '刷新失败';
    statusSecondary = healthUpdatedAt
      ? `显示 ${formatClockHM(healthUpdatedAt)} 的上次结果`
      : nodeRealtimeSummary;
  } else if (health.status === 'ok') {
    statusDotClass = 'is-ok';
    statusPrimary = '服务运行正常';
    statusSecondary = nodeRealtimeSummary;
  } else {
    statusDotClass = 'is-warn';
    statusPrimary = '服务状态异常';
    statusSecondary = nodeRealtimeSummary;
  }

  function handleNavClick(next: AdminSection) {
    setDrawerOpen(false);
    setOpenMenu(null);
    onSelectSection(next);
  }

  return (
    <div className="admin-shell">
      {drawerOpen && (
        <div
          className="mobile-drawer-backdrop"
          role="presentation"
          onClick={closeDrawer}
        />
      )}

      <aside
        ref={sidebarRef}
        id="admin-sidebar-nav"
        className={`admin-sidebar${drawerOpen ? ' is-open' : ''}`}
        aria-label="管理导航"
        aria-hidden={sidebarHiddenOnCompact ? 'true' : undefined}
      >
        <div className="brand-block">
          <img src={gobyIcon} alt="" className="brand-icon" width={28} height={28} />
          <div className="brand-copy">
            <div className="brand-title">Goby</div>
            <div className="brand-sub">服务器管理</div>
          </div>
          <button
            type="button"
            className="topbar-icon-btn sidebar-close-btn"
            aria-label="关闭导航"
            onClick={closeDrawer}
          >
            <AdminIcon name="close" size={17} />
          </button>
        </div>

        {onOpenCommandPalette && (
          <button
            type="button"
            className="sidebar-cmdk-btn"
            data-testid="open-command-palette"
            aria-label="搜索或跳转"
            onClick={() => {
              setDrawerOpen(false);
              setOpenMenu(null);
              onOpenCommandPalette();
            }}
          >
            <AdminIcon name="search" size={15} />
            <span>搜索或跳转</span>
            <kbd className="cmdk-kbd">⌘K</kbd>
          </button>
        )}

        <nav className="nav-list" aria-label="主导航">
          {NAV_GROUPS.map((group, idx) => (
            <div key={group.label ?? `group-${idx}`}>
              {group.label && <div className="nav-group-label">{group.label}</div>}
              {group.items.map((item) => {
                const active = item.id === section;
                const streamCount = item.id === 'playback' ? badges?.activeStreams ?? 0 : 0;
                const issueCount = item.id === 'diagnostics' ? badges?.healthIssues ?? 0 : 0;
                const jobCount = item.id === 'libraries' ? badges?.activeJobs ?? 0 : 0;
                return (
                  <button
                    key={item.id}
                    type="button"
                    className={`nav-item${active ? ' is-active' : ''}`}
                    aria-current={active ? 'page' : undefined}
                    onClick={() => handleNavClick(item.id)}
                  >
                    <AdminIcon name={item.icon} size={16} />
                    <span className="nav-label">{item.label}</span>
                    {streamCount > 0 && (
                      <span
                        className="nav-badge nav-badge--live"
                        data-testid="nav-badge-playback"
                        title={`当前有 ${streamCount} 路活跃播放`}
                      >
                        {streamCount}
                      </span>
                    )}
                    {jobCount > 0 && (
                      <span
                        className="nav-badge nav-badge--live"
                        data-testid="nav-badge-libraries"
                        title={`当前有 ${jobCount} 个运行中的任务`}
                      >
                        {jobCount}
                      </span>
                    )}
                    {issueCount > 0 && (
                      <span
                        className="nav-badge nav-badge--warn"
                        data-testid="nav-badge-diagnostics"
                        title={`有 ${issueCount} 项媒体健康问题待处理`}
                      >
                        {issueCount > 999 ? '999+' : issueCount}
                      </span>
                    )}
                  </button>
                );
              })}
            </div>
          ))}
        </nav>

        <div className="sidebar-footer">
          <div className="node-status-card" role="status">
            <div className="node-status-head">
              <span className={`status-dot ${statusDotClass}`} />
              <span>{statusPrimary}</span>
            </div>
            {statusSecondary && <div className="node-status-sub">{statusSecondary}</div>}
          </div>
        </div>
      </aside>

      <div
        ref={workspaceRef}
        className="admin-workspace"
        aria-hidden={workspaceInertOnCompact ? 'true' : undefined}
      >
        <header ref={topbarRef} className="admin-topbar">
          <button
            type="button"
            className="topbar-icon-btn topbar-menu-btn"
            aria-label="打开导航"
            aria-expanded={drawerOpen}
            aria-controls="admin-sidebar-nav"
            onClick={() => {
              setOpenMenu(null);
              setDrawerOpen(true);
            }}
          >
            <AdminIcon name="menu" size={19} />
          </button>

          <nav className="topbar-crumb" aria-label="当前位置">
            <button
              type="button"
              className="topbar-crumb-root"
              onClick={() => handleNavClick('overview')}
            >
              服务器管理
            </button>
            <AdminIcon name="chevronRight" size={12} className="topbar-crumb-sep" />
            <strong className="topbar-crumb-current">{activeNav.label}</strong>
          </nav>

          <div className="topbar-spacer" />

          {typeof dataUpdatedAt === 'number' && dataUpdatedAt > 0 && (
            <span className="topbar-updated">数据更新于 {formatClockHMS(dataUpdatedAt)}</span>
          )}

          <button
            type="button"
            className="topbar-icon-btn topbar-theme-btn"
            aria-label={theme === 'dark' ? '切换浅色主题' : '切换深色主题'}
            title={theme === 'dark' ? '切换浅色主题' : '切换深色主题'}
            onClick={onToggleTheme}
          >
            <AdminIcon name={theme === 'dark' ? 'sun' : 'moon'} size={17} />
          </button>

          <button
            type="button"
            className="topbar-icon-btn"
            aria-label={
              pendingItems.length > 0 ? `需要留意（${pendingItems.length} 项）` : '需要留意'
            }
            aria-expanded={openMenu === 'attn'}
            aria-haspopup="dialog"
            onClick={() => setOpenMenu((cur) => (cur === 'attn' ? null : 'attn'))}
          >
            <AdminIcon name="bell" size={17} />
            {pendingItems.length > 0 && <i className="topbar-bell-dot" aria-hidden="true" />}
          </button>

          <button
            type="button"
            className="topbar-avatar-btn"
            aria-label={`账户：${user.username}`}
            aria-expanded={openMenu === 'account'}
            aria-haspopup="menu"
            onClick={() => setOpenMenu((cur) => (cur === 'account' ? null : 'account'))}
          >
            {avatarInitial}
          </button>

          {openMenu === 'attn' && (
            <div className="topbar-popover topbar-popover--attn" role="dialog" aria-label="需要留意">
              <h2 className="attn-head">
                <span>需要留意</span>
                <span className="attn-head-count">{pendingItems.length}</span>
              </h2>
              {pendingItems.length === 0 ? (
                <p className="attn-empty">暂无待处理事项。服务状态、扫描任务与媒体检查均正常。</p>
              ) : (
                pendingItems.map((item) => (
                  <button
                    key={item.id}
                    type="button"
                    className="attn-entry"
                    onClick={() => {
                      setOpenMenu(null);
                      item.onAction?.();
                    }}
                  >
                    <AdminIcon
                      name="alert"
                      size={16}
                      className={`attn-entry-icon${item.severity === 'err' ? ' is-err' : ''}`}
                    />
                    <span className="attn-entry-copy">
                      <strong>{item.title}</strong>
                      <small>{item.detail}</small>
                    </span>
                    <AdminIcon name="chevronRight" size={15} className="attn-entry-arrow" />
                  </button>
                ))
              )}
              <div className="attn-foot">
                {onRefreshPending && (
                  <button
                    type="button"
                    className="attn-foot-btn"
                    onClick={() => {
                      onRefreshPending();
                      setOpenMenu(null);
                    }}
                  >
                    <AdminIcon name="refresh" size={13} />
                    <span>刷新检查</span>
                  </button>
                )}
                <button
                  type="button"
                  className="attn-foot-btn"
                  onClick={() => handleNavClick('diagnostics')}
                >
                  <span>媒体健康</span>
                  <AdminIcon name="chevronRight" size={13} />
                </button>
              </div>
            </div>
          )}

          {openMenu === 'account' && (
            <div className="topbar-popover topbar-popover--account" role="menu" aria-label="账户菜单">
              <div className="acct-id">
                <span className="acct-id-avatar" aria-hidden="true">
                  {avatarInitial}
                </span>
                <div className="acct-id-meta">
                  <strong>{user.username}</strong>
                  <span>
                    {roleLabel}
                    {health?.node_id ? ` · ${health.node_id}` : ''}
                  </span>
                </div>
              </div>

              <div className="acct-prefs">
                <span>外观</span>
                <div className="mini-seg" role="group" aria-label="外观主题">
                  <button
                    type="button"
                    role="menuitemradio"
                    aria-checked={theme === 'dark'}
                    onClick={() => {
                      if (theme !== 'dark') onToggleTheme();
                    }}
                  >
                    深色
                  </button>
                  <button
                    type="button"
                    role="menuitemradio"
                    aria-checked={theme === 'light'}
                    onClick={() => {
                      if (theme !== 'light') onToggleTheme();
                    }}
                  >
                    浅色
                  </button>
                </div>
              </div>

              <a
                role="menuitem"
                className="acct-action"
                href="/"
                target="_blank"
                rel="noopener noreferrer"
                onClick={() => setOpenMenu(null)}
              >
                <AdminIcon name="externalLink" size={15} />
                <span>打开播放端</span>
              </a>

              <button
                type="button"
                role="menuitem"
                className="acct-action acct-action--danger"
                onClick={() => {
                  setOpenMenu(null);
                  onLogout();
                }}
              >
                <AdminIcon name="logout" size={15} />
                <span>退出登录</span>
              </button>
            </div>
          )}
        </header>

        <main className="admin-main">{children}</main>
      </div>
    </div>
  );
}
