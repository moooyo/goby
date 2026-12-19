import { useRef, type CSSProperties } from 'react';
import { Icon, type IconName } from './Icons';

interface NavigationLink {
  key: 'home' | 'movies' | 'series' | 'favorites';
  label: string;
  icon: IconName;
  open: () => void;
}

interface PlayerNavigationProps {
  active: string;
  username: string;
  onHome: () => void;
  onMovies: () => void;
  onSeries: () => void;
  onFavorites: () => void;
  onSearch: () => void;
  onSettings: () => void;
}

export function PlayerNavigation({
  active,
  username,
  onHome,
  onMovies,
  onSeries,
  onFavorites,
  onSearch,
  onSettings,
}: PlayerNavigationProps) {
  const links: NavigationLink[] = [
    { key: 'home', label: '首页', icon: 'home', open: onHome },
    { key: 'movies', label: '电影', icon: 'movie', open: onMovies },
    { key: 'series', label: '剧集', icon: 'series', open: onSeries },
    { key: 'favorites', label: '收藏', icon: 'heart', open: onFavorites },
  ];
  const selected = links.findIndex((link) => link.key === active);
  const lastSelectedRef = useRef<number>(selected >= 0 ? selected : 0);
  if (selected >= 0) {
    lastSelectedRef.current = selected;
  }
  const highlighted = selected >= 0;
  const displayIndex = selected >= 0 ? selected : lastSelectedRef.current;
  const exitTarget = !highlighted
    ? active === 'search'
      ? 'search'
      : active === 'settings'
        ? 'settings'
        : 'fade'
    : undefined;
  const offset = `calc(var(--nav-step) * ${displayIndex})`;
  const remaining = `calc(var(--nav-step) * ${links.length - 1 - displayIndex})`;
  const highlightStyle = { '--nav-offset': offset, '--nav-remaining': remaining } as CSSProperties;
  const avatarInitial = (Array.from(username)[0] || '用').toUpperCase();

  return (
    <>
      <div className="top-scrim" aria-hidden="true" />
      <header className="topbar">
        <nav className="top-nav" aria-label="主导航">
          <div className="topnav">
            <div
              className="nav-track"
              style={highlightStyle}
              data-highlighted={highlighted}
              data-exit={exitTarget}
            >
              <span className="nav-indicator" aria-hidden="true" />
              <span className="nav-ink" aria-hidden="true">
                {links.map(({ key, label }) => (
                  <i key={key}>
                    <span>{label}</span>
                  </i>
                ))}
              </span>
              {links.map(({ key, icon, label, open }) => (
                <button
                  key={key}
                  type="button"
                  className={`topnav__link nav-tab${active === key ? ' is-active' : ''}`}
                  aria-current={active === key ? 'page' : undefined}
                  aria-label={label}
                  onClick={open}
                >
                  <Icon name={icon} size={22} />
                  <span>{label}</span>
                </button>
              ))}
            </div>
          </div>
          <span className="nav-divider" aria-hidden="true" />
          <div className="nav-tools">
            <button
              type="button"
              className={active === 'search' ? 'is-active' : undefined}
              aria-current={active === 'search' ? 'page' : undefined}
              aria-label="搜索"
              data-tip="搜索  /"
              onClick={onSearch}
            >
              <Icon name="search" size={20} />
            </button>
            <button
              type="button"
              className={active === 'settings' ? 'is-active' : undefined}
              aria-current={active === 'settings' ? 'page' : undefined}
              aria-label="个人中心"
              data-tip={`${username} · 个人中心`}
              onClick={onSettings}
            >
              <span className="avatar" aria-hidden="true">
                {avatarInitial}
              </span>
            </button>
          </div>
        </nav>
      </header>
      <div className="mobile-tools">
        <button
          type="button"
          className={active === 'search' ? 'is-active' : undefined}
          aria-current={active === 'search' ? 'page' : undefined}
          aria-label="搜索"
          onClick={onSearch}
        >
          <Icon name="search" size={21} />
        </button>
        <button
          type="button"
          className={active === 'settings' ? 'is-active' : undefined}
          aria-current={active === 'settings' ? 'page' : undefined}
          aria-label="个人中心"
          onClick={onSettings}
        >
          <span className="avatar" aria-hidden="true">
            {avatarInitial}
          </span>
        </button>
      </div>
    </>
  );
}
