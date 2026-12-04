import { Component, lazy, Suspense, useCallback, useEffect, useLayoutEffect, useRef, useState, type ReactNode } from 'react';
import type { AuthSession, MediaItem } from './types';
import { AppContext, type Route } from './context';
import { api } from './lib/api';
import { getItemPreferences, getPreferences, loadItemPreferences, loadPreferences, setPreferences } from './lib/preferences';
import { effectivePlayer, externalPlayerUrl } from './lib/players';
import { ExternalLaunchNotice, type ExternalLaunch } from './components/ExternalLaunchNotice';
import { RemoteControlProvider } from './components/RemoteControl';
import { savedRoute, saveRoute } from './lib/navigation';
import { Icon, PageState, useStageFocus } from './components';
import { HomePage } from './pages/HomePage';
import { PreviewSoundProvider, ThemePreview } from './components/ThemePreview';
import { PosterPreviewProvider } from './components/PosterPreview';
import { deriveArtworkAccent } from './lib/artworkAccent';
import './background-motion.css';

const DetailPage = lazy(() => import('./pages/DetailPage').then(module => ({ default: module.DetailPage })));
const PlayerPage = lazy(() => import('./pages/PlayerPage').then(module => ({ default: module.PlayerPage })));
const CatalogPage = lazy(() => import('./pages/CatalogPage').then(module => ({ default: module.CatalogPage })));
const SettingsPage = lazy(() => import('./pages/SettingsPage').then(module => ({ default: module.SettingsPage })));

function readRoute(): Route {
  const [page, id] = location.hash.replace(/^#\/?/, '').split('/');
  if (['home', 'movies', 'series', 'favorites', 'search', 'settings', 'detail', 'player'].includes(page)) return { page: page as Route['page'], id: id ? decodeURIComponent(id) : undefined };
  return savedRoute();
}

class ErrorBoundary extends Component<{ children: ReactNode }, { failed: boolean }> {
  state = { failed: false };
  static getDerivedStateFromError() { return { failed: true }; }
  render() { return this.state.failed ? <PageState error="页面暂时无法显示，请重新加载。" onRetry={() => location.reload()}/> : this.props.children; }
}

function Login({ onAuthenticated }: { onAuthenticated: (session: AuthSession) => void }) {
  const [username, setUsername] = useState('');
  const [password, setPassword] = useState('');
  const [pending, setPending] = useState(false);
  const [error, setError] = useState('');
  return <main className="login-page">
    <form className="login-card" onSubmit={async event => {
      event.preventDefault();
      setPending(true);
      setError('');
      try { onAuthenticated(await api.authenticate(username, password)); }
      catch { setError('登录失败，请检查用户名、密码或网络连接。'); }
      finally { setPending(false); }
    }}>
      <span className="login-symbol"><Icon name="play" size={30}/></span>
      <h1>回到你的光影世界</h1>
      <label htmlFor="username">用户名</label>
      <input id="username" value={username} onChange={event => setUsername(event.target.value)} autoComplete="username" required autoFocus/>
      <label htmlFor="password">密码</label>
      <input id="password" type="password" value={password} onChange={event => setPassword(event.target.value)} autoComplete="current-password"/>
      {error && <p className="form-error" role="alert">{error}</p>}
      <button className="primary-button" type="submit" disabled={pending}>{pending ? '正在连接…' : '登录'}</button>
    </form>
  </main>;
}

function applyAccent(image: HTMLImageElement) {
  const accent = deriveArtworkAccent(image);
  if (accent) for (const [property, value] of Object.entries(accent)) document.documentElement.style.setProperty(property, value);
}

function Background({ item, accentItem, mode, routeKey }: { item: MediaItem | null; accentItem: MediaItem | null; mode: 'stage' | 'blur' | 'catalog' | 'none'; routeKey: string }) {
  const [layers, setLayers] = useState<{ src: string; key: number }[]>([]);
  const [railState, setRailState] = useState({ present: false, expanded: false, dimmed: false, page: 0, hero: false });
  const root = useRef<HTMLDivElement>(null);
  const transition = useRef({ direction: 0, at: 0, outgoing: '' });
  const src = item && mode !== 'none' ? api.imageUrl(item, 'Backdrop', mode === 'blur' ? 192 : mode === 'catalog' ? 1280 : 1920) : '';
  const poster = accentItem ? api.imageUrl(accentItem, 'Primary', 440) : '';
  const isStageRoute = mode === 'stage' || /^(home|detail)\//.test(routeKey);
  useEffect(() => {
    if (!isStageRoute) {
      setRailState(old => !old.present && !old.expanded && !old.dimmed && old.page === 0 && !old.hero ? old : { present: false, expanded: false, dimmed: false, page: 0, hero: false });
      return;
    }
    let frame = 0;
    const sync = () => {
      frame = 0;
      const active = document.querySelector('.deck-panel[data-active="true"]');
      const rail = active?.querySelector('.stage-rail,.detail-episode-strip');
      const hasStrip = !!rail || !!active?.querySelector('.home-strip-page');
      const next = { present: hasStrip, expanded: hasStrip && (rail?.classList.contains('is-expanded') || matchMedia('(pointer:coarse),(max-width:719px)').matches), dimmed: !!rail && rail.classList.contains('is-expanded') && matchMedia('(min-width:720px)').matches, page: Math.max(0, Array.from(document.querySelectorAll('.stage-deck > .deck-panel')).indexOf(active!)), hero: !!active?.querySelector('.home-featured,.detail-overview-page') };
      setRailState(old => old.present === next.present && old.expanded === next.expanded && old.dimmed === next.dimmed && old.page === next.page && old.hero === next.hero ? old : next);
    };
    const scheduleSync = () => { if (!frame) frame = requestAnimationFrame(sync); };
    const observer = new MutationObserver(scheduleSync);
    observer.observe(document.getElementById('root')!, { childList: true, subtree: true, attributes: true, attributeFilter: ['class', 'data-active'] });
    const depth = (event: Event) => {
      const direction = (event as CustomEvent<{ direction: number }>).detail?.direction ?? 0;
      transition.current = { direction, at: performance.now(), outgoing: root.current?.querySelector<HTMLElement>('.background-layer:last-child')?.dataset.backgroundKey ?? '' };
      if (!direction || matchMedia('(prefers-reduced-motion:reduce)').matches) return;
      root.current?.querySelectorAll<HTMLElement>('.background-layer:last-child,.background-preview.is-visible').forEach(layer => {
        layer.getAnimations().filter(animation => animation.id === 'goby-depth').forEach(animation => animation.cancel());
        const animation = layer.animate([{ transform: 'scale(1)' }, { transform: `scale(${direction > 0 ? 1.16 : 1.05})` }], { duration: 650, easing: 'cubic-bezier(.45,0,.25,1)', composite: 'add' });
        animation.id = 'goby-depth';
      });
    };
    document.addEventListener('goby:page', depth); window.addEventListener('resize', scheduleSync); sync();
    return () => { if (frame) cancelAnimationFrame(frame); observer.disconnect(); document.removeEventListener('goby:page', depth); window.removeEventListener('resize', scheduleSync); };
  }, [isStageRoute]);
  useEffect(() => {
    if (mode === 'catalog') return;
    const layer = root.current?.querySelector<HTMLElement>('.background-layer:last-child');
    const { direction, at, outgoing } = transition.current;
    if (layer && direction && layer.dataset.backgroundKey !== outgoing && performance.now() - at < 2500 && !matchMedia('(prefers-reduced-motion:reduce)').matches) {
      layer.getAnimations().filter(animation => animation.id === 'goby-depth').forEach(animation => animation.cancel());
      const animation = layer.animate([{ transform: `scale(${direction > 0 ? 1.08 : 1.18})` }, { transform: 'scale(1)' }], { duration: 800, easing: 'cubic-bezier(.16,1,.3,1)', composite: 'add' });
      animation.id = 'goby-depth';
      transition.current.direction = 0;
    }
  }, [layers, mode]);
  useEffect(() => {
    let alive = true;
    if (!src) { setLayers([]); return; }
    const image = new Image(); image.crossOrigin = 'anonymous';
    image.onload = () => { if (alive) setLayers(old => old.at(-1)?.src === src ? old : [...old.slice(-1), { src, key: Date.now() }]); };
    image.onerror = () => { if (alive) setLayers([]); };
    image.src = src;
    return () => { alive = false; };
  }, [src]);
  useEffect(() => {
    for (const variable of ['--accent', '--accent-soft', '--accent-glow', '--accent-line']) document.documentElement.style.removeProperty(variable);
    if (!poster) return;
    let alive = true;
    const image = new Image(); image.crossOrigin = 'anonymous'; image.onload = () => { if (alive) applyAccent(image); }; image.src = poster;
    return () => { alive = false; };
  }, [poster]);
  const hero = mode === 'stage' && railState.hero;
  const activeLayerSrc = layers.at(-1)?.src ?? '';
  const catalogVisible = mode === 'catalog' && Boolean(activeLayerSrc);
  return <div className={`background-stage mode-${mode}${hero ? ' is-hero' : ''}`} ref={root} aria-hidden="true"><div className="background-images" style={mode === 'blur' ? { transform: `translate3d(0, ${-railState.page * 1.6}%, 0)` } : undefined}>{layers.map(layer => <div className="background-layer" data-background-key={layer.key} key={layer.key} style={{ backgroundImage: `url("${layer.src}")` }}/>)}</div><ThemePreview item={item} enabled={mode === 'stage' && /^(home|detail)\//.test(routeKey)} routeKey={routeKey}/>{catalogVisible && <><div className="background-catalog-shade"/><div className="background-catalog-veil"><div className="background-catalog-veil-art" style={{ backgroundImage: `url("${activeLayerSrc}")` }}/></div><div className="background-catalog-veil-scroll"><div className="background-catalog-veil-art" style={{ backgroundImage: `url("${activeLayerSrc}")` }}/></div></>}<div className="background-scrim"/><div className="background-vignette"/><div className="background-ambient"/><div className="background-glow"/><div className="background-rail-gradient" style={{ opacity: mode === 'catalog' ? 0 : railState.present ? railState.expanded ? 1 : .3 : 0 }}/><div className="background-rail-dim" style={{ opacity: mode === 'catalog' ? 0 : railState.dimmed ? .42 : 0 }}/><div className="background-focus"/></div>;
}

function Navigation({ route, navigate, session }: { route: Route; navigate: (route: Route) => void; session: AuthSession }) {
  const links = [{ page: 'home', name: '首页', icon: 'home' }, { page: 'movies', name: '电影', icon: 'movie' }, { page: 'series', name: '剧集', icon: 'series' }, { page: 'favorites', name: '收藏', icon: 'heart' }] as const;
  const index = links.findIndex(link => link.page === route.page);
  const [scrolled, setScrolled] = useState(false);
  const navRef = useRef<HTMLElement>(null);
  const indicatorRef = useRef<HTMLSpanElement>(null);
  const inkRef = useRef<HTMLSpanElement>(null);
  const searchRef = useRef<HTMLButtonElement>(null);
  const settingsRef = useRef<HTMLButtonElement>(null);
  const tabRefs = useRef<Array<HTMLButtonElement | null>>([]);
  const lastTabRef = useRef(index >= 0 ? index : 0);
  const prevPageRef = useRef(route.page);
  const [toolSlots, setToolSlots] = useState({ search: { x: 327, w: 40 }, settings: { x: 369, w: 40 } });
  if (index >= 0) lastTabRef.current = index;
  useLayoutEffect(() => {
    const measure = () => {
      const nav = navRef.current;
      const search = searchRef.current;
      const settings = settingsRef.current;
      if (!nav || !search || !settings) return;
      const navRect = nav.getBoundingClientRect();
      const sRect = search.getBoundingClientRect();
      const uRect = settings.getBoundingClientRect();
      if (sRect.width <= 0 || uRect.width <= 0) return;
      const next = {
        search: { x: Math.round(sRect.left - navRect.left - nav.clientLeft - 5), w: Math.round(sRect.width) },
        settings: { x: Math.round(uRect.left - navRect.left - nav.clientLeft - 5), w: Math.round(uRect.width) },
      };
      setToolSlots(old => old.search.x === next.search.x && old.settings.x === next.settings.x && old.search.w === next.search.w ? old : next);
    };
    measure();
    window.addEventListener('resize', measure);
    return () => window.removeEventListener('resize', measure);
  }, []);
  useEffect(() => {
    const prevPage = prevPageRef.current;
    prevPageRef.current = route.page;
    if (prevPage === route.page || index < 0 || matchMedia('(prefers-reduced-motion: reduce)').matches) return;
    if (matchMedia('(max-width: 719px)').matches) {
      tabRefs.current[index]?.animate(
        [{ transform: 'scale(.86)', opacity: .5 }, { transform: 'scale(1.06)', opacity: 1, offset: .55 }, { transform: 'scale(1)', opacity: 1 }],
        { duration: 420, easing: 'cubic-bezier(.2,.8,.2,1)' },
      );
    } else if (prevPage === 'detail') {
      const x = index * 78;
      indicatorRef.current?.animate(
        [{ transform: `translate(${x}px, 0px) scale(.6)`, opacity: 0 }, { transform: `translate(${x}px, 0px) scale(1)`, opacity: 1 }],
        { duration: 420, easing: 'cubic-bezier(.3,1.25,.4,1)' },
      );
      inkRef.current?.animate(
        [{ opacity: 0 }, { opacity: 1 }],
        { duration: 300, easing: 'cubic-bezier(.2,.8,.2,1)' },
      );
    }
  }, [route.page, index]);
  useEffect(() => {
    const update = () => setScrolled((window.scrollY || document.scrollingElement?.scrollTop || 0) > 40);
    update(); window.addEventListener('scroll', update, { passive: true });
    return () => window.removeEventListener('scroll', update);
  }, [route.page, route.id]);
  const goBack = () => { if (history.state?.goby) history.back(); else navigate({ page: 'home' }); };
  const isToolRoute = route.page === 'search' || route.page === 'settings';
  const activeTab = index >= 0 ? index : lastTabRef.current;
  const indicatorStyle = index >= 0
    ? { transform: `translate(${index * 78}px, 0px)`, width: '76px', opacity: 1 }
    : isToolRoute
      ? { transform: `translate(${(route.page === 'search' ? toolSlots.search : toolSlots.settings).x}px, 0px)`, width: `${(route.page === 'search' ? toolSlots.search : toolSlots.settings).w}px`, opacity: 0 }
      : { transform: `translate(${activeTab * 78}px, 0px) scale(.7)`, width: '76px', opacity: 0 };
  const inkStyle = index >= 0
    ? { clipPath: `inset(0px ${310 - index * 78 - 76}px 0px ${index * 78}px round 20px)`, opacity: 1 }
    : isToolRoute
      ? { clipPath: 'inset(0px 0px 0px 310px round 20px)', opacity: 0 }
      : { clipPath: `inset(0px ${310 - activeTab * 78 - 76}px 0px ${activeTab * 78}px round 20px)`, opacity: 0 };
  const avatarGlyph = Array.from(session.User.Name || '用')[0];
  const avatarTip = `${session.User.Name} · 个人中心`;
  return <><div className={`top-scrim ${scrolled ? 'is-visible' : ''}`}/>{route.page === 'detail' && <button className="back-button" data-chrome aria-label="返回" onClick={goBack}><Icon name="chevronLeft"/></button>}<nav className="top-nav" ref={navRef} data-chrome aria-label="主导航"><span className="nav-indicator" ref={indicatorRef} style={indicatorStyle}/><span className="nav-ink" ref={inkRef} aria-hidden="true" style={inkStyle}>{links.map(link => <i key={link.page}>{link.name}</i>)}</span>{links.map((link, i) => <button key={link.page} ref={el => { tabRefs.current[i] = el; }} className={`nav-tab ${route.page === link.page ? 'is-active' : ''}`} aria-current={route.page === link.page ? 'page' : undefined} onClick={() => navigate({ page: link.page })}><Icon name={link.icon}/><span>{link.name}</span></button>)}<span className="nav-divider"/><div className="nav-tools"><button ref={searchRef} className={route.page === 'search' ? 'is-active' : ''} aria-current={route.page === 'search' ? 'page' : undefined} aria-label="搜索" data-tip="搜索  /" onClick={() => navigate({ page: 'search' })}><Icon name="search" size={20}/></button><button ref={settingsRef} className={route.page === 'settings' ? 'is-active' : ''} aria-current={route.page === 'settings' ? 'page' : undefined} aria-label="个人中心" data-tip={avatarTip} onClick={() => navigate({ page: 'settings' })}><span className="avatar">{avatarGlyph}</span></button></div></nav><div className="mobile-tools"><button className={route.page === 'search' ? 'is-active' : ''} aria-current={route.page === 'search' ? 'page' : undefined} aria-label="搜索" onClick={() => navigate({ page: 'search' })}><Icon name="search" size={21}/></button><button className={route.page === 'settings' ? 'is-active' : ''} aria-current={route.page === 'settings' ? 'page' : undefined} aria-label="个人中心" onClick={() => navigate({ page: 'settings' })}><span className="avatar">{avatarGlyph}</span></button></div></>;
}

export function App() {
  const [session, setSession] = useState(() => api.getSession());
  const [route, setRoute] = useState<Route>(readRoute);
  const [prefs, updatePrefs] = useState(getPreferences);
  const [revision, setRevision] = useState(0);
  const [toast, setToast] = useState('');
  const [backdrop, updateBackdrop] = useState<{ item: MediaItem | null; accentItem: MediaItem | null; mode: 'stage' | 'blur' | 'catalog' | 'none' }>({ item: null, accentItem: null, mode: 'none' });
  const [previewItem, setPreviewItem] = useState<MediaItem | null>(null);
  const [externalLaunch, setExternalLaunch] = useState<ExternalLaunch | null>(null);
  const playAttempt = useRef(0);
  const routeKey = `${route.page}/${route.id ?? ''}`;
  const accountKey = session ? JSON.stringify([session.serverUrl, session.User.Id, session.AccessToken, session.SessionInfo?.Id]) : '';
  const notify = useCallback((message: string) => setToast(message), []);
  const changed = useCallback(() => setRevision(value => value + 1), []);
  const setBackdrop = useCallback((item: MediaItem | null, mode: 'stage' | 'blur' | 'catalog' | 'none' = 'stage', accentItem: MediaItem | null = item) => updateBackdrop({ item, accentItem, mode }), []);
  const navigate = useCallback((next: Route) => {
    const hash = `#/${next.page}${next.id ? `/${encodeURIComponent(next.id)}` : ''}`;
    if (location.hash !== hash) history.pushState({ goby: true }, '', hash);
    saveRoute(next);
    setRoute(next); window.scrollTo(0, 0);
  }, []);
  const logout = useCallback(async () => { try { await api.logout(); } finally { setSession(null); setRoute({ page: 'home' }); history.replaceState({}, '', '#/home'); updateBackdrop({ item: null, accentItem: null, mode: 'none' }); } }, []);
  useEffect(() => { const pop = () => { setRoute(readRoute()); window.scrollTo(0, 0); }; window.addEventListener('popstate', pop); return () => window.removeEventListener('popstate', pop); }, []);
  useEffect(() => { if (!toast) return; const timer = setTimeout(() => setToast(''), 3500); return () => clearTimeout(timer); }, [toast]);
  useEffect(() => { setPreviewItem(null); }, [routeKey]);
  useEffect(() => { playAttempt.current += 1; setExternalLaunch(null); }, [routeKey, session?.AccessToken]);
  useEffect(() => { if (!session) return; let alive = true; updatePrefs(getPreferences()); loadPreferences().then(value => { if (alive) updatePrefs(value); }).catch(() => notify('暂时无法同步设置，已使用此设备保存的设置。')); return () => { alive = false; }; }, [session?.User.Id, notify]);
  useEffect(() => { const sync = () => { const next = api.getSession(); if (!next) { setSession(null); updateBackdrop({ item: null, accentItem: null, mode: 'none' }); } }; window.addEventListener('goby:session', sync); return () => window.removeEventListener('goby:session', sync); }, []);
  useEffect(() => { const key = (event: KeyboardEvent) => { if (event.key === '/' && !(event.target as HTMLElement).closest('input,textarea,select,[contenteditable]') && route.page !== 'player') { event.preventDefault(); navigate({ page: 'search' }); } }; document.addEventListener('keydown', key); return () => document.removeEventListener('keydown', key); }, [navigate, route.page]);
  useStageFocus(routeKey);
  if (!session) return <ErrorBoundary><Login onAuthenticated={value => { setSession(value); navigate({ page: 'home' }); }}/>{toast && <div className="toast" role="status">{toast}</div>}</ErrorBoundary>;
  const setPrefs = (patch: Partial<typeof prefs>) => { updatePrefs(current => ({ ...current, ...patch })); setPreferences(patch).catch(() => notify('设置已保存在此设备，服务器同步失败。')); };
  const play = async (item: MediaItem, restart = false) => {
    const attempt = ++playAttempt.current;
    const owner = session.AccessToken;
    const current = () => attempt === playAttempt.current && api.getSession()?.AccessToken === owner;
    setExternalLaunch(null);
    try {
      let playable = item;
      if (item.Type === 'Series') { const next = await api.nextUp(item.Id); playable = next.Items[0] ?? (await api.episodes(item.Id)).Items[0]; if (!playable) { notify('这部剧还没有可播放的剧集。'); return; } }
      await loadItemPreferences(playable.SeriesId || playable.Id).catch(() => undefined);
      if (!current()) return;
      const option = effectivePlayer(getItemPreferences(playable.SeriesId || playable.Id).player, prefs.player);
      const choice = option.id;
      if (choice !== 'goby') {
        const session = await api.negotiatePlayback(playable.Id, { external: true, startTimeTicks: restart ? 0 : playable.UserData?.PlaybackPositionTicks });
        if (!current()) return;
        const url = externalPlayerUrl(choice, session.url, playable.Name);
        setExternalLaunch({ name: option.name, launchUrl: url, streamUrl: session.url });
        if (url) window.location.href = url;
      } else navigate({ page: 'player', id: playable.Id, restart });
    } catch { if (current()) notify('暂时无法开始播放，请检查媒体和服务器连接。'); }
  };
  return <ErrorBoundary><AppContext.Provider value={{ session, prefs, setPrefs, navigate, play, notify, revision, changed, setBackdrop, logout }}><RemoteControlProvider><PreviewSoundProvider><PosterPreviewProvider routeKey={routeKey} onPreviewChange={setPreviewItem}><Background item={previewItem ?? backdrop.item} accentItem={backdrop.mode === 'catalog' ? null : (previewItem ?? (['home', 'detail', 'player'].includes(route.page) ? backdrop.accentItem : null))} mode={backdrop.mode === 'catalog' ? 'catalog' : previewItem ? 'blur' : backdrop.mode} routeKey={routeKey}/>{route.page !== 'player' && <Navigation route={route} navigate={navigate} session={session}/>}<main className={`app-main route-${route.page}`}><Suspense fallback={<PageState loading/>}>{route.page === 'home' ? <HomePage/> : route.page === 'detail' && route.id ? <DetailPage key={`${accountKey}:${route.id}`} id={route.id}/> : route.page === 'player' && route.id ? <PlayerPage key={`${route.id}-${route.restart}-${route.playbackRequestId ?? ''}`} id={route.id} restart={route.restart} remoteOptions={route.playback} remoteRequestId={route.playbackRequestId}/> : route.page === 'settings' ? <SettingsPage/> : ['movies', 'series', 'favorites', 'search'].includes(route.page) ? <CatalogPage key={`${accountKey}:${route.page}`} kind={route.page as 'movies' | 'series' | 'favorites' | 'search'}/> : <PageState error="找不到这个页面。" onRetry={() => navigate({ page: 'home' })}/>}</Suspense></main>{externalLaunch && <ExternalLaunchNotice value={externalLaunch} close={() => setExternalLaunch(null)} notify={notify}/>} {toast && <div className="toast" role="status">{toast}</div>}</PosterPreviewProvider></PreviewSoundProvider></RemoteControlProvider></AppContext.Provider></ErrorBoundary>;
}

