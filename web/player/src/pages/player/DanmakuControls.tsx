import { useId, useMemo, useRef, useState, type CSSProperties } from 'react';
import { useModalFocusTrap } from '@goby/shared/modalFocusTrap';
import { Icon } from '../../components/Icons';
import {
  cleanDanmakuKeywords,
  DANMAKU_AREAS,
  DANMAKU_DENSITIES,
  DANMAKU_FONT_SIZES,
  DANMAKU_KEYWORD_LIMIT,
  DANMAKU_OPACITIES,
  DANMAKU_SPEEDS,
  DEFAULT_DANMAKU_APPEARANCE,
  type DanmakuAppearance,
} from '../../lib/danmaku/appearance.ts';
import type { DanmakuCandidate, DanmakuTarget } from '../../lib/danmaku/source.ts';
import { blurOnPointerClick, type PanelAnchor, type PlayerLayoutMode } from './types.ts';
import type { useDanmaku } from './useDanmaku.ts';

type Danmaku = ReturnType<typeof useDanmaku>;
type DanmakuPage = 'source' | 'settings' | 'other';

const DENSITY_LABELS = { low: '疏', normal: '适中', high: '密' } as const;
const DANMAKU_PRIVACY_NOTICE = '开启后将向外部弹幕源发送片名以匹配';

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

export function DanmakuTrigger({
  enabled,
  open,
  onToggle,
}: {
  enabled: boolean;
  open: boolean;
  onToggle: () => void;
}) {
  return (
    <button
      type="button"
      className={`player-bar-btn ${enabled ? 'is-active' : ''} ${open ? 'is-open' : ''}`}
      data-panel-trigger="danmaku"
      data-testid="danmaku-trigger-btn"
      title="弹幕（D）"
      aria-label="弹幕"
      aria-expanded={open}
      onClick={(e) => {
        blurOnPointerClick(e);
        onToggle();
      }}
    >
      <Icon name="danmaku" size={18} />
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
  const keywordInput = useRef<HTMLInputElement>(null);
  const [page, setPage] = useState<DanmakuPage>('source');
  const [sourceOpen, setSourceOpen] = useState(true);
  const { enabled, setEnabled, status, candidates, selected, counts, select, search, retry } =
    danmaku;

  useModalFocusTrap({ active: true, containerRef: panelRef });

  const statusMessage = !target
    ? metadataError
      ? '无法读取剧集信息'
      : '正在读取媒体信息…'
    : {
        idle: '',
        searching: '正在查找弹幕…',
        matching: '请选择匹配的片源',
        loading: '正在载入弹幕…',
        ready: `已载入 ${counts.total.toLocaleString('zh-CN')} 条`,
        empty: selected ? '暂无弹幕' : '未找到匹配，可手动搜索',
        error: '无法载入弹幕',
      }[status];

  const sameAnimeEpisodes = useMemo(() => {
    if (!selected) return [] as readonly DanmakuCandidate[];
    return candidates.filter((c) => c.animeTitle === selected.animeTitle);
  }, [candidates, selected]);

  const keywordList = appearance.blockedKeywords ? appearance.blockedKeywords.split('\n') : [];
  const keywordCount = keywordList.length;
  const keywordDefaultValue = keywordList.join('，');

  const update = <K extends keyof DanmakuAppearance>(key: K, value: DanmakuAppearance[K]) =>
    onAppearance({ ...appearance, [key]: value });

  const handleToggleEnabled = () => {
    const next = !enabled;
    if (next) onOptIn();
    setEnabled(next);
  };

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
      aria-label={page === 'settings' ? '弹幕设置' : page === 'other' ? '其他弹幕来源' : '弹幕来源'}
      data-testid="danmaku-panel"
      onClick={(e) => e.stopPropagation()}
      onPointerDown={(e) => e.stopPropagation()}
    >
      {layoutMode === 'portrait' && <div className="player-panel-grab" aria-hidden="true" />}
      {page === 'source' && (
        <>
          <div className="player-pop-sec">
            <div className="player-pop-kicker">
              <span>弹幕来源</span>
            </div>

            <button
              type="button"
              role="switch"
              aria-checked={enabled}
              aria-describedby={!enabled ? `${panelId}-privacy` : undefined}
              className="player-pop-row"
              onClick={(e) => {
                blurOnPointerClick(e);
                handleToggleEnabled();
              }}
            >
              <span>显示弹幕</span>
              <span className={`player-mini-sw ${enabled ? 'on' : ''}`} aria-hidden="true">
                <i />
              </span>
            </button>

            <div className="player-pop-row is-muted">
              {!enabled ? (
                <span id={`${panelId}-privacy`}>{DANMAKU_PRIVACY_NOTICE}</span>
              ) : status === 'ready' ? (
                <>
                  <span>当前来源弹幕数量</span>
                  <span className="player-pop-val">{counts.total.toLocaleString('zh-CN')}</span>
                </>
              ) : (
                <>
                  <span role="status" data-status={status}>
                    {statusMessage}
                  </span>
                  {(metadataError || status === 'error') && (
                    <button
                      type="button"
                      className="player-glass-action"
                      onClick={(e) => {
                        blurOnPointerClick(e);
                        if (metadataError) onRetryMetadata();
                        else retry();
                      }}
                    >
                      重试
                    </button>
                  )}
                </>
              )}
            </div>
          </div>

          {enabled && (
            <>
              <div className="player-pop-sec">
                <button
                  type="button"
                  className="player-pop-row is-btn"
                  aria-expanded={sourceOpen}
                  onClick={(e) => {
                    blurOnPointerClick(e);
                    setSourceOpen((v) => !v);
                  }}
                >
                  <span>DandanPlay</span>
                  <span className="player-pop-val">
                    {selected ? 1 : candidates.length} {sourceOpen ? '⌄' : '›'}
                  </span>
                </button>

                {sourceOpen && (
                  <div className="danmaku-src-indent">
                    {selected && (
                      <div className="player-pop-row danmaku-matched-row">
                        <span className="danmaku-matched-title">
                          {selected.animeTitle}
                          {sameAnimeEpisodes.length <= 1 && selected.episodeTitle && (
                            <span className="player-pop-row-sub">{selected.episodeTitle}</span>
                          )}
                        </span>
                        {sameAnimeEpisodes.length > 1 && (
                          <span className="player-pop-val">{sameAnimeEpisodes.length} 集</span>
                        )}
                      </div>
                    )}

                    {sameAnimeEpisodes.length > 1 && (
                      <div className="danmaku-ep-grid" role="group" aria-label="匹配集数">
                        {sameAnimeEpisodes.slice(0, 24).map((ep, idx) => {
                          const isCurrent = ep.episodeId === selected?.episodeId;
                          return (
                            <button
                              key={ep.episodeId}
                              type="button"
                              className={`danmaku-ep-tile ${isCurrent ? 'on' : ''}`}
                              aria-pressed={isCurrent}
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
                    )}

                    {!selected && candidates.length > 0 && (
                      <div className="danmaku-quick-candidates" role="listbox" aria-label="匹配片源">
                        {candidates.slice(0, 3).map((candidate) => (
                          <button
                            key={candidate.episodeId}
                            type="button"
                            className="player-pop-row is-btn"
                            role="option"
                            aria-selected={false}
                            onClick={(e) => {
                              blurOnPointerClick(e);
                              select(candidate.episodeId);
                            }}
                          >
                            <span>
                              {candidate.animeTitle}
                              {candidate.episodeTitle && (
                                <span className="player-pop-row-sub">{candidate.episodeTitle}</span>
                              )}
                            </span>
                          </button>
                        ))}
                      </div>
                    )}

                    {(
                      [
                        ['showScrolling', '滚动', counts.scroll],
                        ['showTop', '顶部', counts.top],
                        ['showBottom', '底部', counts.bottom],
                      ] as const
                    ).map(([key, label, count]) => {
                      const on = appearance[key];
                      return (
                        <button
                          key={key}
                          type="button"
                          role="switch"
                          aria-checked={on}
                          className="player-pop-row"
                          onClick={(e) => {
                            blurOnPointerClick(e);
                            update(key, !on);
                          }}
                        >
                          <span>
                            {label} · {count.toLocaleString('zh-CN')}
                          </span>
                          <span className={`player-mini-sw ${on ? 'on' : ''}`} aria-hidden="true">
                            <i />
                          </span>
                        </button>
                      );
                    })}
                  </div>
                )}

                <button
                  type="button"
                  className="player-pop-row is-btn danmaku-other-btn"
                  onClick={(e) => {
                    blurOnPointerClick(e);
                    setPage('other');
                  }}
                >
                  <span>其他来源</span>
                  <span className="player-pop-val">
                    {candidates.length > 0 ? candidates.length : '搜索'} ›
                  </span>
                </button>
              </div>

              <div className="player-pop-sec player-pop-sec--compact">
                <button
                  type="button"
                  className="player-pop-row is-btn"
                  data-testid="danmaku-open-settings-btn"
                  onClick={(e) => {
                    blurOnPointerClick(e);
                    setPage('settings');
                  }}
                >
                  <span className="player-pop-row-lead">
                    <Icon name="sliders" size={14} />
                    <span>弹幕设置</span>
                  </span>
                  <span className="player-pop-val">›</span>
                </button>
              </div>
            </>
          )}
        </>
      )}

      {page === 'settings' && (
        <>
          <div className="player-pop-sec">
            <div className="player-pop-kicker">
              <button
                type="button"
                className="player-pop-back"
                onClick={(e) => {
                  blurOnPointerClick(e);
                  setPage('source');
                }}
              >
                ‹ 弹幕设置
              </button>
              <button
                type="button"
                className="player-pop-action-link"
                onClick={(e) => {
                  blurOnPointerClick(e);
                  if (keywordInput.current) keywordInput.current.value = '';
                  onAppearance({ ...DEFAULT_DANMAKU_APPEARANCE });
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
                {DANMAKU_OPACITIES.map((v) => {
                  const active = appearance.opacity === v;
                  return (
                    <button
                      key={v}
                      type="button"
                      className={active ? 'on' : ''}
                      aria-pressed={active}
                      onClick={(e) => {
                        blurOnPointerClick(e);
                        update('opacity', v);
                      }}
                    >
                      {v}%
                    </button>
                  );
                })}
              </div>
            </div>

            <div className="player-slider-item" role="group" aria-label="显示范围">
              <div className="player-slider-head">
                <span>显示范围</span>
                <em>{appearance.area}%</em>
              </div>
              <div className="player-micro-grid">
                {DANMAKU_AREAS.map((v) => {
                  const active = appearance.area === v;
                  return (
                    <button
                      key={v}
                      type="button"
                      className={active ? 'on' : ''}
                      aria-pressed={active}
                      onClick={(e) => {
                        blurOnPointerClick(e);
                        update('area', v);
                      }}
                    >
                      {v}%
                    </button>
                  );
                })}
              </div>
            </div>

            <div className="player-slider-item" role="group" aria-label="字号">
              <div className="player-slider-head">
                <span>字号</span>
                <em>{Math.round(appearance.fontSize * 100)}%</em>
              </div>
              <div className="player-micro-grid">
                {DANMAKU_FONT_SIZES.map((v) => {
                  const active = appearance.fontSize === v;
                  return (
                    <button
                      key={v}
                      type="button"
                      className={active ? 'on' : ''}
                      aria-pressed={active}
                      onClick={(e) => {
                        blurOnPointerClick(e);
                        update('fontSize', v);
                      }}
                    >
                      {Math.round(v * 100)}%
                    </button>
                  );
                })}
              </div>
            </div>

            <div className="player-slider-item" role="group" aria-label="密度">
              <div className="player-slider-head">
                <span>密度</span>
                <em>{DENSITY_LABELS[appearance.density]}</em>
              </div>
              <div className="player-micro-grid">
                {DANMAKU_DENSITIES.map((v) => {
                  const active = appearance.density === v;
                  return (
                    <button
                      key={v}
                      type="button"
                      className={active ? 'on' : ''}
                      aria-pressed={active}
                      onClick={(e) => {
                        blurOnPointerClick(e);
                        update('density', v);
                      }}
                    >
                      {DENSITY_LABELS[v]}
                    </button>
                  );
                })}
              </div>
            </div>

            <div className="player-slider-item" role="group" aria-label="滚动速度">
              <div className="player-slider-head">
                <span>滚动速度</span>
                <em>{appearance.speed}×</em>
              </div>
              <div className="player-micro-grid player-micro-grid--3x2">
                {DANMAKU_SPEEDS.map((v) => {
                  const active = appearance.speed === v;
                  return (
                    <button
                      key={v}
                      type="button"
                      className={active ? 'on' : ''}
                      aria-pressed={active}
                      onClick={(e) => {
                        blurOnPointerClick(e);
                        update('speed', v);
                      }}
                    >
                      {v}×
                    </button>
                  );
                })}
              </div>
            </div>

            {status === 'ready' && (
              <div className="player-slider-item" role="group" aria-label="弹幕时间偏移">
                <div className="player-slider-head">
                  <span>时间偏移</span>
                  <em>
                    {offsetSec > 0 ? '+' : ''}
                    {offsetSec} 秒
                  </em>
                </div>
                <div className="player-micro-grid">
                  <button
                    type="button"
                    disabled={offsetSec <= -120}
                    onClick={(e) => {
                      blurOnPointerClick(e);
                      onOffset(offsetSec - 0.5);
                    }}
                  >
                    −0.5
                  </button>
                  <button
                    type="button"
                    disabled={offsetSec === 0}
                    onClick={(e) => {
                      blurOnPointerClick(e);
                      onOffset(0);
                    }}
                  >
                    归零
                  </button>
                  <button
                    type="button"
                    disabled={offsetSec >= 120}
                    onClick={(e) => {
                      blurOnPointerClick(e);
                      onOffset(offsetSec + 0.5);
                    }}
                  >
                    +0.5
                  </button>
                </div>
              </div>
            )}
          </div>

          <div className="player-pop-sec">
            <div className="player-pop-kicker">
              <span>关键词屏蔽</span>
              {keywordCount > 0 && <span>{keywordCount} 条</span>}
            </div>
            <form
              className="danmaku-keyword-form"
              onSubmit={(event) => {
                event.preventDefault();
                const field = keywordInput.current;
                if (!field) return;
                const normalized = field.value.replace(/[,，]+/g, '\n');
                const blockedKeywords = cleanDanmakuKeywords(normalized);
                field.value = blockedKeywords ? blockedKeywords.split('\n').join('，') : '';
                update('blockedKeywords', blockedKeywords);
              }}
            >
              <input
                ref={keywordInput}
                type="text"
                className="player-glass-input"
                maxLength={DANMAKU_KEYWORD_LIMIT}
                defaultValue={keywordDefaultValue}
                placeholder="输入屏蔽词，逗号分隔"
                aria-label="屏蔽关键词"
              />
              <button type="submit" className="player-glass-action">
                应用
              </button>
            </form>
          </div>
        </>
      )}

      {page === 'other' && (
        <div className="player-pop-sec">
          <div className="player-pop-kicker">
            <button
              type="button"
              className="player-pop-back"
              onClick={(e) => {
                blurOnPointerClick(e);
                setPage('source');
              }}
            >
              ‹ 其他来源
            </button>
            {candidates.length > 0 && <span>{candidates.length} 项</span>}
          </div>

          {target && (
            <form
              key={target.key}
              className="danmaku-search-row"
              onSubmit={(event) => {
                event.preventDefault();
                const fields = new FormData(event.currentTarget);
                const episode = fields.get('episode');
                search(String(fields.get('title') ?? ''), episode ? Number(episode) : undefined);
              }}
            >
              <input
                name="title"
                type="search"
                className="player-glass-input"
                defaultValue={target.title}
                placeholder="搜索片名"
                aria-label="片名"
                required
                maxLength={180}
              />
              {target.kind === 'episode' && (
                <input
                  name="episode"
                  type="number"
                  min="1"
                  step="1"
                  className="player-glass-input danmaku-search-ep"
                  defaultValue={target.episodeNumber}
                  placeholder="集"
                  aria-label="集数"
                />
              )}
              <button type="submit" className="player-glass-action">
                搜索
              </button>
            </form>
          )}

          {status !== 'ready' && statusMessage && (
            <div className="player-pop-row is-muted">
              <span role="status" data-status={status}>
                {statusMessage}
              </span>
              {(metadataError || status === 'error') && (
                <button
                  type="button"
                  className="player-glass-action"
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
          )}

          {candidates.length > 0 && (
            <div className="danmaku-candidate-list" role="listbox" aria-label="匹配片源">
              {candidates.map((candidate) => {
                const isSelected = selected?.episodeId === candidate.episodeId;
                return (
                  <button
                    key={candidate.episodeId}
                    type="button"
                    className={`player-pop-row is-btn ${isSelected ? 'is-selected' : ''}`}
                    role="option"
                    aria-selected={isSelected}
                    onClick={(e) => {
                      blurOnPointerClick(e);
                      select(candidate.episodeId);
                      setPage('source');
                    }}
                  >
                    <span>
                      {candidate.animeTitle}
                      {candidate.episodeTitle && (
                        <span className="player-pop-row-sub">{candidate.episodeTitle}</span>
                      )}
                    </span>
                    {isSelected && (
                      <span className="player-pop-check" aria-hidden="true">
                        ✓
                      </span>
                    )}
                  </button>
                );
              })}
            </div>
          )}
        </div>
      )}
    </section>
  );
}
