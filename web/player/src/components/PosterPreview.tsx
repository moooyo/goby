import {
  createContext, useCallback, useContext, useEffect, useId, useLayoutEffect, useMemo, useRef, useState,
  type CSSProperties, type KeyboardEvent, type ReactNode,
} from 'react';
import { createPortal } from 'react-dom';
import { useQueryCache } from '@goby/shared/queryCache';
import { api, safeResolveMediaUrl, type ItemDetail, type ItemSummary } from '../lib/api.ts';
import { formatDurationMs, formatEpisodeCode, progressPercent } from '../lib/format.ts';
import { Icon } from './Icons';
import { StageMediaPreview } from './StageMediaPreview';
import './poster-preview.css';

const OPEN_DELAY_MS = 620;
const LEAVE_DELAY_MS = 120;
const CLOSE_ANIMATION_MS = 300;
const POINTER_QUERY = '(hover: hover) and (pointer: fine)';

type Input = 'pointer' | 'keyboard';

interface Target {
  anchor: HTMLElement;
  trigger: HTMLButtonElement;
  item: ItemSummary;
  kindLabel: string;
  accent?: string;
  openDetails: () => void;
  play?: () => void;
  onFavorite: (favorite: boolean) => void;
}

interface PreviewGeometry {
  box: CSSProperties;
  clip: string;
  imageHeight: number;
  ghost: CSSProperties;
}

interface Preview {
  target: Target;
  input: Input;
  geometry: PreviewGeometry;
  detail?: ItemDetail;
}

interface PreviewContext {
  schedule: (target: Target, input: Input) => void;
  leave: (anchor: HTMLElement, focusLeft?: boolean) => void;
  dismiss: (anchor: HTMLElement) => void;
}

const Context = createContext<PreviewContext | null>(null);

export function usePosterPreview() {
  return useContext(Context);
}

function clamp(value: number, min: number, max: number) {
  return Math.max(min, Math.min(max, value));
}

function positionFor(anchor: HTMLElement, accent?: string): PreviewGeometry {
  const rect = anchor.getBoundingClientRect();
  const poster = anchor.querySelector('.media-card__art')?.getBoundingClientRect() ?? rect;
  const viewportWidth = document.documentElement.clientWidth;
  const viewportHeight = window.innerHeight;
  const rail = anchor.closest('.catalog-handoff')?.querySelector('.pinyin-rail, .az-rail');
  const rightMargin = rail && getComputedStyle(rail).position === 'fixed' ? 60 : 12;
  const width = Math.min(clamp(Math.round(rect.width * 1.85), 340, 430), viewportWidth - 12 - rightMargin);
  const imageHeight = Math.min(Math.round(width * 9 / 16), Math.max(100, viewportHeight - 225));
  const height = Math.min(imageHeight + 188, viewportHeight - 24);
  const minTop = viewportHeight >= height + 76 ? 64 : 12;
  const left = Math.round(clamp(poster.left + (poster.width - width) / 2, 12, viewportWidth - width - rightMargin));
  const top = Math.round(clamp(poster.top + (poster.height - height) / 2, minTop, viewportHeight - height - 12));
  const clip = [poster.top - top, left + width - poster.right, top + height - poster.bottom, poster.left - left];
  return {
    box: {
      left,
      top,
      width,
      height,
      ...(accent ? { '--accent': accent } : {}),
    } as CSSProperties,
    clip: `inset(${clip.map((value) => `${Math.max(0, Math.round(value))}px`).join(' ')} round 14px)`,
    imageHeight,
    ghost: {
      left: Math.round(poster.left - left),
      top: Math.round(poster.top - top),
      width: Math.round(poster.width),
      height: Math.round(poster.height),
    },
  };
}

export function PosterPreviewProvider({ children }: { children: ReactNode }) {
  const [preview, setPreview] = useState<Preview | null>(null);
  const [isVisible, setIsVisible] = useState(false);
  const current = useRef<Preview | null>(null);
  const pending = useRef<{ target: Target; input: Input } | null>(null);
  const openTimer = useRef<number | undefined>(undefined);
  const closeTimer = useRef<number | undefined>(undefined);
  const unmountTimer = useRef<number | undefined>(undefined);
  const raf1 = useRef<number | undefined>(undefined);
  const raf2 = useRef<number | undefined>(undefined);
  const detailRequest = useRef<AbortController | null>(null);
  const suppressed = useRef<HTMLElement | null>(null);
  const dialog = useRef<HTMLDivElement>(null);

  const cancelFrames = useCallback(() => {
    if (raf1.current !== undefined) window.cancelAnimationFrame(raf1.current);
    if (raf2.current !== undefined) window.cancelAnimationFrame(raf2.current);
    raf1.current = undefined;
    raf2.current = undefined;
  }, []);

  const clearTimers = useCallback(() => {
    window.clearTimeout(openTimer.current);
    window.clearTimeout(closeTimer.current);
    window.clearTimeout(unmountTimer.current);
    cancelFrames();
    pending.current = null;
    detailRequest.current?.abort();
    detailRequest.current = null;
  }, [cancelFrames]);

  const close = useCallback((restoreFocus = false, immediate = false) => {
    const target = current.current?.target;
    const hadDialogFocus = dialog.current?.contains(document.activeElement);
    window.clearTimeout(openTimer.current);
    window.clearTimeout(closeTimer.current);
    cancelFrames();
    pending.current = null;
    detailRequest.current?.abort();
    detailRequest.current = null;

    if (immediate || !current.current) {
      window.clearTimeout(unmountTimer.current);
      current.current = null;
      setIsVisible(false);
      setPreview(null);
    } else {
      setIsVisible(false);
      window.clearTimeout(unmountTimer.current);
      unmountTimer.current = window.setTimeout(() => {
        unmountTimer.current = undefined;
        current.current = null;
        setPreview(null);
      }, CLOSE_ANIMATION_MS);
    }

    if (restoreFocus && hadDialogFocus && target?.trigger.isConnected) {
      suppressed.current = target.anchor;
      target.trigger.focus({ preventScroll: true });
    }
  }, [cancelFrames]);

  const dismiss = useCallback((anchor: HTMLElement) => {
    if (current.current?.target.anchor === anchor || pending.current?.target.anchor === anchor) close(false, true);
    if (suppressed.current === anchor) suppressed.current = null;
  }, [close]);

  const schedule = useCallback((target: Target, input: Input) => {
    if (window.innerWidth < 720 || window.innerHeight < 320 || document.hidden) return;
    if (input === 'pointer' && !window.matchMedia(POINTER_QUERY).matches) return;
    if (input === 'keyboard' && suppressed.current === target.anchor) return;
    if (current.current?.target.anchor === target.anchor) {
      window.clearTimeout(closeTimer.current);
      window.clearTimeout(unmountTimer.current);
      setIsVisible(true);
      return;
    }
    close(false, true);
    const dwell = { target, input };
    pending.current = dwell;
    openTimer.current = window.setTimeout(() => {
      if (pending.current !== dwell || !target.anchor.isConnected || document.hidden) return;
      if (input === 'keyboard' && document.activeElement !== target.trigger) return;
      pending.current = null;
      const next: Preview = { target, input, geometry: positionFor(target.anchor, target.accent) };
      current.current = next;
      setIsVisible(false);
      setPreview(next);
      cancelFrames();
      raf1.current = window.requestAnimationFrame(() => {
        raf1.current = undefined;
        raf2.current = window.requestAnimationFrame(() => {
          raf2.current = undefined;
          if (current.current?.target === target) setIsVisible(true);
        });
      });
      const request = new AbortController();
      detailRequest.current = request;
      void api.getItem(target.item.id, request.signal).then((detail) => {
        if (request.signal.aborted || current.current?.target !== target || detail.id !== target.item.id) return;
        current.current = { ...current.current, detail };
        setPreview(current.current);
      }).catch(() => {
        // The signed summary artwork and actions remain available without enrichment.
      });
    }, OPEN_DELAY_MS);
  }, [cancelFrames, close]);

  const leave = useCallback((anchor: HTMLElement, focusLeft = false) => {
    if (focusLeft && suppressed.current === anchor) suppressed.current = null;
    if (pending.current?.target.anchor === anchor && (focusLeft || pending.current.input === 'pointer')) {
      window.clearTimeout(openTimer.current);
      pending.current = null;
    }
    if (current.current?.target.anchor !== anchor) return;
    window.clearTimeout(closeTimer.current);
    closeTimer.current = window.setTimeout(() => {
      if (dialog.current?.contains(document.activeElement) || dialog.current?.matches(':hover')) return;
      if (anchor.contains(document.activeElement) && current.current?.input === 'keyboard') return;
      close();
    }, LEAVE_DELAY_MS);
  }, [close]);

  useLayoutEffect(() => {
    if (preview?.input !== 'keyboard' || document.activeElement !== preview.target.trigger) return;
    const panel = dialog.current;
    panel?.querySelector<HTMLButtonElement>('button:not([tabindex="-1"])')?.focus({ preventScroll: true });
  }, [preview?.target, preview?.input]);

  useEffect(() => {
    const reset = () => close(true, true);
    const visibility = () => { if (document.hidden) reset(); };
    const outside = (event: Event) => {
      const target = event.target;
      const anchor = (current.current ?? pending.current)?.target.anchor;
      if (anchor && target instanceof Node && !anchor.contains(target) && !dialog.current?.contains(target)) close();
    };
    const scroll = (event: Event) => {
      if ((current.current || pending.current) && !(event.target instanceof Node && dialog.current?.contains(event.target))) reset();
    };
    const escape = (event: globalThis.KeyboardEvent) => {
      if (event.key !== 'Escape' || (!current.current && !pending.current)) return;
      event.preventDefault();
      event.stopPropagation();
      const anchor = (current.current ?? pending.current)?.target.anchor;
      if (anchor?.contains(document.activeElement)) suppressed.current = anchor;
      close(true, true);
    };
    window.addEventListener('blur', reset);
    window.addEventListener('resize', reset);
    window.addEventListener('scroll', scroll, true);
    window.addEventListener('popstate', reset);
    window.addEventListener('hashchange', reset);
    window.addEventListener('goby:session', reset);
    document.addEventListener('visibilitychange', visibility);
    document.addEventListener('pointerdown', outside, true);
    document.addEventListener('focusin', outside);
    document.addEventListener('keydown', escape, true);
    return () => {
      clearTimers();
      window.removeEventListener('blur', reset);
      window.removeEventListener('resize', reset);
      window.removeEventListener('scroll', scroll, true);
      window.removeEventListener('popstate', reset);
      window.removeEventListener('hashchange', reset);
      window.removeEventListener('goby:session', reset);
      document.removeEventListener('visibilitychange', visibility);
      document.removeEventListener('pointerdown', outside, true);
      document.removeEventListener('focusin', outside);
      document.removeEventListener('keydown', escape, true);
    };
  }, [clearTimers, close]);

  const context = useMemo(() => ({ schedule, leave, dismiss }), [schedule, leave, dismiss]);
  const labelId = useId();
  const onTab = (event: KeyboardEvent<HTMLDivElement>) => {
    if (event.key !== 'Tab') return;
    const controls = Array.from(event.currentTarget.querySelectorAll('button:not(:disabled):not([tabindex="-1"])'));
    const focused = document.activeElement;
    if (focused === controls[event.shiftKey ? 0 : controls.length - 1]) {
      // Continue the browser's normal tab order from the original position, not the portal at the end of the document.
      close(true, true);
    }
  };
  return (
    <Context.Provider value={context}>
      {children}
      {preview && createPortal(
        <div
          ref={dialog}
          className={`poster-preview${isVisible ? ' is-visible' : ''}`}
          style={preview.geometry.box}
          onPointerEnter={() => {
            window.clearTimeout(closeTimer.current);
            window.clearTimeout(unmountTimer.current);
          }}
          onPointerLeave={() => leave(preview.target.anchor)}
          onKeyDown={onTab}
        >
          <PreviewCard key={preview.target.item.id} preview={preview} isVisible={isVisible} labelId={labelId} close={() => close(false, true)} />
        </div>,
        document.body,
      )}
    </Context.Provider>
  );
}

function PreviewCard({ preview, isVisible, labelId, close }: { preview: Preview; isVisible: boolean; labelId: string; close: () => void }) {
  const { target, detail, geometry } = preview;
  const item = detail ?? target.item;
  const supportsStagePreview = item.kind === 'movie' || item.kind === 'series' || item.kind === 'episode' || item.kind === 'other';
  const cache = useQueryCache();
  const [favoriteOverride, setFavorite] = useState<boolean>();
  const [busy, setBusy] = useState(false);
  const [notice, setNotice] = useState('');
  const [failed, setFailed] = useState<string[]>([]);
  const backdrops = [detail?.artwork_urls?.backdrop, item.backdrop_url, target.item.backdrop_url];
  const posters = [detail?.artwork_urls?.poster, item.poster_url, target.item.poster_url];
  const usable = (urls: Array<string | undefined>) => urls.find((url): url is string => !!url && !failed.includes(url));
  const backdrop = usable(backdrops);
  const poster = usable(posters);
  const cover = backdrop || poster;
  const progress = progressPercent(item);
  const canResume = progress > 0 && progress < 100;
  const playLabel = canResume ? '继续播放' : '播放';
  const favorite = favoriteOverride ?? Boolean(item.user_state.favorite);
  const year = item.release_year;
  const duration = item.duration_ms ? formatDurationMs(item.duration_ms) : '';
  const remaining = canResume && item.duration_ms ? formatDurationMs(item.duration_ms * (1 - progress / 100)) : '';
  const episode = item.kind === 'episode' ? formatEpisodeCode(item.group_num, item.item_num) : '';
  const meta = [year, episode || target.kindLabel, detail?.genres?.slice(0, 2).join(' / '), duration].filter(Boolean).join(' · ');
  const versions = detail?.versions ?? [];
  const version = versions.find((candidate) => candidate.is_default) ?? versions[0];
  const video = version?.assets?.flatMap((asset) => asset.streams ?? []).find((stream) => stream.kind === 'video');
  const resolution = video?.height ? (video.height >= 2160 ? '4K' : `${video.height}p`) : null;
  const open = () => { close(); target.openDetails(); };
  const footerCopy = notice
    || (remaining
      ? `继续播放 · 剩余 ${remaining}`
      : duration
        ? `播放 · ${duration}`
        : target.kindLabel);

  async function toggleFavorite() {
    if (busy) return;
    const sessionId = api.getSession()?.sessionId;
    setBusy(true);
    setNotice('');
    try {
      const updated = await api.setFavorite(item.id, !favorite);
      if (api.getSession()?.sessionId !== sessionId) return;
      setFavorite(updated.favorite);
      target.onFavorite(updated.favorite);
      cache.setQueryData<ItemDetail>(['item', item.id], (previous) => previous
        ? { ...previous, user_state: { ...previous.user_state, favorite: updated.favorite } } : undefined);
      cache.invalidateMany([
        'home',
        ['library', `lib-${item.library_id}`],
        ['library', 'cat-movie'],
        ['library', 'cat-series'],
        ['library', 'favorites'],
        'library-tab-counts',
        'search-browse',
      ]);
    } catch {
      if (api.getSession()?.sessionId === sessionId) setNotice('收藏状态保存失败，请重试。');
    } finally {
      setBusy(false);
    }
  }

  const markFailed = (url: string) => setFailed((values) => [...values, url]);
  const coverSrc = safeResolveMediaUrl(api, cover);
  const posterSrc = safeResolveMediaUrl(api, poster);
  return (
    <>
      <div className="poster-preview-shadow" aria-hidden="true" />
      <div
        className="poster-preview-surface"
        role="dialog"
        aria-modal="false"
        aria-labelledby={labelId}
        style={{ '--poster-preview-clip': geometry.clip } as CSSProperties}
      >
        <div className="poster-preview-visual" style={{ height: geometry.imageHeight }}>
          <button type="button" className={`poster-preview-image-link${!backdrop && poster ? ' is-poster' : ''}`}
            tabIndex={-1} aria-label={`查看 ${item.title} 详情`} onClick={open}>
            {cover && coverSrc ? <img key={cover} src={coverSrc} alt="" decoding="async" onError={() => markFailed(cover)} />
              : <span aria-hidden="true"><Icon name={item.kind === 'series' ? 'series' : 'movie'} size={34} /></span>}
          </button>
          {supportsStagePreview && (
            <StageMediaPreview
              className="poster-preview-stage"
              itemId={item.id}
              enabled={isVisible}
              delayMs={0}
              soundButtonClassName="poster-preview-sound"
            />
          )}
          {video && <div className="poster-preview-badges">{[resolution, video.codec.toUpperCase()].filter(Boolean).map((tag) => <span key={tag}>{tag}</span>)}</div>}
          {canResume && <div className="poster-preview-progress" aria-hidden="true"><span style={{ width: `${progress}%` }} /></div>}
        </div>
        <div className="poster-preview-info">
          <div className="poster-preview-heading">
            {poster && posterSrc && <img className="poster-preview-small-poster" src={posterSrc} alt="" decoding="async" onError={() => markFailed(poster)} />}
            <div className="poster-preview-title">
              <h2 id={labelId} title={item.title}>{item.title}</h2>
              <div className="poster-preview-meta">
                {!!item.community_rating && (
                  <span className="poster-preview-rating">
                    <svg width="12" height="12" viewBox="0 0 24 24" fill="currentColor" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
                      <path d="m12 2 3 6.5 7 1-5 5 1.2 7L12 18l-6.2 3.5L7 14.5l-5-5 7-1Z" />
                    </svg>
                    {item.community_rating.toFixed(1)}
                  </span>
                )}
                <span>{meta}</span>
              </div>
            </div>
            {target.play && <button type="button" className="poster-preview-play" aria-label={`${playLabel} ${item.title}`}
              onClick={() => { close(); target.play?.(); }}><Icon name="play" size={20} /></button>}
          </div>
          {detail?.overview && <p className="poster-preview-overview">{detail.overview}</p>}
          <div className="poster-preview-footer">
            <span role="status">{footerCopy}</span>
            <div className="poster-preview-actions">
              <button type="button" aria-label={favorite ? '取消收藏' : '收藏'} aria-pressed={favorite} disabled={busy}
                onClick={() => void toggleFavorite()}><Icon name={favorite ? 'heartFilled' : 'heart'} size={16} /></button>
              <button type="button" className="poster-preview-details" onClick={open}>详情</button>
            </div>
          </div>
        </div>
      </div>
      {posterSrc && (
        <div className="poster-preview-ghost" aria-hidden="true" style={geometry.ghost}>
          <img src={posterSrc} alt="" decoding="async" />
        </div>
      )}
    </>
  );
}
