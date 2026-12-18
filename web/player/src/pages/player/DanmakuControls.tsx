import { useId, useRef } from 'react';
import {
  cleanDanmakuKeywords, DANMAKU_AREAS, DANMAKU_DENSITIES, DANMAKU_FONT_SIZES, DANMAKU_KEYWORD_LIMIT,
  DANMAKU_OPACITIES, DANMAKU_SPEEDS, DEFAULT_DANMAKU_APPEARANCE, type DanmakuAppearance,
} from '../../lib/danmaku/appearance.ts';
import type { DanmakuTarget } from '../../lib/danmaku/source.ts';
import type { useDanmaku } from './useDanmaku.ts';

type Danmaku = ReturnType<typeof useDanmaku>;

export function DanmakuControls({
  danmaku, target, metadataError, open, onOpen, onRetryMetadata, offsetSec, onOffset, appearance, onAppearance,
}: {
  danmaku: Danmaku;
  target: DanmakuTarget | null;
  metadataError: boolean;
  open: boolean;
  onOpen: (open: boolean) => void;
  onRetryMetadata: () => void;
  offsetSec: number;
  onOffset: (seconds: number) => void;
  appearance: DanmakuAppearance;
  onAppearance: (appearance: DanmakuAppearance) => void;
}) {
  const panelId = useId();
  const trigger = useRef<HTMLButtonElement>(null);
  const keywordInput = useRef<HTMLTextAreaElement>(null);
  const { enabled, setEnabled, status, candidates, selected, comments, select, search, retry } = danmaku;
  const message = !target ? (metadataError ? 'Could not load the series title.' : 'Loading media details…') : {
    idle: '',
    searching: 'Searching for danmaku…',
    matching: 'Choose the matching title and episode.',
    loading: 'Loading comments…',
    ready: `${comments.length.toLocaleString()} comments loaded.`,
    empty: selected ? 'No comments for this match.' : 'No matches. Try another title or episode number.',
    error: 'Could not reach the danmaku source or load comments.',
  }[status];
  const close = () => {
    onOpen(false);
    trigger.current?.focus();
  };
  return (
    <div className="danmaku-controls" onKeyDown={(event) => {
      if (!open) return;
      if (event.key === 'Escape') {
        event.preventDefault();
        close();
      }
      event.stopPropagation();
    }}>
      <button
        type="button"
        ref={trigger}
        className={`player-pill${enabled ? ' is-active' : ''}`}
        aria-label="Danmaku"
        title="弹幕"
        aria-expanded={open}
        aria-controls={open ? panelId : undefined}
        onClick={() => onOpen(!open)}
      >弹幕</button>
      {open && (
        <section id={panelId} className="danmaku-panel" aria-label="Danmaku settings">
          <div className="danmaku-panel__row">
            <label><input type="checkbox" checked={enabled} onChange={(event) => setEnabled(event.target.checked)} /> Show danmaku</label>
            <button type="button" className="btn btn--ghost" onClick={close}>Done</button>
          </div>
          <p>When on, the browser sends the title and available episode details to the external danmaku provider.</p>
          <fieldset className="danmaku-appearance">
            <legend>Appearance</legend>
            <div className="danmaku-appearance__fields">
              <label className="danmaku-panel__field">Display area
                <select value={appearance.area} onChange={(event) => onAppearance({ ...appearance, area: Number(event.target.value) as DanmakuAppearance['area'] })}>
                  {DANMAKU_AREAS.map((area) => <option key={area} value={area}>{area}%</option>)}
                </select>
              </label>
              <label className="danmaku-panel__field">Scroll speed
                <select value={appearance.speed} onChange={(event) => onAppearance({ ...appearance, speed: Number(event.target.value) as DanmakuAppearance['speed'] })}>
                  {DANMAKU_SPEEDS.map((speed) => <option key={speed} value={speed}>{speed}×</option>)}
                </select>
              </label>
              <label className="danmaku-panel__field">Opacity
                <select value={appearance.opacity} onChange={(event) => onAppearance({ ...appearance, opacity: Number(event.target.value) as DanmakuAppearance['opacity'] })}>
                  {DANMAKU_OPACITIES.map((opacity) => <option key={opacity} value={opacity}>{opacity}%</option>)}
                </select>
              </label>
              <label className="danmaku-panel__field">Font size
                <select value={appearance.fontSize} onChange={(event) => onAppearance({ ...appearance, fontSize: Number(event.target.value) as DanmakuAppearance['fontSize'] })}>
                  {DANMAKU_FONT_SIZES.map((scale) => <option key={scale} value={scale}>{scale * 100}%</option>)}
                </select>
              </label>
              <label className="danmaku-panel__field">Density
                <select value={appearance.density} onChange={(event) => onAppearance({ ...appearance, density: event.target.value as DanmakuAppearance['density'] })}>
                  {DANMAKU_DENSITIES.map((density) => <option key={density} value={density}>{density[0]!.toUpperCase() + density.slice(1)}</option>)}
                </select>
              </label>
            </div>
            <div className="danmaku-appearance__filters">
              <label><input type="checkbox" checked={appearance.showScrolling} onChange={(event) => onAppearance({ ...appearance, showScrolling: event.target.checked })} /> Scrolling comments</label>
              <label><input type="checkbox" checked={appearance.showTop} onChange={(event) => onAppearance({ ...appearance, showTop: event.target.checked })} /> Top comments</label>
              <label><input type="checkbox" checked={appearance.showBottom} onChange={(event) => onAppearance({ ...appearance, showBottom: event.target.checked })} /> Bottom comments</label>
            </div>
            <form className="danmaku-appearance__keywords" onSubmit={(event) => {
              event.preventDefault();
              const field = keywordInput.current;
              if (!field) return;
              const blockedKeywords = cleanDanmakuKeywords(field.value);
              field.value = blockedKeywords;
              onAppearance({ ...appearance, blockedKeywords });
            }}>
              <label className="danmaku-panel__field">Blocked keywords
                <textarea
                  ref={keywordInput}
                  rows={2}
                  maxLength={DANMAKU_KEYWORD_LIMIT}
                  defaultValue={appearance.blockedKeywords}
                  aria-describedby={`${panelId}-keyword-hint`}
                />
              </label>
              <p id={`${panelId}-keyword-hint`}>One keyword per line. Matches any part of a comment, ignoring case.</p>
              <div className="danmaku-appearance__actions">
                <button type="submit" className="btn btn--ghost">Apply</button>
                <button type="button" className="btn btn--ghost" onClick={() => {
                  if (keywordInput.current) keywordInput.current.value = '';
                  onAppearance({ ...DEFAULT_DANMAKU_APPEARANCE });
                }}>Reset appearance</button>
              </div>
            </form>
          </fieldset>
          {enabled && (
            <>
              <p role="status">{message}</p>
              {(metadataError || status === 'error') && (
                <button type="button" className="btn btn--ghost" onClick={metadataError ? onRetryMetadata : retry}>Retry</button>
              )}
              {candidates.length > 0 && (
                <label className="danmaku-panel__field">Match
                  <select value={selected?.episodeId ?? ''} onChange={(event) => select(Number(event.target.value))}>
                    <option value="" disabled>Choose a match</option>
                    {candidates.map((candidate) => (
                      <option key={candidate.episodeId} value={candidate.episodeId}>
                        {candidate.animeTitle} · {candidate.episodeTitle}
                      </option>
                    ))}
                  </select>
                </label>
              )}
              {target && (
                <form key={target.key} className="danmaku-panel__search" onSubmit={(event) => {
                  event.preventDefault();
                  const fields = new FormData(event.currentTarget);
                  const episode = fields.get('episode');
                  search(String(fields.get('title') ?? ''), episode ? Number(episode) : undefined);
                }}>
                  <label className="danmaku-panel__field">Search title
                    <input name="title" type="search" defaultValue={target.title} required maxLength={180} />
                  </label>
                  {target.kind === 'episode' && (
                    <label className="danmaku-panel__field danmaku-panel__episode">Episode
                      <input name="episode" type="number" min="1" step="1" defaultValue={target.kind === 'episode' ? target.episodeNumber : undefined} />
                    </label>
                  )}
                  <button type="submit" className="btn btn--ghost">Search</button>
                </form>
              )}
              {status === 'ready' && (
                <div className="danmaku-panel__row" role="group" aria-label="Danmaku timing offset">
                  <span>{offsetSec > 0 ? '+' : ''}{offsetSec}s offset</span>
                  <button type="button" className="btn btn--ghost" disabled={offsetSec <= -120} onClick={() => onOffset(offsetSec - 0.5)}>−0.5s</button>
                  <button type="button" className="btn btn--ghost" disabled={offsetSec >= 120} onClick={() => onOffset(offsetSec + 0.5)}>+0.5s</button>
                  <button type="button" className="btn btn--ghost" disabled={offsetSec === 0} onClick={() => onOffset(0)}>Reset</button>
                </div>
              )}
            </>
          )}
        </section>
      )}
    </div>
  );
}
