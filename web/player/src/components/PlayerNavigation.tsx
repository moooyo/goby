import type { CSSProperties } from 'react';
import type { LibraryView } from '../lib/api.ts';
import { Icon, type IconName } from './Icons';

interface NavigationLink {
  key: string;
  label: string;
  icon: IconName;
  open: () => void;
}

interface PlayerNavigationProps {
  active: string;
  libraries: readonly LibraryView[];
  username: string;
  onHome: () => void;
  onLibrary: (library: LibraryView) => void;
  onFavorites: () => void;
  onCollections: () => void;
  onSearch: () => void;
  onSettings: () => void;
}

export function PlayerNavigation({
  active, libraries, username, onHome, onLibrary, onFavorites, onCollections, onSearch, onSettings,
}: PlayerNavigationProps) {
  const links: NavigationLink[] = [
    { key: 'home', label: '首页', icon: 'home', open: onHome },
    ...libraries.map((library): NavigationLink => ({
      key: `library:${library.id}`,
      label: library.name,
      icon: library.kind === 'movie' ? 'movie' : library.kind === 'tv' ? 'series' : library.kind === 'music' ? 'audio' : 'library',
      open: () => onLibrary(library),
    })),
    { key: 'favorites', label: '收藏', icon: 'heart', open: onFavorites },
    { key: 'collections', label: '合集', icon: 'collections', open: onCollections },
  ];
  const selected = links.findIndex((link) => link.key === active);
  const highlighted = selected >= 0;
  const offset = `calc(var(--nav-step) * ${Math.max(0, selected)})`;
  const remaining = `calc(var(--nav-step) * ${Math.max(0, links.length - 1 - selected)})`;
  const highlightStyle = { '--nav-offset': offset, '--nav-remaining': remaining } as CSSProperties;

  return (
    <header className="topbar">
      <nav className="top-nav" aria-label="主导航">
        <div className="topnav">
          <div className="nav-track" style={highlightStyle} data-highlighted={highlighted}>
            <span className="nav-indicator" aria-hidden="true" />
            <span className="nav-ink" aria-hidden="true">
              {links.map(({ key, label }) => <i key={key}><span>{label}</span></i>)}
            </span>
            {links.map(({ key, icon, label, open }) => (
              <button
                key={key}
                type="button"
                className={`topnav__link nav-tab${active === key ? ' is-active' : ''}`}
                aria-current={active === key ? 'page' : undefined}
                title={key.startsWith('library:') ? label : undefined}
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
          <button type="button" className={active === 'search' ? 'is-active' : undefined} aria-current={active === 'search' ? 'page' : undefined} aria-label="搜索" data-tip="搜索  /" onClick={onSearch}>
            <Icon name="search" size={20} />
          </button>
          <button type="button" className={active === 'settings' ? 'is-active' : undefined} aria-current={active === 'settings' ? 'page' : undefined} aria-label="个人中心" data-tip={`${username} · 个人中心`} onClick={onSettings}>
            <span className="avatar" aria-hidden="true">{Array.from(username)[0] || '用'}</span>
          </button>
        </div>
      </nav>
    </header>
  );
}
