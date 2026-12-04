import { useEffect, useMemo, useState, type CSSProperties } from 'react';
import type { MediaItem } from '../types';
import { api } from '../lib/api';
import { savedPage, savePage } from '../lib/navigation';
import { formatDuration, mediaBadges, progressPercent } from '../lib/format';
import { useApp } from '../context';
import { EmptyState, Icon, MediaImage, PageState, StageDeck, StageRail } from '../components';
import './home.css';

interface HomeSection {
  key: 'featured' | 'resume' | 'movies' | 'series';
  label: string;
  items: MediaItem[];
  resume?: boolean;
  morePage?: 'movies' | 'series';
}

function videoBadges(item: MediaItem) {
  return mediaBadges(item).filter(badge => /^(?:\d+p|[48]K|HDR|HLG|Dolby Vision)/.test(badge));
}

function HomeFeaturedMeta({ item }: { item: MediaItem }) {
  const source = item.MediaSources?.[0];
  const streams = source?.MediaStreams ?? item.MediaStreams ?? [];
  const audio = streams.find(stream => stream.Type === 'Audio' && stream.Index === source?.DefaultAudioStreamIndex)
    ?? streams.find(stream => stream.Type === 'Audio' && stream.IsDefault)
    ?? streams.find(stream => stream.Type === 'Audio');
  const atmos = audio && /atmos|全景声/i.test([audio.Profile, audio.DisplayTitle, audio.Title].filter(Boolean).join(' '));
  const audioBadge = !audio ? '' : atmos ? '杜比全景声' : audio.Channels === 2 ? '立体声' : audio.Channels === 1 ? '单声道'
    : ['ac3', 'eac3'].includes(audio.Codec?.toLowerCase() ?? '') && audio.Channels === 6 ? '杜比 5.1' : '';
  const bits = [item.ProductionYear, item.Genres?.join(' / '), item.Type === 'Series' ? item.ChildCount ? `${item.ChildCount} 季` : '' : formatDuration(item.RunTimeTicks || source?.RunTimeTicks)].filter(Boolean);
  const badges = [...videoBadges(item), audioBadge].filter(Boolean);
  return <div className="media-meta home-featured-meta">
    {bits.map((bit, index) => <span className="home-meta-bit" key={`${index}-${bit}`}>{index > 0 && <span className="home-meta-separator" aria-hidden="true">·</span>}<span>{bit}</span></span>)}
    {item.CommunityRating != null && <span className="rating"><Icon name="star" size={17} fill="currentColor"/>{item.CommunityRating.toFixed(1)}</span>}
    {badges.length > 0 && <span className="home-featured-badges">{badges.map(badge => <span key={badge} className="spec-badge">{badge}</span>)}</span>}
  </div>;
}

function HomeStripInfo({ item, resume }: { item: MediaItem; resume: boolean }) {
  const [displayedItem, setDisplayedItem] = useState(item);
  const exiting = displayedItem.Id !== item.Id;
  const displayed = exiting ? displayedItem : item;

  useEffect(() => {
    if (displayedItem.Id === item.Id) {
      if (displayedItem !== item) setDisplayedItem(item);
      return;
    }
    if (matchMedia('(prefers-reduced-motion: reduce)').matches) {
      setDisplayedItem(item);
      return;
    }
    // Only presentation is delayed; playback and the rail keep the current item.
    const timer = window.setTimeout(() => setDisplayedItem(item), 150);
    return () => window.clearTimeout(timer);
  }, [item, displayedItem.Id]);

  const episode = displayed.Type === 'Episode';
  const episodeLabel = [displayed.ParentIndexNumber != null ? `第 ${displayed.ParentIndexNumber} 季` : '', displayed.IndexNumber != null ? `第 ${displayed.IndexNumber} 集` : ''].filter(Boolean).join(' ');
  const progress = progressPercent(displayed);
  const duration = displayed.RunTimeTicks || displayed.MediaSources?.[0]?.RunTimeTicks;
  const remaining = duration ? `剩余 ${progress >= 100 ? '0分钟' : formatDuration(duration * (1 - progress / 100))}` : '';
  const status = progress > 0 ? remaining || `已看 ${Math.round(progress)}%` : episode ? '下一集' : formatDuration(duration);
  const metadata = resume
    ? status
    : [displayed.CommunityRating != null ? `★ ${displayed.CommunityRating.toFixed(1)}` : '', displayed.Type === 'Series' ? displayed.ChildCount ? `${displayed.ChildCount} 季` : '' : formatDuration(duration), videoBadges(displayed).join(' ')].filter(Boolean).join(' · ');
  const title = episode ? displayed.SeriesName || displayed.Name : displayed.Name;
  const eyebrow = resume
    ? episode
      ? [episodeLabel, displayed.SeriesName ? displayed.Name : ''].filter(Boolean).join(' · ') || '剧集'
      : [displayed.ProductionYear, displayed.Genres?.join(' / ')].filter(Boolean).join(' · ')
    : [displayed.ProductionYear, displayed.Genres?.join(' / ')].filter(Boolean).join(' · ');

  return <div className="strip-info home-strip-info" data-stage-info>
    <div key={displayed.Id} className={`home-strip-info-content${exiting ? ' home-strip-info-out' : ''}`}>
      {eyebrow && <span className="strip-eyebrow">{eyebrow}</span>}
      <h1>{title}</h1>
      {metadata && <div className="media-meta">{metadata}</div>}
      {displayed.Overview && <p>{displayed.Overview}</p>}
    </div>
  </div>;
}

export function HomePage() {
  const { session, prefs, navigate, play, notify, revision, changed, setBackdrop } = useApp();
  const [page, setPage] = useState(() => savedPage('home', 4));
  const [hero, setHero] = useState(0);
  const [focus, setFocus] = useState<Record<string, number>>({});
  const [catalog, setCatalog] = useState<{ movies: MediaItem[]; series: MediaItem[]; resume: MediaItem[] } | null>(null);
  const [error, setError] = useState('');
  const [retry, setRetry] = useState(0);
  const [heroPaused, setHeroPaused] = useState(false);
  const [heroCycle, setHeroCycle] = useState(0);
  useEffect(() => {
    const controller = new AbortController();
    setError('');
    Promise.all([api.latest({ IncludeItemTypes: 'Movie', Limit: 12 }), api.latest({ IncludeItemTypes: 'Series', Limit: 18 }), api.resume(12)])
      .then(([movies, series, resume]) => { if (!controller.signal.aborted) setCatalog({ movies, series, resume: resume.Items }); })
      .catch(() => { if (!controller.signal.aborted) setError('无法加载片库，请检查服务器连接后重试。'); });
    return () => controller.abort();
  }, [revision, retry]);
  const featured = useMemo(() => catalog ? [...catalog.series, ...catalog.movies].sort((a, b) => (b.DateCreated ?? '').localeCompare(a.DateCreated ?? '')).slice(0, 6) : [], [catalog]);
  const sections = useMemo<HomeSection[]>(() => {
    if (!featured.length) return [];
    const list: HomeSection[] = [{ key: 'featured', label: '精选', items: featured }];
    if (catalog?.resume.length) list.push({ key: 'resume', label: '继续观看', items: catalog.resume, resume: true });
    if (catalog?.movies.length) list.push({ key: 'movies', label: '最新电影', items: catalog.movies, morePage: 'movies' });
    if (catalog?.series.length) list.push({ key: 'series', label: '最新剧集', items: catalog.series, morePage: 'series' });
    return list;
  }, [featured, catalog]);
  const activePage = sections.length ? Math.min(page, sections.length - 1) : 0;
  useEffect(() => {
    if (catalog && sections.length > 0 && page >= sections.length) setPage(sections.length - 1);
  }, [catalog, sections.length, page]);
  useEffect(() => { if (catalog) savePage('home', activePage); }, [catalog, activePage]);
  const activeSection = sections[activePage];
  const current = !activeSection
    ? undefined
    : activeSection.key === 'featured'
      ? featured[hero % Math.max(featured.length, 1)]
      : activeSection.items[Math.min(focus[activeSection.key] ?? 0, activeSection.items.length - 1)];
  const featuredAccent = featured[hero % Math.max(featured.length, 1)] ?? null;
  useEffect(() => {
    if (!featured.length) { setBackdrop(null, 'none', null); return; }
    setBackdrop(current ?? featured[0] ?? null, 'stage', featuredAccent);
  }, [current, featured, featuredAccent, setBackdrop]);
  useEffect(() => {
    if (!prefs.heroRotate || activePage !== 0 || featured.length < 2 || heroPaused || matchMedia('(prefers-reduced-motion: reduce)').matches) return;
    setHeroCycle(cycle => cycle + 1);
    const interval = setInterval(() => { if (!document.hidden) setHero(index => (index + 1) % featured.length); }, 8000);
    return () => clearInterval(interval);
  }, [prefs.heroRotate, activePage, featured.length, hero, heroPaused]);
  useEffect(() => {
    for (const section of sections) {
      const item = section.key === 'featured' ? section.items[0] : section.items[focus[section.key] ?? 0];
      const src = item ? api.imageUrl(item, 'Backdrop', 1920) : '';
      if (src) { const img = new Image(); img.crossOrigin = 'anonymous'; img.src = src; }
    }
  }, [catalog]);
  if (!catalog) return <PageState loading={!error} error={error} onRetry={() => setRetry(n => n + 1)}/>;
  if (!featured.length) return <>
    <div className="es-glow" aria-hidden="true"/>
    <EmptyState
      className="es-page"
      icon="film"
      heading="h1"
      title="片库还空着"
      actions={session?.User.Policy?.IsAdministrator ? <a className="es-primary" href="/admin/" target="_blank" rel="noopener noreferrer">去管理后台添加媒体库<Icon name="external" size={16}/></a> : undefined}
    />
  </>;
  const featuredItem = featured[hero % featured.length];
  const favorite = async () => { try { await api.setFavorite(featuredItem.Id, !featuredItem.UserData?.IsFavorite); changed(); notify(featuredItem.UserData?.IsFavorite ? '已取消收藏' : '已加入收藏'); } catch { notify('收藏更新失败，请重试。'); } };
  return <StageDeck labels={sections.map(section => section.label)} page={activePage} onPage={setPage}>{sections.map(section => {
    if (section.key === 'featured') {
      return <div className="stage-page home-featured" data-stage="true" key="featured" style={{ '--feature-count': featured.length } as CSSProperties}>
        <div className="feature-info stage-scroll" data-stage-info onFocusCapture={() => setHeroPaused(true)} onBlurCapture={event => { if (!event.currentTarget.contains(event.relatedTarget)) setHeroPaused(false); }}>
          <div className="feature-eyebrow"><span className="accent-pill">最新入库</span><span>{featuredItem.Type === 'Series' ? '剧集' : '电影'}</span></div>
          <h1>{featuredItem.Name}</h1><HomeFeaturedMeta item={featuredItem}/>
          {featuredItem.Overview && <p className="feature-overview">{featuredItem.Overview}</p>}
          <div className="feature-actions"><button className="glass-button" onClick={() => navigate({ page: 'detail', id: featuredItem.Id })}><Icon name="info"/>详情</button><button className={`glass-button circle ${featuredItem.UserData?.IsFavorite ? 'is-favorite' : ''}`} aria-label={featuredItem.UserData?.IsFavorite ? '取消收藏' : '收藏'} aria-pressed={!!featuredItem.UserData?.IsFavorite} onClick={favorite}><Icon name="heart" fill={featuredItem.UserData?.IsFavorite ? 'currentColor' : 'none'}/></button></div>
          {featured.length > 1 && <div className="hero-dots" aria-label="精选影片">{featured.map((item, index) => <button key={item.Id} aria-label={`精选：${item.Name}`} aria-pressed={index === hero % featured.length} className={index === hero % featured.length ? 'active' : ''} onClick={() => setHero(index)}/>)}</div>}
        </div>
        {featured.length > 1 && <div className="hero-thumbnails" aria-label="精选影片" onFocusCapture={() => setHeroPaused(true)} onBlurCapture={event => { if (!event.currentTarget.contains(event.relatedTarget)) setHeroPaused(false); }}>{featured.map((item, index) => <button key={item.Id} title={item.Name} aria-label={`精选：${item.Name}`} aria-pressed={index === hero % featured.length} className={index === hero % featured.length ? 'active' : ''} onClick={() => setHero(index)}><MediaImage item={item} kind="Backdrop"/>{index === hero % featured.length && <span key={`${item.Id}-${hero}-${heroCycle}`} className={`hero-progress${prefs.heroRotate ? '' : ' hero-progress-static'}`} style={{ animationPlayState: heroPaused ? 'paused' : undefined }}/>}</button>)}</div>}
      </div>;
    }
    const selectedIndex = Math.min(focus[section.key] ?? 0, section.items.length - 1);
    const selected = section.items[selectedIndex];
    const activate = (item: MediaItem) => section.resume ? play(item) : navigate({ page: 'detail', id: item.SeriesId || item.Id });
    return <div className="stage-page home-strip-page" data-stage="true" key={section.key}>
      <div className="stage-click-target" onClick={() => activate(selected)} aria-hidden="true"/>
      <HomeStripInfo item={selected} resume={!!section.resume}/>
      <StageRail
        title={section.label}
        items={section.items}
        active={selectedIndex}
        resume={!!section.resume}
        onFocus={itemIndex => setFocus(values => ({ ...values, [section.key]: itemIndex }))}
        onActivate={activate}
        action={section.morePage && <button className="text-button" onClick={() => navigate({ page: section.morePage! })}>查看全部<Icon name="chevronRight" size={17}/></button>}
      />
    </div>;
  })}</StageDeck>;
}
