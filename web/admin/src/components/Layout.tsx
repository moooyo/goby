import { useEffect, useState } from 'react';
import type { ReactNode } from 'react';
import gobyIcon from '../assets/goby.svg';
import type { AdminUser, HealthResponse } from '../api/adminClient';
import type { AdminRealtimeStatus } from '../lib/events';
import type { AdminSection } from '../router';

export type { AdminSection };

export interface LayoutProps {
  section: AdminSection;
  onSelectSection: (next: AdminSection) => void;
  user: AdminUser;
  health: HealthResponse | null;
  realtimeStatus?: AdminRealtimeStatus;
  theme: 'dark' | 'light';
  onToggleTheme: () => void;
  onLogout: () => void;
  children: ReactNode;
}

const NAV_ITEMS: ReadonlyArray<{ id: AdminSection; label: string; hint: string }> = [
  { id: 'overview', label: 'Overview', hint: 'Health & OpenMetrics' },
  { id: 'users', label: 'Users & RBAC', hint: 'Policies & sessions' },
  { id: 'libraries', label: 'Libraries', hint: 'Distributed scan jobs' },
  { id: 'metadata', label: 'Metadata', hint: 'goby.meta.v1 & codecs' },
  { id: 'diagnostics', label: 'Media Health', hint: 'Unmatched, probes & missing' },
  { id: 'playback', label: 'Active Playback', hint: 'Live streams & diagnostics' },
  { id: 'workers', label: 'Compute Workers', hint: 'Hardware fleet & drain' },
];

export function Layout({
  section,
  onSelectSection,
  user,
  health,
  realtimeStatus = 'disconnected',
  theme,
  onToggleTheme,
  onLogout,
  children,
}: LayoutProps) {
  const [drawerOpen, setDrawerOpen] = useState(false);

  useEffect(() => {
    if (!drawerOpen) {
      return undefined;
    }
    const handleKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') {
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
        id="admin-sidebar-nav"
        className={`admin-sidebar${drawerOpen ? ' is-open' : ''}`}
        aria-label="Primary administration navigation"
      >
        <div className="brand-block">
          <img src={gobyIcon} alt="" className="brand-icon" width={34} height={34} />
          <div>
            <div className="brand-title">GOBY ADMIN</div>
            <div className="brand-sub">/admin/v1 Control Plane</div>
          </div>
        </div>

        <nav className="nav-list">
          {NAV_ITEMS.map((item) => {
            const active = item.id === section;
            return (
              <button
                key={item.id}
                type="button"
                className={`nav-item${active ? ' is-active' : ''}`}
                aria-current={active ? 'page' : undefined}
                onClick={() => handleNavClick(item.id)}
              >
                <span className="nav-label">{item.label}</span>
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
                {health ? `Node ${health.node_id}` : 'Checking node...'}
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
