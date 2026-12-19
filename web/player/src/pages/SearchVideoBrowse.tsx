import { useState } from 'react';
import { useQuery } from '@goby/shared/queryCache';
import { Icon } from '../components/Icons';
import { MediaCard } from '../components/MediaCard';
import { api, type ItemSummary, type VideoRange } from '../lib/api.ts';
import {
  GENRE_OFFSET_LIMIT,
  GENRE_PAGE_SIZE,
  parseBrowseYear,
  type VideoBrowseState,
} from '../lib/routeQuery.ts';
import './search-video-browse.css';

const qualityOptions: readonly {
  key: string;
  height?: number;
  videoRange?: VideoRange;
  label: string;
}[] = [
  { key: '', label: '全部' },
  { key: '2160', height: 2160, label: '4K' },
  { key: 'hdr', videoRange: 'hdr', label: 'HDR' },
  { key: 'hlg', videoRange: 'hlg', label: 'HLG' },
  { key: 'dv', videoRange: 'dv', label: '杜比视界' },
];

export function VideoBrowseFilters({
  state,
  onChange,
  browsing = false,
}: {
  state: VideoBrowseState;
  onChange: (patch: Partial<VideoBrowseState>) => void;
  browsing?: boolean;
}) {
  const [year, setYear] = useState(state.year?.toString() ?? '');
  const validYear = parseBrowseYear(year);
  return (
    <div className="video-browse-filters" role="group" aria-label="影片筛选">
      <form
        className="video-browse-year"
        onSubmit={(event) => {
          event.preventDefault();
          if (validYear || !year) onChange({ year: validYear });
        }}
      >
        <label>
          上映年份
          <input
            type="text"
            inputMode="numeric"
            pattern="[0-9]{4}"
            maxLength={4}
            placeholder="例如 2024"
            value={year}
            onChange={(event) => setYear(event.currentTarget.value.replace(/\D/g, ''))}
          />
        </label>
        <button type="submit" className="catalog-tool" disabled={!!year && !validYear}>
          应用
        </button>
      </form>
      <label className="video-browse-quality">
        画质
        <select
          value={state.videoRange ?? (state.minHeight ? String(state.minHeight) : '')}
          onChange={(event) => {
            const selected = qualityOptions.find((o) => o.key === event.currentTarget.value);
            if (!selected) return;
            if (selected.key || browsing) {
              onChange({ minHeight: selected.height, videoRange: selected.videoRange });
            }
          }}
        >
          {qualityOptions.map(({ key, label }) => (
            <option key={label} value={key}>
              {label}
            </option>
          ))}
        </select>
      </label>
    </div>
  );
}

export function SearchVideoBrowse({
  state,
  onChange,
  onClear,
  onOpenItem,
  onPlayItem,
}: {
  state: VideoBrowseState;
  onChange: (state: VideoBrowseState) => void;
  onClear: () => void;
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (item: ItemSummary, restart?: boolean) => void;
}) {
  const offset = (state.page - 1) * GENRE_PAGE_SIZE;
  const query = useQuery(
    [
      'video-browse',
      state.kind,
      state.libraryId,
      state.genre,
      state.personId,
      state.year,
      state.minHeight,
      state.videoRange,
      state.startsWith,
      state.sortBy,
      state.desc,
      state.page,
    ],
    (signal) =>
      api.v1('browseCatalog', {
        query: {
          kind: state.kind,
          library_id: state.libraryId,
          genre: state.genre,
          person_id: state.personId,
          year: state.year,
          min_height: state.minHeight,
          video_range: state.videoRange,
          starts_with: state.startsWith,
          sort_by: state.sortBy,
          desc: state.desc,
          offset,
          limit: GENRE_PAGE_SIZE,
        },
        options: { signal },
      }),
    { staleTimeMs: 30_000 },
  );
  const data = query.data;
  const hasNext = Boolean(
    data && offset + data.items.length < data.total && offset + GENRE_PAGE_SIZE <= GENRE_OFFSET_LIMIT,
  );
  const title =
    state.kind === 'movie' ? '电影' : state.kind === 'series' ? '剧集' : '全部电影和剧集';
  return (
    <section className="search-video-browse" aria-labelledby="video-browse-heading">
      <header className="search-genre-results__header">
        <div>
          <h1 id="video-browse-heading">{title}</h1>
          {data && <p aria-live="polite">共 {data.total.toLocaleString('zh-CN')} 部</p>}
        </div>
        <button type="button" className="catalog-tool" onClick={onClear}>
          <Icon name="back" size={16} />
          返回搜索
        </button>
      </header>
      {query.error ? (
        <div className="catalog-error" role="alert">
          <p>暂时无法载入影片。</p>
          <button type="button" onClick={() => void query.refetch()}>
            重新加载
          </button>
        </div>
      ) : query.isLoading ? (
        <div className="catalog-skeleton-grid" aria-busy="true" aria-label="正在载入影片">
          {Array.from({ length: 12 }, (_, index) => (
            <div className="catalog-skeleton" key={index}>
              <div className="skeleton-art--poster" />
              <span />
              <span />
            </div>
          ))}
        </div>
      ) : data?.items.length ? (
        <div className="media-grid catalog-handoff__posters">
          {data.items.map((item) => (
            <MediaCard
              key={item.id}
              item={item}
              language="zh-CN"
              surface="search"
              onSelect={onOpenItem}
              onQuickPlay={onPlayItem}
            />
          ))}
        </div>
      ) : null}
      {data && (state.page > 1 || hasNext) && (
        <nav className="search-genre-results__pages" aria-label="影片分页">
          <button
            type="button"
            className="catalog-tool"
            disabled={state.page === 1}
            onClick={() => onChange({ ...state, page: state.page - 1 })}
          >
            上一页
          </button>
          <span>第 {state.page} 页</span>
          <button
            type="button"
            className="catalog-tool"
            disabled={!hasNext}
            onClick={() => onChange({ ...state, page: state.page + 1 })}
          >
            下一页
          </button>
        </nav>
      )}
    </section>
  );
}
