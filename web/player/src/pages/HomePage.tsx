import { useCallback, useEffect, useMemo, useRef, useState, type CSSProperties, type KeyboardEvent } from 'react';
import { useQuery, useQueryCache, type UseQueryResult } from '@goby/shared/queryCache';
import { EmptyState } from '../components/EmptyState';
import { Icon } from '../components/Icons';
import { api, safeResolveMediaUrl, type HomeResponse, type ItemSummary, type LibraryView } from '../lib/api.ts';
import { progressPercent } from '../lib/format.ts';
import { useStageDeckGestures, type DeckDirection } from '../lib/stageDeckGestures.ts';
import { HomeStageBackdrop } from '../components/HomeStageBackdrop';
import { useBackgroundMotion } from '../lib/backgroundMotion.ts';
import { heroRotation } from '../lib/stagePreferences.ts';
import './home.css';

export interface HomePageProps {
  homeQuery: UseQueryResult<HomeResponse>;
  onOpenLibrary: (library: LibraryView) => void;
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (item: ItemSummary, restart?: boolean) => void;
  isAdmin?: boolean;
  onOpenMovies?: () => void;
  onOpenSeries?: () => void;
  onNotify?: (message: string) => void;
}

type SectionKey = 'featured' | 'resume' | 'movies' | 'series';
type MediaSection = { key: SectionKey; label: string; items: ItemSummary[] };

const kindLabels: Record<ItemSummary['kind'], string> = {
  movie: '电影',
  series: '剧集',
  season: '季',
  episode: '单集',
  album: '专辑',
  track: '音轨',
  other: '媒体',
};

function mergeContinueWatching(resume: ItemSummary[], nextUp: ItemSummary[]): ItemSummary[] {
  if (!nextUp.length) return resume;
  const seen = new Set(resume.map((item) => item.id));
  const merged = [...resume];
  for (const item of nextUp) {
    if (!seen.has(item.id)) {
      seen.add(item.id);
      merged.push(item);
    }
  }
  return merged;
}

function homeSections({ latest, resume, next_up: nextUp }: HomeResponse): MediaSection[] {
  const continueWatching = mergeContinueWatching(resume, nextUp);
  const movies = latest.filter((item) => item.kind === 'movie');
  const series = latest.filter((item) => item.kind === 'series' || item.kind === 'episode' || item.kind === 'season');
  const video = latest.filter((item) => item.kind === 'movie' || item.kind === 'series');
  const featured = (video.length ? video : latest.length ? latest : continueWatching).slice(0, 6);
  const sections: MediaSection[] = [
    { key: 'featured', label: '精选', items: featured },
    { key: 'resume', label: '继续观看', items: continueWatching },
    { key: 'movies', label: '最新电影', items: movies },
    { key: 'series', label: '最新剧集', items: series },
  ];
  return sections.filter(({ items }) => items.length > 0);
}

function duration(ms: number | undefined): string {
  if (!ms || ms < 0) return '';
  const totalMinutes = Math.max(1, Math.round(ms / 60_000));
  const hours = Math.floor(totalMinutes / 60);
  const mins = totalMinutes % 60;
  if (hours > 0) {
    return mins > 0 ? `${hours} 小时 ${String(mins).padStart(2, '0')} 分` : `${hours} 小时`;
  }
  return `${totalMinutes} 分钟`;
}

function episodeLabel(item: ItemSummary): string {
  if (item.kind !== 'episode') return '';
  return [item.group_num && `第 ${item.group_num} 季`, item.item_num && `第 ${item.item_num} 集`].filter(Boolean).join(' ');
}

function resumeRemaining(item: ItemSummary): string {
  const progress = progressPercent(item);
  if (item.duration_ms && progress > 0 && progress < 100) {
    return `剩余 ${duration(item.duration_ms * (1 - progress / 100))}`;
  }
  return duration(item.duration_ms);
}

function yearTagLabel(item: ItemSummary, maxTags = 2): string {
  return [item.release_year, item.tags?.slice(0, maxTags).join(' / ')].filter(Boolean).join(' · ');
}

function canPlay(item: ItemSummary): boolean {
  return item.kind !== 'series' && item.kind !== 'season' && item.kind !== 'album';
}

function HomeArtwork({ item }: { item: ItemSummary }) {
  const [failedSrc, setFailedSrc] = useState('');
  const signedUrl = item.backdrop_url || item.poster_url;
  const src = safeResolveMediaUrl(api, signedUrl) ?? '';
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

function HomeMetadata({
  item,
  mode = 'featured',
  isResume = false,
}: {
  item: ItemSummary;
  mode?: 'featured' | 'strip';
  isResume?: boolean;
}) {
  if (mode === 'strip') {
    if (isResume) {
      const remaining = resumeRemaining(item);
      if (remaining) {
        return <div className="home-meta"><span>{remaining}</span></div>;
      }
      if (item.community_rating != null) {
        return (
          <div className="home-meta">
            <span className="home-rating" aria-label={`评分 ${item.community_rating.toFixed(1)}`}>
              <Icon name="star" size={14} />
              <span>{item.community_rating.toFixed(1)}</span>
            </span>
          </div>
        );
      }
      return null;
    }

    const parts = [episodeLabel(item), duration(item.duration_ms)].filter(Boolean);
    if (!parts.length && item.community_rating == null) return null;
    return (
      <div className="home-meta">
        {item.community_rating != null && (
          <span className="home-rating" aria-label={`评分 ${item.community_rating.toFixed(1)}`}>
            <Icon name="star" size={14} />
            <span>{item.community_rating.toFixed(1)}</span>
          </span>
        )}
        {parts.map((part, index) => (
          <span key={index} className="home-meta-bit">
            {(index > 0 || item.community_rating != null) && (
              <span className="home-meta-separator" aria-hidden="true">·</span>
            )}
            <span>{part}</span>
          </span>
        ))}
      </div>
    );
  }

  const parts = [
    item.release_year,
    episodeLabel(item),
    item.tags?.slice(0, 3).join(' / '),
    duration(item.duration_ms),
  ].filter(Boolean);
  if (!parts.length && item.community_rating == null) return null;

  return (
    <div className="home-meta">
      {parts.map((part, index) => (
        <span key={index} className="home-meta-bit">
          <span>{part}</span>
          {index < parts.length - 1 && <span className="home-meta-separator" aria-hidden="true">·</span>}
        </span>
      ))}
      {item.community_rating != null && (
        <span className="home-rating" aria-label={`评分 ${item.community_rating.toFixed(1)}`}>
          <Icon name="star" size={17} />
          <span>{item.community_rating.toFixed(1)}</span>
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

function HomeFeatured({
  items,
  selected,
  onSelect,
  onOpenItem,
  onPlayItem,
  onNotify,
  rotationEnabled,
}: {
  items: ItemSummary[];
  selected: ItemSummary;
  onSelect: (id: number) => void;
  onOpenItem: HomePageProps['onOpenItem'];
  onPlayItem: HomePageProps['onPlayItem'];
  onNotify?: HomePageProps['onNotify'];
  rotationEnabled: boolean;
}) {
  const cache = useQueryCache();
  const motionAllowed = useMotionAllowed();
  const [focusWithin, setFocusWithin] = useState(false);
  const [hovering, setHovering] = useState(false);
  const [pendingFavorite, setPendingFavorite] = useState(false);
  const selectedIndex = items.indexOf(selected);
  const nextId = items[(selectedIndex + 1) % items.length].id;
  const rotating = rotationEnabled && motionAllowed && !hovering && !focusWithin && items.length > 1;
  const favorite = Boolean(selected.user_state?.favorite);
  const featuredDetail = useQuery(
    ['item', selected.id] as const,
    (signal) => api.getItem(selected.id, signal),
    { staleTimeMs: 5 * 60_000 },
  );
  const featuredOverview = featuredDetail.data?.overview?.trim() || '';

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
      cache.invalidateMany([
        ['item', id],
        ['library', `lib-${libraryId}`],
        ['library', 'cat-movie'],
        ['library', 'cat-series'],
        ['library', 'favorites'],
        'library-tab-counts',
        'search-browse',
      ]);
      onNotify?.(updated.favorite ? '已加入收藏' : '已取消收藏');
    } catch {
      onNotify?.('收藏更新失败，请重试');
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

  const playable = canPlay(selected);

  return (
    <section
      id="home-featured"
      className="home-panel home-featured"
      aria-label="精选"
      onFocus={() => setFocusWithin(true)}
      onBlur={(event) => { if (!event.currentTarget.contains(event.relatedTarget)) setFocusWithin(false); }}
    >
      <button
        type="button"
        className="stage-click-target"
        tabIndex={-1}
        aria-label={playable ? `播放 ${selected.title}` : `查看 ${selected.title} 详情`}
        onClick={() => { if (playable) onPlayItem(selected, false); else onOpenItem(selected); }}
      />
      <div
        className="home-feature-info"
        onMouseEnter={() => setHovering(true)}
        onMouseLeave={() => setHovering(false)}
      >
        <div className="home-eyebrow"><span className="home-pill">最新入库</span><span>{kindLabels[selected.kind]}</span></div>
        <h1>{selected.title}</h1>
        <HomeMetadata item={selected} mode="featured" />
        {featuredOverview && (
          <p className="home-feature-overview">{featuredOverview}</p>
        )}
        {!featuredOverview && selected.original_title && selected.original_title !== selected.title && (
          <p className="home-original-title">{selected.original_title}</p>
        )}
        <div className="home-actions">
          <button type="button" className="home-glass" onClick={() => onOpenItem(selected)}>
            <Icon name="info" size={22} />详情
          </button>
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
        </div>
        {items.length > 1 && (
          <div className="home-hero-dots" role="group" aria-label="精选分页" onKeyDown={browseThumbnails}>
            {items.map((item) => (
              <button
                key={item.id}
                type="button"
                data-feature-choice
                aria-label={`精选：${item.title}`}
                aria-pressed={item.id === selected.id}
                onClick={() => onSelect(item.id)}
              />
            ))}
          </div>
        )}
      </div>
      {items.length > 1 && (
        <div
          className="home-hero-thumbnails"
          role="group"
          aria-label="精选影片"
          onMouseEnter={() => setHovering(true)}
          onMouseLeave={() => setHovering(false)}
          onKeyDown={browseThumbnails}
        >
          {items.map((item) => (
            <button
              key={item.id}
              type="button"
              data-feature-choice
              title={item.title}
              aria-label={`精选：${item.title}`}
              aria-pressed={item.id === selected.id}
              onClick={() => onSelect(item.id)}
            >
              <HomeArtwork item={item} />
              {item.id === selected.id && (
                <span className={`home-hero-progress${rotating ? ' is-rotating' : ''}`} aria-hidden="true" />
              )}
            </button>
          ))}
        </div>
      )}
    </section>
  );
}

function HomeMediaRail({
  section,
  selected,
  seriesTitles,
  onSelect,
  onOpenItem,
  onPlayItem,
  onViewAll,
}: {
  section: MediaSection;
  selected: ItemSummary;
  seriesTitles: Map<number, string>;
  onSelect: (id: number) => void;
  onOpenItem: HomePageProps['onOpenItem'];
  onPlayItem: HomePageProps['onPlayItem'];
  onViewAll?: () => void;
}) {
  const railRef = useRef<HTMLDivElement>(null);
  const hoverTimer = useRef<number | undefined>(undefined);
  const pointerDownSelectedId = useRef<number | null>(null);
  const pointerActive = useRef(false);
  const initialSelectedId = useRef(selected.id);
  const [scrollBounds, setScrollBounds] = useState({ left: false, right: false });
  const isResume = section.key === 'resume';

  const syncScrollBounds = useCallback(() => {
    const rail = railRef.current;
    if (!rail) return;
    const left = rail.scrollLeft > 2;
    const right = rail.scrollLeft + rail.clientWidth < rail.scrollWidth - 2;
    setScrollBounds((prev) => (prev.left === left && prev.right === right ? prev : { left, right }));
  }, []);

  const scrollRail = (direction: number) => {
    const rail = railRef.current;
    if (rail) rail.scrollBy({ left: direction * rail.clientWidth * 0.8, behavior: 'smooth' });
  };

  useEffect(() => {
    const rail = railRef.current;
    if (!rail) return;
    const card = rail.querySelector<HTMLButtonElement>(`[data-media-choice="${initialSelectedId.current}"]`);
    if (card && card.offsetLeft + card.offsetWidth > rail.clientWidth) {
      rail.scrollLeft = card.offsetLeft - (rail.clientWidth - card.offsetWidth) / 2;
    }
    syncScrollBounds();
    const observer = typeof ResizeObserver === 'function' ? new ResizeObserver(syncScrollBounds) : null;
    observer?.observe(rail);
    window.addEventListener('resize', syncScrollBounds);
    return () => {
      window.clearTimeout(hoverTimer.current);
      observer?.disconnect();
      window.removeEventListener('resize', syncScrollBounds);
    };
  }, [syncScrollBounds]);

  useEffect(() => {
    syncScrollBounds();
  }, [section.items.length, syncScrollBounds]);

  function openSelected(item: ItemSummary) {
    if (isResume && canPlay(item)) onPlayItem(item, false);
    else onOpenItem(item);
  }

  function browseRail(event: KeyboardEvent<HTMLDivElement>) {
    if (event.key !== 'ArrowLeft' && event.key !== 'ArrowRight') return;
    const card = event.target as HTMLElement;
    if (!card.hasAttribute('data-media-choice')) return;
    event.preventDefault();
    const next = event.key === 'ArrowLeft' ? card.previousElementSibling : card.nextElementSibling;
    if (next instanceof HTMLElement) next.focus();
  }

  const selectedParentTitle = selected.kind === 'episode' && selected.series_id
    ? seriesTitles.get(selected.series_id)
    : undefined;
  const selectedTitle = selectedParentTitle ?? selected.title;
  const selectedEp = episodeLabel(selected);
  const selectedYearTags = yearTagLabel(selected, 2);
  const stripEyebrow = isResume
    ? (selected.kind === 'episode'
      ? ([selectedEp, selectedParentTitle ? selected.title : ''].filter(Boolean).join(' · ') || selectedYearTags || kindLabels[selected.kind])
      : (selectedYearTags || kindLabels[selected.kind]))
    : (selectedYearTags || kindLabels[selected.kind]);

  return (
    <section id={`home-${section.key}`} className="home-panel home-strip" aria-label={section.label}>
      <button
        type="button"
        className="stage-click-target"
        tabIndex={-1}
        aria-label={isResume && canPlay(selected) ? `继续播放 ${selectedTitle}` : `查看 ${selectedTitle} 详情`}
        onClick={() => openSelected(selected)}
      />
      <div className="home-strip-info" key={selected.id}>
        <span className="home-strip-eyebrow">{stripEyebrow}</span>
        <h1>{selectedTitle}</h1>
        <HomeMetadata item={selected} mode="strip" isResume={isResume} />
        {selected.original_title && selected.original_title !== selected.title && (
          <p className="home-original-title">{selected.original_title}</p>
        )}
      </div>
      <div className="home-media-rail">
        <div className="home-rail-heading">
          <h2>{section.label}</h2>
          {onViewAll && (
            <button type="button" className="home-rail-more" onClick={onViewAll}>
              查看全部<Icon name="chevronRight" size={15} />
            </button>
          )}
        </div>
        <div
          className="home-rail-cards"
          ref={railRef}
          role="group"
          aria-label={`${section.label}影片`}
          onScroll={syncScrollBounds}
          onKeyDown={browseRail}
        >
          {section.items.map((item) => {
            const isActive = item.id === selected.id;
            const progress = isResume ? progressPercent(item) : 0;
            const parentTitle = item.kind === 'episode' && item.series_id
              ? seriesTitles.get(item.series_id)
              : undefined;
            const cardTitle = parentTitle ?? item.title;
            const ep = episodeLabel(item);
            const cardSub = isResume
              ? (item.kind === 'episode'
                ? ([ep, parentTitle ? item.title : ''].filter(Boolean).join(' · ') || resumeRemaining(item))
                : (resumeRemaining(item) || [item.release_year, item.tags?.[0]].filter(Boolean).join(' · ') || kindLabels[item.kind]))
              : ([item.release_year, item.tags?.[0]].filter(Boolean).join(' · ') || kindLabels[item.kind]);

            return (
              <button
                key={item.id}
                type="button"
                className={`home-rail-card${isActive ? ' is-active' : ''}`}
                data-media-choice={item.id}
                aria-current={isActive ? 'true' : undefined}
                onPointerDown={() => {
                  pointerActive.current = true;
                  pointerDownSelectedId.current = isActive ? item.id : null;
                }}
                onPointerUp={() => {
                  pointerActive.current = false;
                }}
                onPointerCancel={() => {
                  pointerActive.current = false;
                  pointerDownSelectedId.current = null;
                }}
                onFocus={() => {
                  if (pointerActive.current) return;
                  window.clearTimeout(hoverTimer.current);
                  onSelect(item.id);
                }}
                onPointerEnter={(event) => {
                  if (event.pointerType !== 'mouse') return;
                  hoverTimer.current = window.setTimeout(() => onSelect(item.id), 160);
                }}
                onPointerLeave={() => window.clearTimeout(hoverTimer.current)}
                onClick={(event) => {
                  window.clearTimeout(hoverTimer.current);
                  const fromPointer = event.detail > 0;
                  const wasAlreadySelected = fromPointer ? pointerDownSelectedId.current === item.id : isActive;
                  pointerDownSelectedId.current = null;
                  if (!wasAlreadySelected) {
                    onSelect(item.id);
                    return;
                  }
                  openSelected(item);
                }}
              >
                <span className="home-rail-art">
                  <HomeArtwork item={item} />
                  {progress > 0 && (
                    <span className="home-rail-progress" aria-hidden="true">
                      <span style={{ width: `${progress}%` }} />
                    </span>
                  )}
                </span>
                <strong>{cardTitle}</strong>
                <small>{cardSub}</small>
              </button>
            );
          })}
        </div>
        {scrollBounds.left && (
          <button
            type="button"
            className="home-rail-arrow home-rail-arrow--left"
            aria-label={`向左滚动${section.label}`}
            onClick={() => scrollRail(-1)}
          >
            <Icon name="back" size={20} />
          </button>
        )}
        {scrollBounds.right && (
          <button
            type="button"
            className="home-rail-arrow home-rail-arrow--right"
            aria-label={`向右滚动${section.label}`}
            onClick={() => scrollRail(1)}
          >
            <Icon name="chevronRight" size={20} />
          </button>
        )}
      </div>
    </section>
  );
}

function HomeEmpty({ isAdmin }: { isAdmin: boolean }) {
  return (
    <EmptyState
      variant="full"
      icon="film"
      title="片库还空着"
      actions={
        isAdmin
          ? [
              {
                label: '去管理后台添加媒体库',
                variant: 'primary',
                icon: 'externalLink',
                href: '/admin/',
                target: '_blank',
                rel: 'noopener noreferrer',
                title: '在新标签页打开管理端',
              },
            ]
          : undefined
      }
    />
  );
}

function HomeStage({
  data,
  isAdmin,
  onOpenLibrary,
  onOpenMovies,
  onOpenSeries,
  onOpenItem,
  onPlayItem,
  onNotify,
}: Omit<HomePageProps, 'homeQuery'> & { data: HomeResponse }) {
  const [sectionKey, setSectionKey] = useState<SectionKey>('featured');
  const [heroId, setHeroId] = useState<number>();
  const rotationEnabled = heroRotation.useValue();
  const [selectedIds, setSelectedIds] = useState<Partial<Record<SectionKey, number>>>({});
  const [heroAccent, setHeroAccent] = useState<{ id: number; color?: string }>();
  const deck = useRef<HTMLDivElement>(null);
  const backgroundMotion = useBackgroundMotion();
  const sections = useMemo(() => homeSections(data), [data]);
  const seriesTitles = useMemo(() => {
    const map = new Map<number, string>();
    for (const item of data.latest) {
      if (item.kind === 'series') map.set(item.id, item.title);
    }
    return map;
  }, [data.latest]);

  const activeSection = sections.find(({ key }) => key === sectionKey) ?? sections[0];
  const activeIndex = activeSection ? sections.indexOf(activeSection) : -1;
  const nextSection = activeIndex >= 0 ? sections[activeIndex + 1] : undefined;
  const heroes = sections.find((section) => section.key === 'featured')?.items ?? [];
  const hero = heroes.find(({ id }) => id === heroId) ?? heroes[0];
  const resolvedIsAdmin = isAdmin ?? api.getSession()?.user.role === 'admin';

  const movePage = useCallback((direction: DeckDirection) => {
    const next = sections[activeIndex + direction];
    if (!next) return false;
    if (deck.current?.querySelector('.home-page-slot')?.contains(document.activeElement)) {
      deck.current.querySelector<HTMLButtonElement>(`button[data-section="${next.key}"]`)?.focus({ preventScroll: true });
    }
    setSectionKey(next.key);
    return true;
  }, [sections, activeIndex]);

  useStageDeckGestures(deck, movePage, (direction) => Boolean(sections[activeIndex + direction]));

  useEffect(() => {
    if (sections.length < 2) return;
    function onKeyDown(event: globalThis.KeyboardEvent) {
      if (event.defaultPrevented || event.altKey || event.ctrlKey || event.metaKey) return;
      const target = event.target instanceof Element ? event.target : null;
      if (target?.closest('input,textarea,select,dialog,[role="menu"],[role="dialog"],[role="listbox"],[contenteditable]')) return;
      if (event.key === ' ' && target?.closest('button,a')) return;

      let targetIndex: number | undefined;
      if ((event.key === 'ArrowDown' || event.key === 'PageDown') && !event.shiftKey) {
        targetIndex = activeIndex + 1;
      } else if ((event.key === 'ArrowUp' || event.key === 'PageUp') && !event.shiftKey) {
        targetIndex = activeIndex - 1;
      } else if (event.key === ' ') {
        targetIndex = activeIndex + (event.shiftKey ? -1 : 1);
      } else if (event.key === 'Home' && !event.shiftKey) {
        targetIndex = 0;
      } else if (event.key === 'End' && !event.shiftKey) {
        targetIndex = sections.length - 1;
      }

      if (targetIndex === undefined) return;
      event.preventDefault();
      const clamped = Math.max(0, Math.min(sections.length - 1, targetIndex));
      if (clamped === activeIndex) return;
      const next = sections[clamped];
      if (!next) return;
      if (target?.closest('.home-page-rail')) {
        deck.current?.querySelector<HTMLButtonElement>(`button[data-section="${next.key}"]`)?.focus({ preventScroll: true });
      } else if (deck.current?.querySelector('.home-page-slot')?.contains(document.activeElement)) {
        deck.current.focus({ preventScroll: true });
      }
      setSectionKey(next.key);
    }

    document.addEventListener('keydown', onKeyDown);
    return () => document.removeEventListener('keydown', onKeyDown);
  }, [sections, activeIndex]);

  if (!activeSection) {
    return (
      <div ref={deck} className="home-stage" tabIndex={-1}>
        <HomeEmpty isAdmin={resolvedIsAdmin} />
      </div>
    );
  }

  const selected = activeSection.items.find(
    ({ id }) => id === (activeSection.key === 'featured' ? heroId : selectedIds[activeSection.key]),
  ) ?? activeSection.items[0];

  const singleMovieLib = (() => {
    const movieLibs = data.views.filter((v) => v.kind === 'movie');
    return movieLibs.length === 1 ? movieLibs[0] : undefined;
  })();
  const singleSeriesLib = (() => {
    const tvLibs = data.views.filter((v) => v.kind === 'tv');
    return tvLibs.length === 1 ? tvLibs[0] : undefined;
  })();

  const viewAllHandler = activeSection.key === 'movies'
    ? (onOpenMovies ?? (singleMovieLib ? () => onOpenLibrary(singleMovieLib) : undefined))
    : activeSection.key === 'series'
      ? (onOpenSeries ?? (singleSeriesLib ? () => onOpenLibrary(singleSeriesLib) : undefined))
      : undefined;

  const accentStyle = heroAccent?.color
    ? ({ '--home-amber': heroAccent.color, '--accent': heroAccent.color } as CSSProperties)
    : undefined;

  return (
    <div
      ref={deck}
      className="home-stage"
      tabIndex={-1}
      data-background-motion={backgroundMotion}
      style={accentStyle}
    >
      <HomeStageBackdrop
        item={selected}
        mode={activeSection.key === 'featured' ? 'featured' : 'strip'}
        onAccent={activeSection.key === 'featured' && hero
          ? (color) => setHeroAccent((current) => current?.id === hero.id && current.color === color ? current : { id: hero.id, color })
          : undefined}
      />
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
          {activeIndex < sections.length - 1 && nextSection && (
            <button
              type="button"
              className="home-page-next"
              aria-label={`下一页：${nextSection.label}`}
              onClick={(event) => {
                setSectionKey(nextSection.key);
                event.currentTarget.parentElement?.querySelector<HTMLButtonElement>(`button[data-section="${nextSection.key}"]`)?.focus();
              }}
            >
              <Icon name="chevronDown" size={14} strokeWidth={2.2} />
              <span className="home-page-label" aria-hidden="true">{nextSection.label}</span>
            </button>
          )}
        </nav>
      )}
      <div className="home-page-slot" key={activeSection.key}>
        {activeSection.key === 'featured' ? (
          <HomeFeatured
            items={activeSection.items}
            selected={selected}
            onSelect={setHeroId}
            onOpenItem={onOpenItem}
            onPlayItem={onPlayItem}
            onNotify={onNotify}
            rotationEnabled={rotationEnabled}
          />
        ) : (
          <HomeMediaRail
            key={activeSection.key}
            section={activeSection}
            selected={selected}
            seriesTitles={seriesTitles}
            onSelect={(id) => setSelectedIds((ids) => ({ ...ids, [activeSection.key]: id }))}
            onOpenItem={onOpenItem}
            onPlayItem={onPlayItem}
            onViewAll={viewAllHandler}
          />
        )}
      </div>
    </div>
  );
}

export function HomePage({ homeQuery, ...props }: HomePageProps) {
  const { data, error, refetch } = homeQuery;
  if (data) return <HomeStage {...props} data={data} />;
  return (
    <section className="home-stage home-status" aria-busy={!error} aria-label={error ? undefined : '正在加载首页'}>
      {error ? (
        <EmptyState
          variant="full"
          icon="info"
          title="无法加载片库"
          actions={[{ label: '重试', variant: 'primary', onClick: () => void refetch() }]}
        />
      ) : (
        <span className="spinner" aria-hidden="true" />
      )}
    </section>
  );
}
