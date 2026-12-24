import { useState } from 'react';
import { useQuery } from '@goby/shared/queryCache';
import { Icon } from '../components/Icons';
import { MediaCard } from '../components/MediaCard';
import { api, safeResolveMediaUrl, type GenreCard, type ItemSummary } from '../lib/api.ts';
import { GENRE_OFFSET_LIMIT, GENRE_PAGE_SIZE } from '../lib/routeQuery.ts';
import './search-genres.css';

const labels: Partial<Record<string, string>> = {
  action: '动作',
  adventure: '冒险',
  animation: '动画',
  comedy: '喜剧',
  crime: '犯罪',
  documentary: '纪录片',
  drama: '剧情',
  family: '家庭',
  fantasy: '奇幻',
  history: '历史',
  horror: '恐怖',
  music: '音乐',
  mystery: '悬疑',
  romance: '爱情',
  'science fiction': '科幻',
  'sci-fi': '科幻',
  thriller: '惊悚',
  war: '战争',
  western: '西部',
};

export function genreLabel(name: string) {
  const key = name.toLowerCase();
  return Object.hasOwn(labels, key) ? labels[key] ?? name : name;
}

const genreQueryOptions = { staleTimeMs: 120_000 };

function GenreTile({ genre, onOpen }: { genre: GenreCard; onOpen: () => void }) {
  const [failedArtwork, setFailedArtwork] = useState<string>();
  const signedArtwork = genre.backdrop_url || genre.poster_url;
  const artworkSrc = safeResolveMediaUrl(api, signedArtwork);
  const title = genreLabel(genre.name);
  return (
    <button className="search-genre-tile" type="button" onClick={onOpen}>
      {signedArtwork && artworkSrc && signedArtwork !== failedArtwork ? (
        <img
          src={artworkSrc}
          alt=""
          decoding="async"
          loading="lazy"
          onError={() => setFailedArtwork(signedArtwork)}
        />
      ) : (
        <Icon name="film" size={26} />
      )}
      <span className="search-genre-tile__label">
        <strong>{title}</strong>
        <small>{genre.count.toLocaleString('zh-CN')} 部</small>
      </span>
    </button>
  );
}

export function SearchGenreCards({
  onChoose,
  headingId = 'search-genres-heading',
}: {
  onChoose: (name: string) => void;
  headingId?: string;
}) {
  const query = useQuery(
    'search-genres',
    (signal) => api.v1('listGenreCards', { options: { signal } }),
    genreQueryOptions,
  );
  const genres = Array.isArray(query.data?.genres) ? query.data.genres : [];
  if (!query.isLoading && !query.error && !genres.length) return null;
  return (
    <section className="search-genres" aria-labelledby={headingId}>
      <h2 id={headingId}>按类型浏览</h2>
      {genres.length ? (
        <div className="search-genres__tiles">
          {genres.map((genre) => (
            <GenreTile key={genre.name} genre={genre} onOpen={() => onChoose(genre.name)} />
          ))}
        </div>
      ) : query.error ? (
        <div className="search-genres__status" role="status">
          <span>暂时无法载入类型。</span>
          <button type="button" className="catalog-clear" onClick={() => void query.refetch()}>
            重试
          </button>
        </div>
      ) : (
        <div className="search-genres__tiles" aria-busy="true" aria-label="正在载入类型">
          {Array.from({ length: 4 }, (_, index) => (
            <span className="skeleton-block" key={index} />
          ))}
        </div>
      )}
    </section>
  );
}

export function SearchGenreResults({
  genre,
  page,
  onPageChange,
  onClear,
  onOpenItem,
  onPlayItem,
}: {
  genre: string;
  page: number;
  onPageChange: (page: number) => void;
  onClear: () => void;
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (item: ItemSummary, restart?: boolean) => void;
}) {
  const offset = (page - 1) * GENRE_PAGE_SIZE;
  const query = useQuery(
    ['search-genres', genre, page],
    (signal) =>
      api.v1('browseGenre', {
        query: { genre, offset, limit: GENRE_PAGE_SIZE },
        options: { signal },
      }),
    genreQueryOptions,
  );
  const data = query.data;
  const hasNext = Boolean(
    data && offset + data.items.length < data.total && offset + GENRE_PAGE_SIZE <= GENRE_OFFSET_LIMIT,
  );
  return (
    <section className="search-genre-results" aria-labelledby="genre-results-heading">
      <header className="search-genre-results__header">
        <div>
          <h1 id="genre-results-heading">{genreLabel(genre)}</h1>
          {data && <p aria-live="polite">共 {data.total.toLocaleString('zh-CN')} 部</p>}
        </div>
        <button type="button" className="catalog-tool" onClick={onClear}>
          <Icon name="back" size={16} />
          返回搜索
        </button>
      </header>
      {query.error ? (
        <div className="catalog-error" role="alert">
          <p>暂时无法载入这个类型。</p>
          <button type="button" onClick={() => void query.refetch()}>
            重新加载
          </button>
        </div>
      ) : query.isLoading ? (
        <div className="catalog-skeleton-grid" aria-busy="true" aria-label="正在载入作品">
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
      {data && (page > 1 || hasNext) && (
        <nav className="search-genre-results__pages" aria-label="类型结果分页">
          <button
            type="button"
            className="catalog-tool"
            disabled={page === 1}
            onClick={() => onPageChange(page - 1)}
          >
            上一页
          </button>
          <span>第 {page} 页</span>
          <button
            type="button"
            className="catalog-tool"
            disabled={!hasNext}
            onClick={() => onPageChange(page + 1)}
          >
            下一页
          </button>
        </nav>
      )}
    </section>
  );
}
