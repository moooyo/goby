import { useId, useMemo, useRef, useState, type CSSProperties } from 'react';
import { useModalFocusTrap } from '@goby/shared/modalFocusTrap';
import { DanmakuKeywordTags, parseDanmakuKeywordList } from '../../components/DanmakuKeywordTags.tsx';
import { Icon } from '../../components/Icons';
import {
  DANMAKU_AREAS,
  DANMAKU_DENSITIES,
  DANMAKU_FONT_SIZES,
  DANMAKU_OPACITIES,
  DANMAKU_SPEEDS,
  DEFAULT_DANMAKU_APPEARANCE,
  type DanmakuAppearance,
} from '../../lib/danmaku/appearance.ts';
import type { DanmakuCandidate, DanmakuTarget } from '../../lib/danmaku/source.ts';
import { blurOnPointerClick, type PanelAnchor, type PlayerLayoutMode } from './types.ts';
import type { useDanmaku } from './useDanmaku.ts';

type Danmaku = ReturnType<typeof useDanmaku>;
type DanmakuPage = 'source' | 'style' | 'match';

const DENSITY_LABELS = { low: '疏', normal: '适中', high: '密' } as const;
const DENSITY_COUNTS = { low: '同屏约 10 条', normal: '同屏约 20 条', high: '同屏约 40 条' } as const;
const AREA_DESCRIPTIONS: Record<(typeof DANMAKU_AREAS)[number], string> = {
  30: '上方 1/3',
  55: '上半屏',
  80: '几乎全屏',
};

function extractEpisodeBadge(candidate: DanmakuCandidate, index: number): string {
  const m = /(?:第\s*(\d+)\s*[集话話回]|(?:^|\s)(?:ep?|s\d+e)\s*0*(\d+)|^0*(\d+)(?=$|[\s:\-–—.]))/iu.exec(
    candidate.episodeTitle.trim(),
  );
  const num = m?.[1] ?? m?.[2] ?? m?.[3];
  return num ? String(Number(num)) : String(index + 1);
}

function buildAnchorStyle(anchor: PanelAnchor | null | undefined): CSSProperties | undefined {
  if (!anchor) return undefined;
  return {
    left: `${anchor.left}px`,
    right: 'auto',
    top: anchor.edge === 'top' ? `${anchor.top}px` : 'auto',
    bottom: anchor.edge === 'bottom' ? `${anchor.bottom}px` : 'auto',
    width: `${anchor.width}px`,
    maxHeight: `${anchor.maxHeight}px`,
  };
}

function formatOffsetLabel(offsetSec: number): string {
  const rounded = Math.round(offsetSec * 10) / 10;
  if (Math.abs(rounded) < 0.05) return '0.0 秒';
  return `${rounded > 0 ? '+' : '−'}${Math.abs(rounded).toFixed(1)} 秒`;
}

export function DanmakuTrigger({
  enabled,
  open,
  busy = false,
  needsAttention = false,
  onToggle,
}: {
  enabled: boolean;
  open: boolean;
  busy?: boolean;
  needsAttention?: boolean;
  onToggle: () => void;
}) {
  return (
    <button
      type="button"
      className={`player-bar-btn ${enabled ? 'is-active' : 'is-off'} ${open ? 'is-open' : ''}`}
      data-panel-trigger="danmaku"
      data-testid="danmaku-trigger-btn"
      title={enabled ? '弹幕 · 已开启（D）' : '弹幕（D）'}
      aria-label="弹幕"
      aria-expanded={open}
      onClick={(e) => {
        blurOnPointerClick(e);
        onToggle();
      }}
    >
      <Icon name={enabled ? 'danmakuFilled' : 'danmaku'} size={21} />
      {busy && <span className="danmaku-trigger-spin" aria-hidden="true" />}
      {!busy && needsAttention && <span className="danmaku-trigger-badge" aria-hidden="true" />}
    </button>
  );
}

export function DanmakuPanel({
  danmaku,
  target,
  metadataError,
  anchor,
  layoutMode = 'desktop',
  onClose: _onClose,
  onRetryMetadata,
  onOptIn,
  offsetSec,
  onOffset,
  appearance,
  onAppearance,
}: {
  danmaku: Danmaku;
  target: DanmakuTarget | null;
  metadataError: boolean;
  anchor?: PanelAnchor | null;
  layoutMode?: PlayerLayoutMode;
  onClose: () => void;
  onRetryMetadata: () => void;
  onOptIn: () => void;
  offsetSec: number;
  onOffset: (seconds: number) => void;
  appearance: DanmakuAppearance;
  onAppearance: (appearance: DanmakuAppearance) => void;
}) {
  const panelId = useId();
  const panelRef = useRef<HTMLElement>(null);
  const [page, setPage] = useState<DanmakuPage>('source');
  const [searchTitle, setSearchTitle] = useState(target?.title ?? '');
  const [searchEpisode, setSearchEpisode] = useState(
    target?.kind === 'episode' && target.episodeNumber ? String(target.episodeNumber) : '',
  );
  const { enabled, setEnabled, status, candidates, selected, counts, select, search, retry } =
    danmaku;

  useModalFocusTrap({ active: true, containerRef: panelRef, initialFocusRef: panelRef });

  const sameAnimeEpisodes = useMemo(() => {
    if (!selected) return [] as readonly DanmakuCandidate[];
    return candidates.filter((c) => c.animeTitle === selected.animeTitle);
  }, [candidates, selected]);

  const keywordCount = parseDanmakuKeywordList(appearance.blockedKeywords).length;

  const update = <K extends keyof DanmakuAppearance>(key: K, value: DanmakuAppearance[K]) =>
    onAppearance({ ...appearance, [key]: value });

  const handleToggleEnabled = () => {
    const next = !enabled;
    if (next) onOptIn();
    setEnabled(next);
  };

  const openManualMatch = () => {
    setSearchTitle(selected?.animeTitle || target?.title || '');
    setSearchEpisode(
      target?.kind === 'episode' && target.episodeNumber ? String(target.episodeNumber) : '',
    );
    setPage('match');
  };

  const handleSearchSubmit = () => {
    const trimmed = searchTitle.trim();
    if (!trimmed) return;
    const ep = Number(searchEpisode);
    search(trimmed, Number.isFinite(ep) && ep > 0 ? ep : undefined);
  };

  const isBusy =
    enabled &&
    ((!target && !metadataError) || status === 'searching' || status === 'loading');
  const isError = enabled && (metadataError || status === 'error');
  const isWarn = enabled && !isBusy && !isError && (status === 'matching' || status === 'empty');

  const statusToneClass = isBusy
    ? 'is-busy'
    : isError
      ? 'is-error'
      : isWarn
        ? 'is-warn'
        : '';

  const statusText = !target
    ? metadataError
      ? '无法读取媒体信息'
      : '正在读取媒体信息…'
    : {
        idle: '',
        searching: '正在查找弹幕…',
        matching: '找到多个片源，需要你选一个',
        loading: '正在载入弹幕…',
        ready: `已载入 ${counts.total.toLocaleString('zh-CN')} 条弹幕`,
        empty: selected ? '这一集还没有弹幕' : '没有找到匹配的弹幕',
        error: '无法连接弹幕源',
      }[status];

  const edgeClass =
    layoutMode === 'desktop'
      ? anchor?.edge === 'bottom'
        ? 'player-panel--from-bottom'
        : 'player-panel--from-top'
      : layoutMode === 'landscape'
        ? 'player-panel--drawer'
        : 'player-panel--sheet';

  return (
    <section
      ref={panelRef}
      tabIndex={-1}
      id={panelId}
      className={`player-panel danmaku-panel ${edgeClass}`}
      style={layoutMode === 'desktop' ? buildAnchorStyle(anchor) : undefined}
      role="dialog"
      aria-modal="true"
      aria-label={page === 'style' ? '弹幕外观' : page === 'match' ? '手动匹配' : '弹幕'}
      data-testid="danmaku-panel"
      onClick={(e) => e.stopPropagation()}
      onPointerDown={(e) => e.stopPropagation()}
    >
      {layoutMode === 'portrait' && <div className="player-panel-grab" aria-hidden="true" />}

      {page === 'source' && (
        <>
          <div className="player-pop-sec">
            <div className="danmaku-panel-head">
              <span className="danmaku-panel-title">弹幕</span>
              <button
                type="button"
                role="switch"
                aria-checked={enabled}
                aria-label="显示弹幕（D）"
                aria-describedby={!enabled ? `${panelId}-privacy` : undefined}
                className={`player-mini-sw ${enabled ? 'on' : ''}`}
                onClick={(e) => {
                  blurOnPointerClick(e);
                  handleToggleEnabled();
                }}
              >
                <i />
              </button>
            </div>

            {!enabled ? (
              <p id={`${panelId}-privacy`} className="danmaku-panel-note">
                开启后会把片名和集数发送到外部弹幕源（弹弹play）来匹配弹幕，不会发送账号或观看记录。也可以按{' '}
                <kbd className="danmaku-kbd">D</kbd> 开关。
              </p>
            ) : (
              statusText && (
                <div className={`danmaku-status ${statusToneClass}`} role="status">
                  <span className="danmaku-status__dot" aria-hidden="true" />
                  <span className="danmaku-status__text">{statusText}</span>
                  {isError && (
                    <button
                      type="button"
                      className="player-pop-action-link"
                      onClick={(e) => {
                        blurOnPointerClick(e);
                        if (metadataError) onRetryMetadata();
                        else retry();
                      }}
                    >
                      重试
                    </button>
                  )}
                </div>
              )
            )}
          </div>

          {enabled && isBusy && (
            <div className="player-pop-sec" aria-hidden="true">
              <div className="danmaku-skel" style={{ width: '46%' }} />
              <div className="danmaku-skel" style={{ width: '82%', marginTop: 10 }} />
              <div className="danmaku-skel" style={{ width: '64%', marginTop: 10 }} />
            </div>
          )}

          {enabled && !isBusy && selected && (
            <div className="player-pop-sec">
              <div className="player-pop-kicker">
                <span>来源</span>
                <button
                  type="button"
                  className="player-pop-action-link"
                  onClick={(e) => {
                    blurOnPointerClick(e);
                    openManualMatch();
                  }}
                >
                  手动匹配
                </button>
              </div>
              <div className="danmaku-source-card">
                <div className="danmaku-source-card__top">
                  <span className="danmaku-source-badge">弹弹play</span>
                  <span className="danmaku-source-title" title={selected.animeTitle}>
                    {selected.animeTitle}
                  </span>
                </div>
                {sameAnimeEpisodes.length > 1 ? (
                  <>
                    <div className="danmaku-source-card__sub">集数不对时，点选正确的一集</div>
                    <div className="danmaku-ep-grid" role="group" aria-label="匹配集数">
                      {sameAnimeEpisodes.map((ep, idx) => {
                        const active = ep.episodeId === selected.episodeId;
                        return (
                          <button
                            key={ep.episodeId}
                            type="button"
                            className={`danmaku-ep-tile ${active ? 'on' : ''}`}
                            aria-pressed={active}
                            title={ep.episodeTitle}
                            onClick={(e) => {
                              blurOnPointerClick(e);
                              select(ep.episodeId);
                            }}
                          >
                            {extractEpisodeBadge(ep, idx)}
                          </button>
                        );
                      })}
                    </div>
                  </>
                ) : (
                  selected.episodeTitle && (
                    <div className="danmaku-source-card__sub">{selected.episodeTitle}</div>
                  )
                )}
              </div>
            </div>
          )}

          {enabled && !isBusy && status === 'matching' && candidates.length > 0 && (
            <div className="player-pop-sec">
              <div className="player-pop-kicker">
                <span>找到 {candidates.length} 个可能的片源，选一个</span>
                <button
                  type="button"
                  className="player-pop-action-link"
                  onClick={(e) => {
                    blurOnPointerClick(e);
                    openManualMatch();
                  }}
                >
                  更多
                </button>
              </div>
              <div className="danmaku-cand-list">
                {candidates.slice(0, 3).map((candidate) => (
                  <button
                    key={candidate.episodeId}
                    type="button"
                    className="danmaku-cand"
                    onClick={(e) => {
                      blurOnPointerClick(e);
                      select(candidate.episodeId);
                    }}
                  >
                    <span className="danmaku-cand__radio" aria-hidden="true" />
                    <span className="danmaku-cand__main">
                      <span className="danmaku-cand__title">{candidate.animeTitle}</span>
                      <span className="danmaku-cand__sub">{candidate.episodeTitle}</span>
                    </span>
                  </button>
                ))}
              </div>
            </div>
          )}

          {enabled && !isBusy && status === 'empty' && (
            <div className="player-pop-sec player-pop-sec--compact">
              <button
                type="button"
                className="player-pop-row is-btn"
                onClick={(e) => {
                  blurOnPointerClick(e);
                  openManualMatch();
                }}
              >
                <span className="player-pop-row-lead">
                  <Icon name="search" size={15} />
                  <span>{selected ? '换一个片源' : '用其他片名搜索'}</span>
                </span>
                <span className="player-pop-val">›</span>
              </button>
            </div>
          )}

          {enabled && !isBusy && status === 'ready' && (
            <div className="player-pop-sec">
              <div className="player-pop-kicker">
                <span>显示</span>
              </div>
              <div className="danmaku-type-chips" role="group" aria-label="弹幕类型">
                <button
                  type="button"
                  className={`danmaku-type-chip ${appearance.showScrolling ? 'is-on' : ''}`}
                  aria-pressed={appearance.showScrolling}
                  onClick={(e) => {
                    blurOnPointerClick(e);
                    update('showScrolling', !appearance.showScrolling);
                  }}
                >
                  <span>滚动</span>
                  <b>{counts.scroll.toLocaleString('zh-CN')}</b>
                </button>
                <button
                  type="button"
                  className={`danmaku-type-chip ${appearance.showTop ? 'is-on' : ''}`}
                  aria-pressed={appearance.showTop}
                  onClick={(e) => {
                    blurOnPointerClick(e);
                    update('showTop', !appearance.showTop);
                  }}
                >
                  <span>顶部</span>
                  <b>{counts.top.toLocaleString('zh-CN')}</b>
                </button>
                <button
                  type="button"
                  className={`danmaku-type-chip ${appearance.showBottom ? 'is-on' : ''}`}
                  aria-pressed={appearance.showBottom}
                  onClick={(e) => {
                    blurOnPointerClick(e);
                    update('showBottom', !appearance.showBottom);
                  }}
                >
                  <span>底部</span>
                  <b>{counts.bottom.toLocaleString('zh-CN')}</b>
                </button>
              </div>
            </div>
          )}

          {enabled && !isBusy && status === 'ready' && (
            <div className="player-pop-sec player-pop-sec--compact">
              <button
                type="button"
                className="player-pop-row is-btn"
                data-testid="danmaku-style-btn"
                onClick={(e) => {
                  blurOnPointerClick(e);
                  setPage('style');
                }}
              >
                <span>外观与屏蔽</span>
                <span className="player-pop-val">
                  {appearance.opacity}% · {appearance.area}%
                  {keywordCount > 0 ? ` · ${keywordCount} 词` : ''} ›
                </span>
              </button>
            </div>
          )}
        </>
      )}

      {page === 'style' && (
        <>
          <div className="player-pop-sec">
            <div className="danmaku-panel-head danmaku-panel-head--sub">
              <button
                type="button"
                className="player-pop-back"
                onClick={(e) => {
                  blurOnPointerClick(e);
                  setPage('source');
                }}
              >
                ‹ 弹幕外观
              </button>
              <button
                type="button"
                className="player-pop-action-link"
                onClick={(e) => {
                  blurOnPointerClick(e);
                  onAppearance({ ...DEFAULT_DANMAKU_APPEARANCE });
                  onOffset(0);
                }}
              >
                恢复默认
              </button>
            </div>

            <div className="player-slider-item" role="group" aria-label="不透明度">
              <div className="player-slider-head">
                <span>不透明度</span>
                <em>{appearance.opacity}%</em>
              </div>
              <div className="player-micro-grid">
                {DANMAKU_OPACITIES.map((value) => (
                  <button
                    key={value}
                    type="button"
                    className={appearance.opacity === value ? 'on' : ''}
                    aria-pressed={appearance.opacity === value}
                    onClick={(e) => {
                      blurOnPointerClick(e);
                      update('opacity', value);
                    }}
                  >
                    {value}%
                  </button>
                ))}
              </div>
            </div>

            <div className="player-slider-item" role="group" aria-label="显示范围">
              <div className="player-slider-head">
                <span>显示范围</span>
                <em>{AREA_DESCRIPTIONS[appearance.area]}</em>
              </div>
              <div className="player-micro-grid">
                {DANMAKU_AREAS.map((value) => (
                  <button
                    key={value}
                    type="button"
                    className={`danmaku-area-btn ${appearance.area === value ? 'on' : ''}`}
                    aria-pressed={appearance.area === value}
                    onClick={(e) => {
                      blurOnPointerClick(e);
                      update('area', value);
                    }}
                  >
                    <i
                      className="danmaku-range-icon"
                      style={{ '--dm-range': `${value}%` } as CSSProperties}
                      aria-hidden="true"
                    />
                    <span>{value}%</span>
                  </button>
                ))}
              </div>
            </div>

            <div className="player-slider-item" role="group" aria-label="字号">
              <div className="player-slider-head">
                <span>字号</span>
              </div>
              <div className="player-micro-grid">
                {DANMAKU_FONT_SIZES.map((value) => (
                  <button
                    key={value}
                    type="button"
                    className={appearance.fontSize === value ? 'on' : ''}
                    aria-pressed={appearance.fontSize === value}
                    onClick={(e) => {
                      blurOnPointerClick(e);
                      update('fontSize', value);
                    }}
                  >
                    {value < 1 ? '小' : value > 1 ? '大' : '标准'}
                  </button>
                ))}
              </div>
            </div>

            <div className="player-slider-item" role="group" aria-label="密度">
              <div className="player-slider-head">
                <span>密度</span>
                <em>{DENSITY_COUNTS[appearance.density]}</em>
              </div>
              <div className="player-micro-grid">
                {DANMAKU_DENSITIES.map((value) => (
                  <button
                    key={value}
                    type="button"
                    className={appearance.density === value ? 'on' : ''}
                    aria-pressed={appearance.density === value}
                    onClick={(e) => {
                      blurOnPointerClick(e);
                      update('density', value);
                    }}
                  >
                    {DENSITY_LABELS[value]}
                  </button>
                ))}
              </div>
            </div>

            <div className="player-slider-item" role="group" aria-label="滚动速度">
              <div className="player-slider-head">
                <span>滚动速度</span>
                <em>{appearance.speed}×</em>
              </div>
              <div className="player-micro-grid player-micro-grid--3x2">
                {DANMAKU_SPEEDS.map((value) => (
                  <button
                    key={value}
                    type="button"
                    className={appearance.speed === value ? 'on' : ''}
                    aria-pressed={appearance.speed === value}
                    onClick={(e) => {
                      blurOnPointerClick(e);
                      update('speed', value);
                    }}
                  >
                    {value}×
                  </button>
                ))}
              </div>
            </div>

            <div className="player-slider-item" role="group" aria-label="时间偏移">
              <div className="player-slider-head">
                <span>时间偏移</span>
                <em>弹幕比画面早 / 晚时调整</em>
              </div>
              <div className="danmaku-step">
                <button
                  type="button"
                  aria-label="提前 0.5 秒"
                  onClick={(e) => {
                    blurOnPointerClick(e);
                    onOffset(Math.max(-120, Math.round((offsetSec - 0.5) * 10) / 10));
                  }}
                >
                  −0.5
                </button>
                <button
                  type="button"
                  className="danmaku-step__val"
                  title="点按归零"
                  onClick={(e) => {
                    blurOnPointerClick(e);
                    onOffset(0);
                  }}
                >
                  {formatOffsetLabel(offsetSec)}
                </button>
                <button
                  type="button"
                  aria-label="延后 0.5 秒"
                  onClick={(e) => {
                    blurOnPointerClick(e);
                    onOffset(Math.min(120, Math.round((offsetSec + 0.5) * 10) / 10));
                  }}
                >
                  +0.5
                </button>
              </div>
            </div>
          </div>

          <div className="player-pop-sec">
            <div className="player-pop-kicker">
              <span>屏蔽词</span>
              <span>{keywordCount > 0 ? `${keywordCount} 个` : '无'}</span>
            </div>
            <DanmakuKeywordTags
              value={appearance.blockedKeywords}
              onChange={(next) => update('blockedKeywords', next)}
            />
            <p className="danmaku-panel-note">
              只影响本机显示；也会同时屏蔽包含这些字的弹幕。
            </p>
          </div>
        </>
      )}

      {page === 'match' && (
        <div className="player-pop-sec">
          <div className="danmaku-panel-head danmaku-panel-head--sub">
            <button
              type="button"
              className="player-pop-back"
              onClick={(e) => {
                blurOnPointerClick(e);
                setPage('source');
              }}
            >
              ‹ 手动匹配
            </button>
            {candidates.length > 0 && (
              <span className="player-pop-val">{candidates.length} 条结果</span>
            )}
          </div>

          <form
            className="danmaku-search-row"
            onSubmit={(e) => {
              e.preventDefault();
              handleSearchSubmit();
            }}
          >
            <input
              type="text"
              className="player-glass-input"
              value={searchTitle}
              placeholder="输入片名"
              aria-label="片名"
              onChange={(e) => setSearchTitle(e.target.value)}
              onKeyDown={(e) => e.stopPropagation()}
            />
            <input
              type="text"
              inputMode="numeric"
              className="player-glass-input danmaku-search-ep"
              value={searchEpisode}
              placeholder="集"
              aria-label="集数"
              onChange={(e) => setSearchEpisode(e.target.value.replace(/[^\d]/g, ''))}
              onKeyDown={(e) => e.stopPropagation()}
            />
            <button type="submit" className="danmaku-search-submit">
              搜索
            </button>
          </form>

          {status === 'searching' ? (
            <div style={{ marginTop: 10 }} aria-hidden="true">
              <div className="danmaku-skel" style={{ width: '58%' }} />
              <div className="danmaku-skel" style={{ width: '78%', marginTop: 10 }} />
              <div className="danmaku-skel" style={{ width: '48%', marginTop: 10 }} />
            </div>
          ) : candidates.length > 0 ? (
            <div className="danmaku-cand-list danmaku-cand-list--scroll">
              {candidates.map((candidate) => {
                const active = selected?.episodeId === candidate.episodeId;
                return (
                  <button
                    key={candidate.episodeId}
                    type="button"
                    className={`danmaku-cand ${active ? 'is-on' : ''}`}
                    aria-pressed={active}
                    onClick={(e) => {
                      blurOnPointerClick(e);
                      select(candidate.episodeId);
                      setPage('source');
                    }}
                  >
                    <span className="danmaku-cand__main">
                      <span className="danmaku-cand__title">{candidate.animeTitle}</span>
                      <span className="danmaku-cand__sub">{candidate.episodeTitle}</span>
                    </span>
                    {active && (
                      <span className="player-pop-check" aria-hidden="true">
                        ✓
                      </span>
                    )}
                  </button>
                );
              })}
            </div>
          ) : (
            <div className="danmaku-match-empty">没有找到匹配的片源，试试缩短片名</div>
          )}
        </div>
      )}
    </section>
  );
}
