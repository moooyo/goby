import { useEffect, useRef, useState, type CSSProperties } from 'react';
import { api, safeResolveMediaUrl, type ItemKind, type ItemSummary } from '../lib/api.ts';
import { readArtworkAccent } from '../lib/artworkAccent.ts';
import {
  formatDurationMs,
  formatEpisodeCode,
  formatKindLabel,
  formatRemainingMs,
  progressPercent,
} from '../lib/format.ts';
import { Icon } from './Icons';
import { usePosterPreview } from './PosterPreview';

export const chineseKindLabels: Record<ItemKind, string> = {
  movie: '电影', series: '剧集', season: '季', episode: '单集',
  album: '专辑', track: '曲目', other: '其他',
};

interface MediaCardProps {
  item: ItemSummary;
  language?: 'zh-CN';
  variant?: 'poster' | 'landscape';
  showResumeMeta?: boolean;
  surface?: 'catalog' | 'favorites' | 'search' | 'similar';
  catalogLetter?: string;
  onSelect: (item: ItemSummary) => void;
  onQuickPlay?: (item: ItemSummary) => void;
}

export function MediaCard({
  item,
  language = 'zh-CN',
  variant = 'poster',
  showResumeMeta = false,
  surface = 'catalog',
  catalogLetter,
  onSelect,
  onQuickPlay,
}: MediaCardProps) {
  const [failedSrc, setFailedSrc] = useState('');
  const [accent, setAccent] = useState<{ src: string; color: string }>();
  const [favoriteUpdate, setFavoriteUpdate] = useState<{ source: ItemSummary; favorite: boolean }>();
  const preview = usePosterPreview();
  const anchor = useRef<HTMLElement>(null);
  const trigger = useRef<HTMLButtonElement>(null);
  const favorite = favoriteUpdate?.source === item ? favoriteUpdate.favorite : item.user_state?.favorite;
  const canPlay = Boolean(onQuickPlay && (item.kind === 'movie' || item.kind === 'episode' || item.kind === 'track'));

  useEffect(() => {
    const element = anchor.current;
    return () => { if (element) preview?.dismiss(element); };
  }, [preview, item.id]);

  const signedUrl =
    variant === 'landscape'
      ? item.backdrop_url || item.poster_url
      : item.poster_url || item.backdrop_url;
  const rawImageSrc = safeResolveMediaUrl(api, signedUrl) ?? '';
  const imageSrc = rawImageSrc && failedSrc !== rawImageSrc ? rawImageSrc : '';
  const cardAccent = imageSrc && accent?.src === imageSrc ? accent.color : undefined;

  function schedulePreview(input: 'pointer' | 'keyboard') {
    if (!preview || !anchor.current || !trigger.current || variant !== 'poster') return;
    preview.schedule({
      anchor: anchor.current,
      trigger: trigger.current,
      item: favorite === item.user_state.favorite ? item : { ...item, user_state: { ...item.user_state, favorite: Boolean(favorite) } },
      kindLabel: chineseKindLabels[item.kind],
      accent: cardAccent,
      openDetails: () => onSelect(item),
      play: canPlay && onQuickPlay ? () => onQuickPlay(item) : undefined,
      onFavorite: (next) => setFavoriteUpdate({ source: item, favorite: next }),
    }, input);
  }

  const chinese = language === 'zh-CN';
  const kindLabel = chinese ? chineseKindLabels[item.kind] : formatKindLabel(item.kind);
  const pct = !item.user_state?.watched ? progressPercent(item) : 0;
  const episodeCode = item.kind === 'episode' ? formatEpisodeCode(item.group_num, item.item_num) : '';
  const remaining = showResumeMeta ? formatRemainingMs(item.user_state?.position_ms, item.duration_ms) : '';
  const year = item.release_year ? String(item.release_year) : '';
  const subtitleParts = showResumeMeta
    ? [episodeCode, remaining || formatDurationMs(item.duration_ms)].filter(Boolean)
    : episodeCode
      ? [episodeCode, year].filter(Boolean)
      : surface === 'favorites' || surface === 'search'
        ? [kindLabel, year].filter(Boolean)
        : [year, ...(item.tags?.slice(0, 1) ?? [])].filter(Boolean);

  return (
    <article ref={anchor} className={`media-card media-card--${variant}`} data-catalog-letter={catalogLetter}
      style={cardAccent ? { '--card-accent': cardAccent } as CSSProperties : undefined}
      onPointerEnter={(event) => { if (event.pointerType === 'mouse' || event.pointerType === 'pen') schedulePreview('pointer'); }}
      onPointerLeave={(event) => preview?.leave(event.currentTarget)}
      onBlur={(event) => { if (!event.currentTarget.contains(event.relatedTarget)) preview?.leave(event.currentTarget, true); }}>
      <button
        ref={trigger}
        type="button"
        className="media-card__hit"
        onFocus={(event) => { if (event.currentTarget.matches(':focus-visible')) schedulePreview('keyboard'); }}
        onClick={() => onSelect(item)}
        aria-label={item.title}
      >
        <div className="media-card__art">
          {imageSrc ? (
            <img
              src={imageSrc}
              alt=""
              loading="lazy"
              decoding="async"
              onLoad={(event) => {
                if (variant !== 'poster' && pct === 0) return;
                const color = readArtworkAccent(event.currentTarget);
                if (color) setAccent({ src: imageSrc, color });
              }}
              onError={() => setFailedSrc(rawImageSrc)}
            />
          ) : (
            <div className="media-card__placeholder" aria-hidden="true">
              <span className="media-card__fallback-title">{item.title}</span>
            </div>
          )}

          {item.user_state?.watched && (
            <span className="media-card__watched" title={chinese ? '已看完' : 'Watched'}>
              <Icon name="check" size={14} />
            </span>
          )}

          {pct > 0 && (
            <div className="media-card__progress" aria-label={chinese ? `已观看 ${Math.round(pct)}%` : `${Math.round(pct)}% watched`}>
              <span style={{ width: `${pct}%` }} />
            </div>
          )}
        </div>

        <div className="media-card__meta">
          <strong className="media-card__title" title={item.title}>
            {item.title}
          </strong>
          {subtitleParts.length > 0 && (
            <span className="media-card__sub">{subtitleParts.join(' · ')}</span>
          )}
        </div>
      </button>

      {variant === 'landscape' && canPlay && onQuickPlay && (
        <button
          type="button"
          className="media-card__play"
          aria-label={chinese ? `播放 ${item.title}` : `Play ${item.title}`}
          onClick={(e) => {
            e.stopPropagation();
            onQuickPlay(item);
          }}
        >
          <Icon name="play" size={16} />
        </button>
      )}
    </article>
  );
}
