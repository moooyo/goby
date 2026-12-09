import { useCallback, useEffect, useMemo, useState } from 'react';
import { AdminClient } from './api/adminClient';
import type { AdminUser, HealthResponse, LoginResponse } from './api/adminClient';
import { Layout } from './components/Layout';
import type { AdminSection } from './components/Layout';
import { LibrariesPage } from './pages/LibrariesPage';
import { LoginPage } from './pages/LoginPage';
import { MetadataPage } from './pages/MetadataPage';
import { OverviewPage } from './pages/OverviewPage';
import { PlaybackPage } from './pages/PlaybackPage';
import { UsersPage } from './pages/UsersPage';
import { WorkersPage } from './pages/WorkersPage';

export function App() {
  const client = useMemo(() => new AdminClient(''), []);
  const [user, setUser] = useState<AdminUser | null>(null);
  const [section, setSection] = useState<AdminSection>('overview');
  const [health, setHealth] = useState<HealthResponse | null>(null);
  const [theme, setTheme] = useState<'dark' | 'light'>('dark');
  const [authNotice, setAuthNotice] = useState<string | null>(null);

  useEffect(() => {
    document.documentElement.dataset.theme = theme;
  }, [theme]);

  useEffect(() => {
    let cancelled = false;
    client
      .getHealth()
      .then((res) => {
        if (!cancelled) {
          setHealth(res);
        }
      })
      .catch(() => {
        // Login/Overview will surface connectivity status.
      });
    return () => {
      cancelled = true;
    };
  }, [client]);

  const handleAuthenticated = useCallback((session: LoginResponse) => {
    setUser(session.user);
    setAuthNotice(null);
    setSection('overview');
  }, []);

  const handleUnauthorized = useCallback(() => {
    client.clearSession();
    setUser(null);
    setAuthNotice('Your administrator session expired or was revoked. Please sign in again.');
  }, [client]);

  const handleLogout = useCallback(() => {
    void client
      .logout()
      .catch(() => {})
      .finally(() => {
        setUser(null);
        setAuthNotice('Signed out. In-memory credentials cleared.');
      });
  }, [client]);

  const handleToggleTheme = useCallback(() => {
    setTheme((prev) => (prev === 'dark' ? 'light' : 'dark'));
  }, []);

  if (!user || !client.hasSession()) {
    return (
      <LoginPage
        client={client}
        health={health}
        notice={authNotice}
        onAuthenticated={handleAuthenticated}
      />
    );
  }

  return (
    <Layout
      section={section}
      onSelectSection={setSection}
      user={user}
      health={health}
      theme={theme}
      onToggleTheme={handleToggleTheme}
      onLogout={handleLogout}
    >
      {section === 'overview' && (
        <OverviewPage
          client={client}
          onHealthUpdate={setHealth}
          onUnauthorized={handleUnauthorized}
        />
      )}
      {section === 'users' && (
        <UsersPage
          client={client}
          currentUserId={user.id}
          onUnauthorized={handleUnauthorized}
        />
      )}
      {section === 'libraries' && (
        <LibrariesPage client={client} onUnauthorized={handleUnauthorized} />
      )}
      {section === 'metadata' && (
        <MetadataPage client={client} onUnauthorized={handleUnauthorized} />
      )}
      {section === 'playback' && (
        <PlaybackPage client={client} onUnauthorized={handleUnauthorized} />
      )}
      {section === 'workers' && (
        <WorkersPage client={client} onUnauthorized={handleUnauthorized} />
      )}
    </Layout>
  );
}
