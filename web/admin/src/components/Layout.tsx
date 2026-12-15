import { useEffect, useRef, useState } from 'react';
import type { ReactNode } from 'react';
import gobyIcon from '../assets/goby.svg';
import type { AdminUser, HealthResponse } from '../api/adminClient';
import type { AdminRealtimeStatus } from '../lib/events';
import type { AdminSection } from '../router';

export type { AdminSection };

export interface NavBadges {
  readonly activeStreams?: number;
  readonly healthIssues?: number;
  readonly activeJobs?: number;
}

export interface LayoutProps {
  section: AdminSection;
  onSelectSection: (next: AdminSection) => void;
  onOpenCommandPalette?: () => void;
  badges?: NavBadges;
  user: AdminUser;
  health: HealthResponse | null;
  realtimeStatus?: AdminRealtimeStatus;
  theme: 'dark' | 'light';
  onToggleTheme: () => void;
  onLogout: () => void;
  children: ReactNode;
}

const NAV_ITEMS: ReadonlyArray<{ id: AdminSection; label: string; hint: string }> = [
  { id: 'overview', label: 'Overview', hint: 'Health & runtime' },
  { id: 'users', label: 'Users & RBAC', hint: 'Policies & sessions' },
  { id: 'libraries', label: 'Libraries', hint: 'Media roots & scan jobs' },
  { id: 'metadata', label: 'Metadata', hint: 'goby.meta.v1 & codecs' },
  { id: 'diagnostics', label: 'Media Health', hint: 'Unmatched, probes & missing' },
  { id: 'playback', label: 'Active Playback', hint: 'Live streams & diagnostics' },
];

function detectMobileViewport(): boolean {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') {
    return false;
  }
  return window.matchMedia('(max-width: 900px)').matches;
}

export function Layout({
  section,
  onSelectSection,
  onOpenCommandPalette,
  badges,
  user,
  health,
  realtimeStatus = 'disconnected',
  theme,
  onToggleTheme,
  onLogout,
  children,
}: LayoutProps) {
  const [drawerOpen, setDrawerOpen] = useState(false);
  const [isMobileViewport, setIsMobileViewport] = useState(detectMobileViewport);
  const sidebarRef = useRef<HTMLElement | null>(null);
  const menuButtonRef = useRef<HTMLButtonElement | null>(null);
  const wasDrawerOpenRef = useRef(false);

  useEffect(() => {
    if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') {
      return undefined;
    }
    const mq = window.matchMedia('(max-width: 900px)');
    const handleChange = () => {
      const mobile = mq.matches;
      setIsMobileViewport(mobile);
      if (!mobile) {
        setDrawerOpen(false);
      }
    };
    handleChange();
    mq.addEventListener('change', handleChange);
    return () => {
      mq.removeEventListener('change', handleChange);
    };
  }, []);

  const sidebarHiddenOnMobile = isMobileViewport && !drawerOpen;

  // Apply native inert property/attribute so closed mobile drawer controls are unreachable by Tab.
  useEffect(() => {
    const el = sidebarRef.current as (HTMLElement & { inert: boolean }) | null;
    if (!el) {
      return;
    }
    el.inert = sidebarHiddenOnMobile;
    if (sidebarHiddenOnMobile) {
      el.setAttribute('inert', '');
    } else {
      el.removeAttribute('inert');
    }
  }, [sidebarHiddenOnMobile]);

  // Move focus into the drawer on open and restore focus to the Menu button on close.
  useEffect(() => {
    if (drawerOpen) {
      wasDrawerOpenRef.current = true;
      const sidebar = sidebarRef.current;
      if (sidebar) {
        const target =
          sidebar.querySelector<HTMLElement>('.nav-item.is-active') ??
          sidebar.querySelector<HTMLElement>('button:not([disabled]), [href]');
        target?.focus();
      }
    } else if (wasDrawerOpenRef.current) {
      wasDrawerOpenRef.current = false;
      if (isMobileViewport) {
        menuButtonRef.current?.focus();
      }
    }
  }, [drawerOpen, isMobileViewport]);

  useEffect(() => {
    if (!drawerOpen) {
      return undefined;
    }
    const handleKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') {
        event.preventDefault();
        setDrawerOpen(false);
      }
    };
    window.addEventListener('keydown', handleKeyDown);
    return () => {
      window.removeEventListener('keydown', handleKeyDown);
    };
  }, [drawerOpen]);

  const activeNav = NAV_ITEMS.find((item) => item.id === section) ?? NAV_ITEMS[0];

  function handleNavClick(next: AdminSection) {
    setDrawerOpen(false);
    onSelectSection(next);
  }

  return (
    <div className="admin-shell">
      <header className="mobile-topbar">
        <div className="mobile-topbar-brand">
          <img src={gobyIcon} alt="" className="brand-icon" width={28} height={28} />
          <div className="mobile-topbar-titles">
            <span className="mobile-topbar-title">GOBY ADMIN</span>
            <span className="mobile-topbar-section">{activeNav.label}</span>
          </div>
        </div>
        <div className="mobile-topbar-actions">
          <span
            className={`status-dot ${health?.status === 'ok' ? 'is-ok' : 'is-warn'}`}
            title={health ? `Node ${health.node_id}: ${health.status}` : 'Checking node...'}
          />
          <button
            ref={menuButtonRef}
            type="button"
            className="btn btn-ghost btn-sm"
            aria-expanded={drawerOpen}
            aria-controls="admin-sidebar-nav"
            onClick={() => setDrawerOpen((prev) => !prev)}
          >
            {drawerOpen ? 'Close' : 'Menu'}
          </button>
        </div>
      </header>

      {drawerOpen && (
        <div
          className="mobile-drawer-backdrop"
          role="presentation"
          onClick={() => setDrawerOpen(false)}
        />
      )}

      <aside
        ref={sidebarRef}
        id="admin-sidebar-nav"
        className={`admin-sidebar${drawerOpen ? ' is-open' : ''}`}
        aria-label="Primary administration navigation"
        aria-hidden={sidebarHiddenOnMobile ? 'true' : undefined}
      >
        <div className="brand-block">
          <img src={gobyIcon} alt="" className="brand-icon" width={34} height={34} />
          <div>
            <div className="brand-title">GOBY ADMIN</div>
            <div className="brand-sub">/admin/v1 Control Plane</div>
          </div>
        </div>

        {onOpenCommandPalette && (
          <button
            type="button"
            className="sidebar-cmdk-btn"
            data-testid="open-command-palette"
            onClick={() => {
              setDrawerOpen(false);
              onOpenCommandPalette();
            }}
          >
            <span>Quick jump...</span>
            <kbd className="cmdk-kbd">⌘K</kbd>
          </button>
        )}

        <nav className="nav-list">
          {NAV_ITEMS.map((item) => {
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
                <span className="nav-label-row">
                  <span className="nav-label">{item.label}</span>
                  {streamCount > 0 && (
                    <span
                      className="nav-badge nav-badge--live"
                      data-testid="nav-badge-playback"
                      title={`${streamCount} active playback stream${streamCount === 1 ? '' : 's'}`}
                    >
                      {streamCount}
                    </span>
                  )}
                  {jobCount > 0 && (
                    <span
                      className="nav-badge nav-badge--live"
                      data-testid="nav-badge-libraries"
                      title={`${jobCount} active background job${jobCount === 1 ? '' : 's'}`}
                    >
                      {jobCount}
                    </span>
                  )}
                  {issueCount > 0 && (
                    <span
                      className="nav-badge nav-badge--warn"
                      data-testid="nav-badge-diagnostics"
                      title={`${issueCount} media health item${issueCount === 1 ? '' : 's'} needing attention`}
                    >
                      {issueCount > 999 ? '999+' : issueCount}
                    </span>
                  )}
                </span>
                <span className="nav-hint">{item.hint}</span>
              </button>
            );
          })}
        </nav>

        <div className="sidebar-footer">
          <div className="node-status-card">
            <span className={`status-dot ${health?.status === 'ok' ? 'is-ok' : 'is-warn'}`} />
            <div className="node-status-meta">
              <div className="node-status-label">
                {health ? `Server ${health.node_id}` : 'Checking server...'}
              </div>
              <div className="node-status-sub">
                {health ? `Status: ${health.status}` : 'GET /healthz'} ·{' '}
                {realtimeStatus === 'connected'
                  ? 'Live WS'
                  : realtimeStatus === 'connecting'
                    ? 'Connecting WS...'
                    : 'Polling fallback'}
              </div>
            </div>
          </div>

          <div className="session-card">
            <div className="session-user">
              <span className="session-name">{user.username}</span>
              <span className="badge badge-acc">{user.role}</span>
            </div>
            <div className="session-note">In-memory Bearer session</div>
            <div className="session-actions">
              <button type="button" className="btn btn-ghost btn-sm" onClick={onToggleTheme}>
                {theme === 'dark' ? 'Light theme' : 'Dark theme'}
              </button>
              <button type="button" className="btn btn-danger btn-sm" onClick={onLogout}>
                Sign out
              </button>
            </div>
          </div>
        </div>
      </aside>

      <main className="admin-main">{children}</main>
    </div>
  );
}
