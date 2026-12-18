import { useEffect, useRef, useState, type CSSProperties, type KeyboardEvent } from 'react';
import { useQueryCache, type UseQueryResult } from '@goby/shared/queryCache';
import { Icon } from '../components/Icons';
import { api, type HomeResponse, type ItemSummary, type LibraryView } from '../lib/api.ts';
import { progressPercent } from '../lib/format.ts';
import { useStageDeckGestures, type DeckDirection } from '../lib/stageDeckGestures.ts';
import { HomeStageBackdrop } from '../components/HomeStageBackdrop';
import { useBackgroundMotion } from '../lib/backgroundMotion.ts';
import { heroRotation } from '../lib/stagePreferences.ts';
import './home.css';

interface HomeActions {
  onOpenLibrary: (library: LibraryView) => void;
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (item: ItemSummary, restart?: boolean) => void;
}

type SectionKey = 'featured' | 'resume' | 'next-up' | 'movies' | 'series' | 'latest' | 'libraries';
type MediaSection = { key: Exclude<SectionKey, 'libraries'>; label: string; items: ItemSummary[] };
type HomeSection = MediaSection | { key: 'libraries'; label: string; views: LibraryView[] };

const kindLabels: Record<ItemSummary['kind'], string> = {
  movie: '电影', series: '剧集', season: '季', episode: '单集', album: '专辑', track: '音轨', other: '媒体',
};

function homeSections({ latest, resume, next_up: nextUp, views }: HomeResponse): HomeSection[] {
  const movies = latest.filter((item) => item.kind === 'movie');
  const series = latest.filter((item) => item.kind === 'series' || item.kind === 'episode' || item.kind === 'season');
  const other = latest.filter(({ kind }) => kind !== 'movie' && kind !== 'series' && kind !== 'episode' && kind !== 'season');
  const video = latest.filter((item) => item.kind === 'movie' || item.kind === 'series');
  const featured = (video.length ? video : latest).slice(0, 6);
  const mediaSections: MediaSection[] = [
    { key: 'featured', label: '精选', items: featured },
    { key: 'resume', label: '继续观看', items: resume },
    { key: 'next-up', label: '下一集', items: nextUp },
    { key: 'movies', label: '最新电影', items: movies },
    { key: 'series', label: '最新剧集', items: series },
    { key: 'latest', label: '最近入库', items: other },
  ];
  const sections: HomeSection[] = mediaSections.filter(({ items }) => items.length > 0);
  if (views.length) sections.push({ key: 'libraries', label: '媒体库', views });
  return sections;
}

function duration(ms: number | undefined) {
  if (!ms || ms < 0) return '';
  const minutes = Math.max(1, Math.round(ms / 60_000));
  const hours = Math.floor(minutes / 60);
  return hours ? `${hours} 小时${minutes % 60 ? ` ${minutes % 60} 分钟` : ''}` : `${minutes} 分钟`;
}

function episodeLabel(item: ItemSummary) {
  if (item.kind !== 'episode') return '';
  return [item.group_num && `第 ${item.group_num} 季`, item.item_num && `第 ${item.item_num} 集`].filter(Boolean).join(' ');
}

function resumeLabel(item: ItemSummary) {
  const progress = progressPercent(item);
  if (item.duration_ms && progress > 0 && progress < 100) {
    return `剩余 ${duration(item.duration_ms * (1 - progress / 100))}`;
  }
  return progress > 0 ? `已看 ${Math.round(progress)}%` : duration(item.duration_ms);
}

function canPlay(item: ItemSummary) {
  return item.kind !== 'series' && item.kind !== 'season' && item.kind !== 'album';
}

function HomeArtwork({ item }: { item: ItemSummary }) {
  const [failedSrc, setFailedSrc] = useState('');
  const signedUrl = item.backdrop_url || item.poster_url;
  const src = signedUrl ? api.resolveMediaUrl(signedUrl) : '';
  if (src && src !== failedSrc) {
    return (
      <img
        className={!item.backdrop_url ? 'home-art--poster' : undefined}
        src={src}
        alt=""
        loading="lazy"
        decoding="async"
        onError={() => setFailedSrc(src)}
      />
    );
  }
  return <span className="home-art-fallback" aria-hidden="true">{item.title.slice(0, 2)}</span>;
}

function HomeMetadata({ item, status }: { item: ItemSummary; status?: string }) {
  const parts = [item.release_year, episodeLabel(item), item.tags?.slice(0, 3).join(' / '), status || duration(item.duration_ms)].filter(Boolean);
  if (!parts.length && item.community_rating == null) return null;
  return (
    <div className="home-meta">
      {parts.map((part, index) => (
        <span key={index}>
          {index > 0 && <span className="home-meta-separator" aria-hidden="true">·</span>}{part}
        </span>
      ))}
      {item.community_rating != null && (
        <span aria-label={`评分 ${item.community_rating.toFixed(1)}`}>
          <span className="home-rating" aria-hidden="true">★</span> {item.community_rating.toFixed(1)}
        </span>
      )}
    </div>
  );
}

function useMotionAllowed() {
  const [allowed, setAllowed] = useState(() => !window.matchMedia('(prefers-reduced-motion: reduce)').matches);
  useEffect(() => {
    const preference = window.matchMedia('(prefers-reduced-motion: reduce)');
    const update = () => setAllowed(!preference.matches);
    preference.addEventListener('change', update);
    return () => preference.removeEventListener('change', update);
  }, []);
  return allowed;
}

function HomeFeatured({ items, selected, onSelect, onOpenItem, rotationEnabled, onToggleRotation }: {
  items: ItemSummary[];
  selected: ItemSummary;
  onSelect: (id: number) => void;
  onOpenItem: HomeActions['onOpenItem'];
  rotationEnabled: boolean;
  onToggleRotation: () => void;
}) {
  const cache = useQueryCache();
  const motionAllowed = useMotionAllowed();
  const [focusWithin, setFocusWithin] = useState(false);
  const [hovering, setHovering] = useState(false);
  const [pendingFavorite, setPendingFavorite] = useState(false);
  const [favoriteMessage, setFavoriteMessage] = useState('');
  const selectedIndex = items.indexOf(selected);
  const nextId = items[(selectedIndex + 1) % items.length].id;
  const rotating = rotationEnabled && motionAllowed && !hovering && !focusWithin && items.length > 1;
  const favorite = Boolean(selected.user_state?.favorite);

  useEffect(() => {
    if (!rotating) return;
    const timer = window.setInterval(() => {
      if (!document.hidden) onSelect(nextId);
    }, 8000);
    return () => window.clearInterval(timer);
  }, [rotating, selected.id, nextId, onSelect]);

  async function toggleFavorite() {
    const { id, library_id: libraryId } = selected;
    const sessionId = api.getSession()?.sessionId;
    setPendingFavorite(true);
    setFavoriteMessage('');
    try {
      const updated = await api.setFavorite(id, !favorite);
      if (api.getSession()?.sessionId !== sessionId) return;
      cache.setQueryData<HomeResponse>('home', (data) => {
        if (!data) return undefined;
        const update = (item: ItemSummary) => item.id === id
          ? { ...item, user_state: { ...item.user_state, favorite: updated.favorite } }
          : item;
        return { ...data, latest: data.latest.map(update), resume: data.resume.map(update), next_up: data.next_up.map(update) };
      });
      cache.invalidateMany([['item', id], ['library', libraryId], ['library', 'favorites']]);
      setFavoriteMessage(updated.favorite ? '已加入收藏' : '已取消收藏');
    } catch {
      setFavoriteMessage('收藏更新失败，请重试。');
    } finally {
      setPendingFavorite(false);
    }
  }

  function browseThumbnails(event: KeyboardEvent<HTMLDivElement>) {
    if (event.key !== 'ArrowLeft' && event.key !== 'ArrowRight') return;
    const options = Array.from(event.currentTarget.querySelectorAll<HTMLButtonElement>('button[data-feature-choice]'));
    const index = options.findIndex((option) => option === event.target);
    if (index < 0) return;
    event.preventDefault();
    const next = (index + (event.key === 'ArrowRight' ? 1 : -1) + items.length) % items.length;
    onSelect(items[next].id);
    options[next]?.focus();
  }

  return (
    <section
      id="home-featured"
      className="home-panel home-featured"
      aria-label="精选"
      onFocus={() => setFocusWithin(true)}
      onBlur={(event) => { if (!event.currentTarget.contains(event.relatedTarget)) setFocusWithin(false); }}
    >
      <div className="home-feature-info" onMouseEnter={() => setHovering(true)} onMouseLeave={() => setHovering(false)}>
        <div className="home-eyebrow"><span className="home-pill">最新入库</span>{kindLabels[selected.kind]}</div>
        <h1>{selected.title}</h1>
        <HomeMetadata item={selected} />
        {selected.original_title && selected.original_title !== selected.title && <p className="home-original-title">{selected.original_title}</p>}
        <div className="home-actions">
          <button type="button" className="home-glass" onClick={() => onOpenItem(selected)}><Icon name="info" size={22} />详情</button>
          <button
            type="button"
            className="home-glass home-glass--icon home-favorite"
            aria-label={favorite ? '取消收藏' : '收藏'}
            aria-pressed={favorite}
            aria-disabled={pendingFavorite}
            onClick={() => { if (!pendingFavorite) void toggleFavorite(); }}
          >
            <Icon name={favorite ? 'heartFilled' : 'heart'} size={22} />
          </button>
          <span className="home-favorite-status" role="status">{favoriteMessage}</span>
        </div>
        {items.length > 1 && (
          <div className="home-hero-dots" role="group" aria-label="精选分页" onKeyDown={browseThumbnails}>
            {items.map((item) => (
              <button key={item.id} type="button" data-feature-choice aria-label={`切换到${item.title}`}
                aria-pressed={item.id === selected.id} onClick={() => { onSelect(item.id); setFavoriteMessage(''); }} />
            ))}
          </div>
        )}
      </div>
      {items.length > 1 && (
        <div className="home-hero-controls" onMouseEnter={() => setHovering(true)} onMouseLeave={() => setHovering(false)}>
          <div className="home-hero-thumbnails" role="group" aria-label="精选影片" onKeyDown={browseThumbnails}>
            {items.map((item) => (
              <button
                key={item.id}
                type="button"
                data-feature-choice
                title={item.title}
                aria-label={`精选：${item.title}`}
                aria-pressed={item.id === selected.id}
                onClick={() => { onSelect(item.id); setFavoriteMessage(''); }}
              >
                <HomeArtwork item={item} />
                {item.id === selected.id && <span className={`home-hero-progress${rotating ? ' is-rotating' : ''}`} aria-hidden="true" />}
              </button>
            ))}
          </div>
          {motionAllowed && (
            <button
              type="button"
              className="home-glass home-glass--icon home-rotation"
              aria-label={rotationEnabled ? '暂停精选轮播' : '开启精选轮播'}
              onClick={onToggleRotation}
            >
              <Icon name={rotationEnabled ? 'pause' : 'play'} size={16} />
            </button>
          )}
        </div>
      )}
    </section>
  );
}

function HomeMediaRail({ section, selected, onSelect, onOpenItem, onPlayItem, library, onOpenLibrary }: {
  section: MediaSection;
  selected: ItemSummary;
  onSelect: (id: number) => void;
  onOpenItem: HomeActions['onOpenItem'];
  onPlayItem: HomeActions['onPlayItem'];
  library?: LibraryView;
  onOpenLibrary: HomeActions['onOpenLibrary'];
}) {
  const railRef = useRef<HTMLDivElement>(null);
  const hoverTimer = useRef<number | undefined>(undefined);
  const initialSelectedId = useRef(selected.id);
  const isResume = section.key === 'resume';
  const isNext = section.key === 'next-up';
  const playLabel = isResume ? '继续播放' : isNext ? '播放下一集' : '播放';
  const showPlay = canPlay(selected);
  const scrollRail = (direction: number) => {
    const rail = railRef.current;
    if (rail) rail.scrollBy({ left: direction * rail.clientWidth * 0.8 });
  };

  useEffect(() => {
    const rail = railRef.current;
    const card = rail?.querySelector<HTMLButtonElement>(`[data-media-choice="${initialSelectedId.current}"]`);
    if (rail && card && card.offsetLeft + card.offsetWidth > rail.clientWidth) {
      rail.scrollLeft = card.offsetLeft - (rail.clientWidth - card.offsetWidth) / 2;
    }
    return () => window.clearTimeout(hoverTimer.current);
  }, []);

  function browseRail(event: KeyboardEvent<HTMLDivElement>) {
    if (event.key !== 'ArrowLeft' && event.key !== 'ArrowRight') return;
    const card = event.target as HTMLElement;
    if (!card.hasAttribute('data-media-choice')) return;
    event.preventDefault();
    const next = event.key === 'ArrowLeft' ? card.previousElementSibling : card.nextElementSibling;
    if (next instanceof HTMLElement) next.focus();
  }

  return (
    <section id={`home-${section.key}`} className="home-panel home-strip" aria-label={section.label}>
      <div className="home-strip-info">
        <span className="home-strip-eyebrow">{section.label} · {kindLabels[selected.kind]}</span>
        <h1>{selected.title}</h1>
        <HomeMetadata item={selected} status={isResume ? resumeLabel(selected) : undefined} />
        {selected.original_title && selected.original_title !== selected.title && <p className="home-original-title">{selected.original_title}</p>}
        <div className="home-actions">
          {showPlay && <button type="button" className="home-glass" onClick={() => onPlayItem(selected, false)}><Icon name="play" />{playLabel}</button>}
          <button type="button" className="home-glass" onClick={() => onOpenItem(selected)}><Icon name="info" />详情</button>
        </div>
      </div>
      <div className="home-media-rail">
        <div className="home-rail-heading">
          <h2>{section.label}<span>{section.items.length} 项</span></h2>
          {library && <button type="button" className="home-rail-more" onClick={() => onOpenLibrary(library)}>查看全部<Icon name="chevronRight" size={17} /></button>}
          {section.items.length > 1 && (
            <div className="home-rail-arrows">
              <button type="button" className="home-glass home-glass--icon" aria-label={`向左滚动${section.label}`} onClick={() => scrollRail(-1)}><Icon name="back" size={16} /></button>
              <button type="button" className="home-glass home-glass--icon" aria-label={`向右滚动${section.label}`} onClick={() => scrollRail(1)}><Icon name="chevronRight" size={16} /></button>
            </div>
          )}
        </div>
        <div className="home-rail-cards" ref={railRef} role="group" aria-label={`${section.label}影片`} onKeyDown={browseRail}>
          {section.items.map((item) => {
            const progress = isResume ? progressPercent(item) : 0;
            const label = [episodeLabel(item), isResume ? resumeLabel(item) : item.release_year || kindLabels[item.kind]].filter(Boolean).join(' · ');
            return (
              <button
                key={item.id}
                type="button"
                className="home-rail-card"
                data-media-choice={item.id}
                aria-current={item.id === selected.id ? 'true' : undefined}
                onFocus={() => { window.clearTimeout(hoverTimer.current); onSelect(item.id); }}
                onMouseEnter={() => { hoverTimer.current = window.setTimeout(() => onSelect(item.id), 160); }}
                onMouseLeave={() => window.clearTimeout(hoverTimer.current)}
                onClick={() => { if ((isResume || isNext) && canPlay(item)) onPlayItem(item, false); else onOpenItem(item); }}
              >
                <span className="home-rail-art">
                  <HomeArtwork item={item} />
                  {progress > 0 && <span className="home-rail-progress" style={{ width: `${progress}%` }} aria-hidden="true" />}
                </span>
                <strong>{item.title}</strong>
                <small>{label}</small>
              </button>
            );
          })}
        </div>
      </div>
    </section>
  );
}

function HomeEmpty() {
  return (
    <div className="home-empty">
      <span className="home-empty-icon"><Icon name="library" size={30} /></span>
      <h1>片库还空着</h1>
      {api.getSession()?.user.role === 'admin' && <a className="home-glass" href="/admin/" target="_blank" rel="noopener noreferrer">去管理后台添加媒体库<Icon name="chevronRight" size={17} /></a>}
    </div>
  );
}

function HomeStage({ data, onOpenLibrary, onOpenItem, onPlayItem }: HomeActions & { data: HomeResponse }) {
  const [sectionKey, setSectionKey] = useState<SectionKey>('featured');
  const [heroId, setHeroId] = useState<number>();
  const rotationEnabled = heroRotation.useValue();
  const [selectedIds, setSelectedIds] = useState<Partial<Record<SectionKey, number>>>({});
  const [heroAccent, setHeroAccent] = useState<{ id: number; color?: string }>();
  const deck = useRef<HTMLDivElement>(null);
  const backgroundMotion = useBackgroundMotion();
  const sections = homeSections(data);
  const activeSection = sections.find(({ key }) => key === sectionKey) ?? sections[0];
  const activeIndex = sections.indexOf(activeSection);
  const nextSection = sections[activeIndex + 1];
  const heroes = sections.find((section): section is MediaSection => section.key === 'featured')?.items ?? [];
  const hero = heroes.find(({ id }) => id === heroId) ?? heroes[0];

  function movePage(direction: DeckDirection) {
    const next = sections[activeIndex + direction];
    if (!next) return false;
    if (deck.current?.querySelector('.home-page-slot')?.contains(document.activeElement)) {
      deck.current.querySelector<HTMLButtonElement>(`button[data-section="${next.key}"]`)?.focus({ preventScroll: true });
    }
    setSectionKey(next.key);
    return true;
  }
  useStageDeckGestures(deck, movePage, (direction) => Boolean(sections[activeIndex + direction]));

  function handlePageKey(event: KeyboardEvent<HTMLDivElement>) {
    if (sections.length < 2) return;
    const fromRail = (event.target as HTMLElement).closest('.home-page-rail');
    const direction = event.key === 'PageDown' || (fromRail && event.key === 'ArrowDown') ? 1
      : event.key === 'PageUp' || (fromRail && event.key === 'ArrowUp') ? -1 : 0;
    const next = direction ? sections[activeIndex + direction] : undefined;
    if (!next) return;
    event.preventDefault();
    setSectionKey(next.key);
    event.currentTarget.querySelector<HTMLButtonElement>(`button[data-section="${next.key}"]`)?.focus();
  }

  if (!activeSection) return <div ref={deck} className="home-stage"><HomeEmpty /></div>;

  const selected = activeSection.key === 'libraries' ? undefined
    : activeSection.items.find(({ id }) => id === (activeSection.key === 'featured' ? heroId : selectedIds[activeSection.key])) ?? activeSection.items[0];
  const libraryKind = activeSection.key === 'movies' ? 'movie' : activeSection.key === 'series' ? 'tv' : undefined;
  const library = selected && libraryKind && activeSection.key !== 'libraries'
    && activeSection.items.every((item) => item.library_id === selected.library_id)
    ? data.views.find(({ id, kind }) => id === selected.library_id && kind === libraryKind) : undefined;

  return (
    <div ref={deck} className="home-stage" data-background-motion={backgroundMotion} onKeyDown={handlePageKey}
      style={heroAccent?.color ? { '--home-amber': heroAccent.color } as CSSProperties : undefined}>
      <HomeStageBackdrop item={selected} onAccent={activeSection.key === 'featured' && hero
        ? (color) => setHeroAccent((current) => current?.id === hero.id && current.color === color ? current : { id: hero.id, color })
        : undefined} />
      {sections.length > 1 && (
        <nav className="home-page-rail" aria-label="页面分页">
          {sections.map((section) => (
            <button
              key={section.key}
              type="button"
              data-section={section.key}
              aria-label={section.label}
              aria-current={section.key === activeSection.key ? 'step' : undefined}
              onClick={() => setSectionKey(section.key)}
            >
              <span className="home-page-dot" aria-hidden="true" />
              <span className="home-page-label" aria-hidden="true">{section.label}</span>
            </button>
          ))}
          {activeIndex === 0 && nextSection && (
            <button type="button" className="home-page-next" aria-label={`下一页：${nextSection.label}`} onClick={(event) => {
              setSectionKey(nextSection.key);
              event.currentTarget.parentElement?.querySelector<HTMLButtonElement>(`button[data-section="${nextSection.key}"]`)?.focus();
            }}>
              <Icon name="arrowDown" size={14} />
              <span className="home-page-label" aria-hidden="true">{nextSection.label}</span>
            </button>
          )}
        </nav>
      )}
      <div className="home-page-slot" key={activeSection.key}>
      {activeSection.key === 'libraries' ? (
        <section id="home-libraries" className="home-panel home-libraries" aria-label="媒体库">
          {sections.length === 1 && activeSection.views.every(({ item_count }) => item_count === 0) ? <HomeEmpty /> : <h1>媒体库</h1>}
          <div className="home-library-tiles">
            {activeSection.views.map((view) => (
              <button type="button" key={view.id} onClick={() => onOpenLibrary(view)}>
                <Icon name="library" size={20} />
                <span><strong>{view.name}</strong><small>{view.item_count} 项</small></span>
                <Icon name="chevronRight" size={16} />
              </button>
            ))}
          </div>
        </section>
      ) : selected && (activeSection.key === 'featured' ? (
        <HomeFeatured
          items={activeSection.items}
          selected={selected}
          onSelect={setHeroId}
          onOpenItem={onOpenItem}
          rotationEnabled={rotationEnabled}
          onToggleRotation={() => heroRotation.setValue(!rotationEnabled)}
        />
      ) : (
        <HomeMediaRail
          key={activeSection.key}
          section={activeSection}
          selected={selected}
          onSelect={(id) => setSelectedIds((ids) => ({ ...ids, [activeSection.key]: id }))}
          onOpenItem={onOpenItem}
          onPlayItem={onPlayItem}
          library={library}
          onOpenLibrary={onOpenLibrary}
        />
      ))}
      </div>
    </div>
  );
}

export function HomePage({ homeQuery, ...props }: HomeActions & { homeQuery: UseQueryResult<HomeResponse> }) {
  const { data, error, refetch } = homeQuery;
  if (data) return <HomeStage {...props} data={data} />;
  return (
    <section className="home-stage home-status" aria-busy={!error} aria-label={error ? undefined : '正在加载首页'}>
      {error ? (
        <div className="home-empty">
          <span className="home-empty-icon"><Icon name="info" size={30} /></span>
          <h1 role="alert">无法加载片库</h1>
          <button type="button" className="home-glass" onClick={() => void refetch()}>重试</button>
        </div>
      ) : <span className="spinner" aria-hidden="true" />}
    </section>
  );
}
