import { useState } from 'react';
import { useQuery } from '@goby/shared/queryCache';
import { Icon } from '../components/Icons';
import { MediaCard } from '../components/MediaCard';
import { api, type ItemSummary } from '../lib/api.ts';
import { GENRE_OFFSET_LIMIT, GENRE_PAGE_SIZE, parseBrowseYear, type VideoBrowseState } from '../lib/routeQuery.ts';
import './search-video-browse.css';

const kinds = [{ kind: undefined, label: '全部' }, { kind: 'movie', label: '电影' }, { kind: 'series', label: '剧集' }] as const;
const heights = [{ height: undefined, label: '不限画质' }, { height: 720, label: '720p 及以上' }, { height: 1080, label: '1080p 及以上' }, { height: 2160, label: '4K (2160p) 及以上' }] as const;

export function VideoBrowseFilters({ state, onChange, browsing = false }: { state: VideoBrowseState; onChange: (patch: Partial<VideoBrowseState>) => void; browsing?: boolean }) {
  const [year, setYear] = useState(state.year?.toString() ?? '');
  const validYear = parseBrowseYear(year);
  return (
    <div className="video-browse-filters" role="group" aria-label="影片筛选">
      <form className="video-browse-year" onSubmit={(event) => {
        event.preventDefault();
        if (validYear || !year) onChange({ year: validYear });
      }}>
        <label>上映年份<input type="text" inputMode="numeric" pattern="[0-9]{4}" maxLength={4} placeholder="例如 2024" value={year}
          onChange={(event) => setYear(event.currentTarget.value.replace(/\D/g, ''))} /></label>
        <button type="submit" className="catalog-handoff__tool" disabled={!!year && !validYear}>按年份浏览</button>
      </form>
      <label className="video-browse-quality">画质<select value={state.minHeight ?? ''} onChange={(event) => {
        const value = event.currentTarget.value;
        if (value || browsing) onChange({ minHeight: value ? Number(value) : undefined });
      }}>{heights.map(({ height, label }) => <option key={label} value={height ?? ''}>{label}</option>)}</select></label>
      {!browsing && <button type="button" className="catalog-handoff__tool" onClick={() => onChange({})}>跨片库浏览</button>}
    </div>
  );
}

export function SearchVideoBrowse({ state, onChange, onClear, onOpenItem, onPlayItem }: {
  state: VideoBrowseState;
  onChange: (state: VideoBrowseState) => void;
  onClear: () => void;
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (item: ItemSummary, restart?: boolean) => void;
}) {
  const offset = (state.page - 1) * GENRE_PAGE_SIZE;
  const query = useQuery(['video-browse', state.kind, state.libraryId, state.genre, state.personId, state.year, state.minHeight, state.startsWith, state.sortBy, state.desc, state.page], (signal) => api.v1('browseCatalog', {
    query: { kind: state.kind, library_id: state.libraryId, genre: state.genre, person_id: state.personId, year: state.year, min_height: state.minHeight,
      starts_with: state.startsWith, sort_by: state.sortBy, desc: state.desc, offset, limit: GENRE_PAGE_SIZE }, options: { signal },
  }), { staleTimeMs: 30_000 });
  const data = query.data;
  const hasNext = Boolean(data && offset + data.items.length < data.total && offset + GENRE_PAGE_SIZE <= GENRE_OFFSET_LIMIT);
  const change = (patch: Partial<VideoBrowseState>) => onChange({ ...state, page: 1, ...patch });
  const title = state.kind === 'movie' ? '电影' : state.kind === 'series' ? '剧集' : '全部电影和剧集';
  return (
    <section className="search-video-browse" aria-labelledby="video-browse-heading">
      <header className="search-genre-results__header">
        <div><h1 id="video-browse-heading">{title}</h1>{data && <p aria-live="polite">共 {data.total.toLocaleString('zh-CN')} 部作品</p>}</div>
        <button type="button" className="catalog-handoff__tool" onClick={onClear}><Icon name="back" size={16} />返回搜索</button>
      </header>
      <div className="catalog-handoff__segments video-browse-kinds" role="group" aria-label="作品类型">
        {kinds.map(({ kind, label }) => <button key={label} type="button" aria-pressed={kind === state.kind} onClick={() => change({ kind })}>{label}</button>)}
      </div>
      <VideoBrowseFilters state={state} onChange={change} browsing />
      <div className="video-browse-options">
        <label>排序<select value={state.sortBy ?? 'sort_title'} onChange={(event) => change({ sortBy: event.currentTarget.value as VideoBrowseState['sortBy'], startsWith: undefined })}>
          <option value="sort_title">名称</option><option value="added_at">最近入库</option><option value="premiere_date">上映日期</option><option value="community_rating">评分</option>
        </select></label>
        <button type="button" className="catalog-handoff__tool" aria-label={state.desc ? '降序' : '升序'} onClick={() => change({ desc: !state.desc })}><Icon name={state.desc ? 'arrowDown' : 'arrowUp'} size={15} />{state.desc ? '降序' : '升序'}</button>
        {state.genre && <button type="button" className="catalog-handoff__tool" aria-label={`清除类型 ${state.genre}`} onClick={() => change({ genre: undefined })}>{state.genre}<Icon name="close" size={15} /></button>}
        {!!state.personId && <button type="button" className="catalog-handoff__tool" aria-label="清除演职员筛选" onClick={() => change({ personId: undefined, personName: undefined })}>{state.personName || '演职员'}<Icon name="close" size={15} /></button>}
        {!!(state.year || state.minHeight || state.startsWith) && <button type="button" className="catalog-handoff__text-button" onClick={() => change({ year: undefined, minHeight: undefined, startsWith: undefined })}>清除筛选</button>}
      </div>
      {(data?.total || state.startsWith) && (!state.sortBy || state.sortBy === 'sort_title') ? (
        <nav className="video-browse-prefix" aria-label="按排序名称的首字符筛选" title="按排序名称筛选，不转换拼音">
          {'#ABCDEFGHIJKLMNOPQRSTUVWXYZ'.split('').map((letter) => <button type="button" key={letter} aria-pressed={state.startsWith === letter}
            aria-label={letter === '#' ? '数字与符号开头' : `${letter} 开头`} onClick={() => change({ startsWith: state.startsWith === letter ? undefined : letter })}>{letter}</button>)}
        </nav>
      ) : null}
      {state.minHeight && state.kind !== 'movie' && <p className="video-browse-quality-note">剧集按有符合画质的可见单集筛选。</p>}
      {query.error ? <div className="catalog-handoff__error" role="alert"><span>暂时无法载入作品。</span><button type="button" className="catalog-handoff__text-button" onClick={() => void query.refetch()}>重试</button></div>
        : query.isLoading ? <div className="media-grid catalog-handoff__posters" aria-busy="true" aria-label="正在载入作品">{Array.from({ length: 8 }, (_, index) => <div key={index} className="skeleton-block skeleton-art--poster" />)}</div>
        : data?.items.length ? <div className="media-grid catalog-handoff__posters">{data.items.map((item) => <MediaCard key={item.id} item={item} language="zh-CN" surface="search" onSelect={onOpenItem} onQuickPlay={onPlayItem} />)}</div>
        : <div className="catalog-handoff__empty"><p>{data?.total ? '这一页没有作品。' : '没有符合条件的作品。'}</p></div>}
      {data && (state.page > 1 || hasNext) && (
        <nav className="search-genre-results__pages" aria-label="作品分页">
          <button type="button" className="catalog-handoff__tool" disabled={state.page === 1} onClick={() => onChange({ ...state, page: state.page - 1 })}>上一页</button>
          <span>第 {state.page} 页</span>
          <button type="button" className="catalog-handoff__tool" disabled={!hasNext} onClick={() => onChange({ ...state, page: state.page + 1 })}>下一页</button>
        </nav>
      )}
    </section>
  );
}
