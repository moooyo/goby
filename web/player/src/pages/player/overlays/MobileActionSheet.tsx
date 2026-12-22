import { memo, useRef, type CSSProperties } from 'react';
import { useModalFocusTrap } from '@goby/shared/modalFocusTrap';
import { formatTimestampMs } from '../../../lib/format.ts';
import { formatSubtitleOffsetMs, type SubtitleStyle } from '../../../lib/preferences.ts';
import { VIDEO_FIT_MODES } from '../../../lib/videoFit.ts';
import { shallowEqual, usePlayerController, usePlayerSelector } from '../playerContext.tsx';
import {
  formatAudioOptionParts,
  formatAudioShortLabel,
  formatQualityOptionParts,
  formatSubtitleOptionParts,
  formatVideoFitLabelZh,
} from '../playerLabels.ts';
import { usePlayerHud, usePlayerUI } from '../playerUIContext.tsx';
import { blurOnPointerClick, type PanelAnchor } from '../types.ts';

const SPEED_GRID_OPTIONS = [0.5, 0.75, 1, 1.25, 1.5, 2] as const;

const SUBTITLE_STYLE_OPTIONS: readonly { value: SubtitleStyle; label: string }[] = [
  { value: 'shadow', label: '阴影' },
  { value: 'outline', label: '描边' },
  { value: 'background', label: '底框' },
];

function formatSubtitleStyleLabel(style: SubtitleStyle): string {
  return SUBTITLE_STYLE_OPTIONS.find((opt) => opt.value === style)?.label ?? '阴影';
}

function buildAnchorStyle(anchor: PanelAnchor | null): CSSProperties | undefined {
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

const ChaptersPanelBody = memo(function ChaptersPanelBody() {
  const { chapters, onSelectChapter, onSetActivePanel } = usePlayerUI();
  const { activeChapter } = usePlayerHud();

  return (
    <div className="player-pop-sec">
      <div className="player-pop-kicker">
        <button
          type="button"
          className="player-pop-back"
          onClick={(e) => {
            blurOnPointerClick(e);
            onSetActivePanel('more');
          }}
        >
          ‹ 章节
        </button>
        <span>{chapters.length} 章</span>
      </div>
      <div role="listbox" aria-label="章节">
        {chapters.map((ch, idx) => {
          const active = activeChapter?.start_ms === ch.start_ms;
          return (
            <button
              key={`${ch.start_ms}-${idx}`}
              type="button"
              className={`player-pop-row is-btn ${active ? 'is-selected' : ''}`}
              role="option"
              aria-selected={active}
              onClick={(e) => {
                blurOnPointerClick(e);
                onSelectChapter(ch.start_ms);
                onSetActivePanel(null);
              }}
            >
              <span>
                {ch.title || `第 ${idx + 1} 章`}
                <span className="player-pop-row-sub">{formatTimestampMs(ch.start_ms)}</span>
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
    </div>
  );
});

export const MobileActionSheet = memo(function MobileActionSheet() {
  const controller = usePlayerController();
  const ui = usePlayerUI();
  const panelRef = useRef<HTMLDivElement>(null);

  const isHandledPanel = ui.activePanel !== null && ui.activePanel !== 'danmaku';

  useModalFocusTrap({ active: isHandledPanel, containerRef: panelRef, initialFocusRef: panelRef });

  const {
    item,
    session,
    selectedAudioIdx,
    selectedSubIdx,
    secondarySubIdx,
    subtitleOffsetMs,
    playbackRate,
    isPip,
  } = usePlayerSelector(
    (s) => ({
      item: s.item?.id === ui.itemId ? s.item : null,
      session: s.session?.item_id === ui.itemId ? s.session : null,
      selectedAudioIdx: s.selectedAudioIdx,
      selectedSubIdx: s.selectedSubIdx,
      secondarySubIdx: s.secondarySubIdx,
      subtitleOffsetMs: s.subtitleOffsetMs,
      playbackRate: s.playbackRate,
      isPip: s.isPip,
    }),
    shallowEqual,
  );

  if (!isHandledPanel) return null;

  const closePanel = () => ui.onSetActivePanel(null);
  const currentAudioIdx = selectedAudioIdx ?? session?.selected_audio_idx;
  const activeAudioTrack = session?.audio_tracks.find((track) => track.index === currentAudioIdx);
  const audioSummary = formatAudioShortLabel(activeAudioTrack);
  const activeQuality = ui.qualityOptions.find((option) => option.id === ui.activeQualityOptionId);
  const qualitySummary = activeQuality?.height
    ? activeQuality.height >= 2160
      ? '4K'
      : `${activeQuality.height}p`
    : session?.tier === 'window_transcode'
      ? '自动'
      : '原画';
  const canTuneSubtitle =
    session !== null &&
    (selectedSubIdx >= 0 || ui.hasLocalSubtitle) &&
    session.subtitle_delivery !== 'burn_in';
  const isTranscodeAuto = session?.tier === 'window_transcode';
  const deliveryLabel =
    session?.tier === 'direct_play'
      ? '原画直连'
      : session?.tier === 'window_transcode'
        ? '转码播放'
        : '原画直连';

  const subtitleCount = (session?.subtitle_tracks.length ?? 0) + (ui.hasLocalSubtitle ? 1 : 0);

  let panelTitle = '更多设置';
  if (ui.activePanel === 'subtitles') panelTitle = '字幕';
  else if (ui.activePanel === 'subtitle-tune') panelTitle = '字幕样式与同步';
  else if (ui.activePanel === 'audio') panelTitle = '音轨';
  else if (ui.activePanel === 'speed') panelTitle = '播放速度';
  else if (ui.activePanel === 'quality') panelTitle = '画质';
  else if (ui.activePanel === 'chapters') panelTitle = '章节';

  const isNarrow = ui.activePanel === 'quality' || ui.activePanel === 'speed';
  const edgeClass =
    ui.layoutMode === 'desktop'
      ? ui.panelAnchor?.edge === 'bottom'
        ? 'player-panel--from-bottom'
        : 'player-panel--from-top'
      : ui.layoutMode === 'landscape'
        ? 'player-panel--drawer'
        : 'player-panel--sheet';

  return (
    <div
      ref={panelRef}
      tabIndex={-1}
      className={`player-panel ${edgeClass} ${isNarrow ? 'player-panel--narrow' : ''}`}
      style={ui.layoutMode === 'desktop' ? buildAnchorStyle(ui.panelAnchor) : undefined}
      role="dialog"
      aria-modal="true"
      aria-label={panelTitle}
      data-testid={`player-panel-${ui.activePanel}`}
      onClick={(e) => e.stopPropagation()}
      onPointerDown={(e) => e.stopPropagation()}
    >
      {ui.layoutMode === 'portrait' && <div className="player-panel-grab" aria-hidden="true" />}
      {ui.activePanel === 'subtitles' && (
        <>
          <div className="player-pop-sec">
            <div className="player-pop-kicker">
              <span>字幕</span>
              <span>{subtitleCount} 轨</span>
            </div>
            <div role="listbox" aria-label="字幕">
              <button
                type="button"
                className={`player-pop-row is-btn ${selectedSubIdx < 0 && !ui.hasLocalSubtitle ? 'is-selected' : ''}`}
                role="option"
                aria-selected={selectedSubIdx < 0 && !ui.hasLocalSubtitle}
                onClick={(e) => {
                  blurOnPointerClick(e);
                  ui.onSubtitleChange(-1);
                  closePanel();
                }}
              >
                <span>关闭</span>
                {selectedSubIdx < 0 && !ui.hasLocalSubtitle && (
                  <span className="player-pop-check" aria-hidden="true">
                    ✓
                  </span>
                )}
              </button>

              {ui.hasLocalSubtitle && (
                <button
                  type="button"
                  className="player-pop-row is-btn is-selected"
                  role="option"
                  aria-selected={true}
                  onClick={(e) => {
                    blurOnPointerClick(e);
                    closePanel();
                  }}
                >
                  <span>
                    {ui.localSubtitleLabel ?? '本地字幕'}
                    <span className="player-pop-row-sub">本地载入</span>
                  </span>
                  <span className="player-pop-check" aria-hidden="true">
                    ✓
                  </span>
                </button>
              )}

              {session?.subtitle_tracks.map((track) => {
                const { title, detail } = formatSubtitleOptionParts(track);
                const active = !ui.hasLocalSubtitle && selectedSubIdx === track.index;
                return (
                  <button
                    key={track.index}
                    type="button"
                    className={`player-pop-row is-btn ${active ? 'is-selected' : ''}`}
                    role="option"
                    aria-selected={active}
                    onClick={(e) => {
                      blurOnPointerClick(e);
                      ui.onSubtitleChange(track.index);
                      closePanel();
                    }}
                  >
                    <span>
                      {title}
                      {detail && <span className="player-pop-row-sub">{detail}</span>}
                    </span>
                    {active && (
                      <span className="player-pop-check" aria-hidden="true">
                        ✓
                      </span>
                    )}
                  </button>
                );
              })}

              {(!session || session.subtitle_tracks.length === 0) && !ui.hasLocalSubtitle && (
                <div className="player-pop-row is-muted">
                  <span>此片源没有可用字幕</span>
                </div>
              )}
            </div>
          </div>

          <div className="player-pop-sec player-pop-sec--compact">
            {canTuneSubtitle && (
              <button
                type="button"
                className="player-pop-row is-btn"
                data-testid="open-subtitle-tune-btn"
                onClick={(e) => {
                  blurOnPointerClick(e);
                  ui.onSetActivePanel('subtitle-tune');
                }}
              >
                <span>字幕样式与同步</span>
                <span className="player-pop-val">
                  {subtitleOffsetMs !== 0
                    ? formatSubtitleOffsetMs(subtitleOffsetMs)
                    : formatSubtitleStyleLabel(ui.subStyle)}{' '}
                  ›
                </span>
              </button>
            )}

            {ui.secondarySubCandidates.length > 0 && (
              <button
                type="button"
                className="player-pop-row is-btn"
                data-testid="open-dual-subtitle-btn"
                onClick={(e) => {
                  blurOnPointerClick(e);
                  ui.onSetActivePanel('subtitle-tune');
                }}
              >
                <span>双语副字幕</span>
                <span className="player-pop-val">
                  {secondarySubIdx >= 0
                    ? formatSubtitleOptionParts(
                        ui.secondarySubCandidates.find((t) => t.index === secondarySubIdx) ??
                          ui.secondarySubCandidates[0]!,
                      ).title
                    : '关闭'}{' '}
                  ›
                </span>
              </button>
            )}

            <button
              type="button"
              className="player-pop-row is-btn"
              onClick={(e) => {
                blurOnPointerClick(e);
                closePanel();
                ui.onPickLocalSubtitle();
              }}
            >
              <span>载入本地字幕</span>
              <span className="player-pop-val">.srt .ass .vtt ›</span>
            </button>

            {ui.hasLocalSubtitle && (
              <button
                type="button"
                className="player-pop-row is-btn"
                onClick={(e) => {
                  blurOnPointerClick(e);
                  ui.onClearLocalSubtitle();
                }}
              >
                <span>清除本地字幕</span>
              </button>
            )}
          </div>
        </>
      )}

      {ui.activePanel === 'subtitle-tune' && (
        <>
          <div className="player-pop-sec">
            <div className="player-pop-kicker">
              <button
                type="button"
                className="player-pop-back"
                onClick={(e) => {
                  blurOnPointerClick(e);
                  ui.onSetActivePanel(ui.subtitleTuneReturnPanel);
                }}
              >
                ‹ 字幕样式与同步
              </button>
            </div>

            <div className="player-slider-item" role="group" aria-label="时间轴同步">
              <div className="player-slider-head">
                <span>时间轴同步</span>
                <em>{formatSubtitleOffsetMs(subtitleOffsetMs)}</em>
              </div>
              <div className="player-micro-grid player-micro-grid--5">
                <button type="button" onClick={() => controller.adjustSubtitleOffsetMs(-500)}>
                  -500
                </button>
                <button type="button" onClick={() => controller.adjustSubtitleOffsetMs(-100)}>
                  -100
                </button>
                <button type="button" onClick={controller.resetSubtitleOffsetMs}>
                  归零
                </button>
                <button type="button" onClick={() => controller.adjustSubtitleOffsetMs(100)}>
                  +100
                </button>
                <button type="button" onClick={() => controller.adjustSubtitleOffsetMs(500)}>
                  +500
                </button>
              </div>
            </div>

            {ui.canUpdatePrefs && (
              <>
                <div className="player-slider-item" role="group" aria-label="样式">
                  <div className="player-slider-head">
                    <span>样式</span>
                    <em>{formatSubtitleStyleLabel(ui.subStyle)}</em>
                  </div>
                  <div className="player-micro-grid">
                    {SUBTITLE_STYLE_OPTIONS.map((opt) => {
                      const active = ui.subStyle === opt.value;
                      return (
                        <button
                          key={opt.value}
                          type="button"
                          className={active ? 'on' : ''}
                          aria-pressed={active}
                          onClick={(e) => {
                            blurOnPointerClick(e);
                            ui.onSubStyleChange(opt.value);
                          }}
                        >
                          {opt.label}
                        </button>
                      );
                    })}
                  </div>
                </div>

                <label className="player-slider-item">
                  <span className="player-slider-head">
                    <span>字号</span>
                    <em>{Math.round(ui.subFontScale * 100)}%</em>
                  </span>
                  <input
                    type="range"
                    className="player-glass-range"
                    aria-label="字号"
                    min={0.75}
                    max={1.75}
                    step={0.05}
                    value={ui.subFontScale}
                    onChange={(e) => ui.onSubFontScaleChange(Number(e.target.value))}
                  />
                </label>

                <label className="player-slider-item">
                  <span className="player-slider-head">
                    <span>背景不透明度</span>
                    <em>{Math.round(ui.subBgOpacity * 100)}%</em>
                  </span>
                  <input
                    type="range"
                    className="player-glass-range"
                    aria-label="背景不透明度"
                    min={0}
                    max={1}
                    step={0.05}
                    value={ui.subBgOpacity}
                    onChange={(e) => ui.onSubBgOpacityChange(Number(e.target.value))}
                  />
                </label>

                <label className="player-slider-item">
                  <span className="player-slider-head">
                    <span>底部位置</span>
                    <em>{ui.subBottomOffset}%</em>
                  </span>
                  <input
                    type="range"
                    className="player-glass-range"
                    aria-label="底部位置"
                    min={0}
                    max={16}
                    step={1}
                    value={ui.subBottomOffset}
                    onChange={(e) => ui.onSubBottomOffsetChange(Number(e.target.value))}
                  />
                </label>

                <label className="player-slider-item">
                  <span className="player-slider-head">
                    <span>HDR 亮度</span>
                    <em>{Math.round(ui.subBrightness * 100)}%</em>
                  </span>
                  <input
                    type="range"
                    className="player-glass-range"
                    aria-label="HDR 亮度"
                    min={0.5}
                    max={1}
                    step={0.05}
                    value={ui.subBrightness}
                    onChange={(e) => ui.onSubBrightnessChange(Number(e.target.value))}
                  />
                </label>
              </>
            )}
          </div>

          {ui.secondarySubCandidates.length > 0 && (
            <div className="player-pop-sec">
              <div className="player-pop-kicker">
                <span>双语副字幕</span>
              </div>
              <div className="subtitle-tune-dual-list" role="listbox" aria-label="双语副字幕">
                <button
                  type="button"
                  className={`player-pop-row is-btn ${secondarySubIdx < 0 ? 'is-selected' : ''}`}
                  role="option"
                  aria-selected={secondarySubIdx < 0}
                  onClick={(e) => {
                    blurOnPointerClick(e);
                    controller.setSecondarySubtitleTrack(-1);
                  }}
                >
                  <span>关闭</span>
                  {secondarySubIdx < 0 && (
                    <span className="player-pop-check" aria-hidden="true">
                      ✓
                    </span>
                  )}
                </button>
                {ui.secondarySubCandidates.map((track) => {
                  const { title, detail } = formatSubtitleOptionParts(track);
                  const active = secondarySubIdx === track.index;
                  return (
                    <button
                      key={track.index}
                      type="button"
                      className={`player-pop-row is-btn ${active ? 'is-selected' : ''}`}
                      role="option"
                      aria-selected={active}
                      onClick={(e) => {
                        blurOnPointerClick(e);
                        controller.setSecondarySubtitleTrack(track.index);
                      }}
                    >
                      <span>
                        {title}
                        {detail && <span className="player-pop-row-sub">{detail}</span>}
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
            </div>
          )}
        </>
      )}

      {ui.activePanel === 'audio' && (
        <>
          <div className="player-pop-sec">
            <div className="player-pop-kicker">
              <span>音轨</span>
              <span>{session?.audio_tracks.length ?? 0} 轨</span>
            </div>
            <div role="listbox" aria-label="音轨">
              {session?.audio_tracks.map((track) => {
                const { title, detail } = formatAudioOptionParts(track);
                const active = currentAudioIdx === track.index;
                return (
                  <button
                    key={track.index}
                    type="button"
                    className={`player-pop-row is-btn ${active ? 'is-selected' : ''}`}
                    role="option"
                    aria-selected={active}
                    onClick={(e) => {
                      blurOnPointerClick(e);
                      ui.onAudioChange(track.index);
                      closePanel();
                    }}
                  >
                    <span>
                      {title}
                      {detail && <span className="player-pop-row-sub">{detail}</span>}
                    </span>
                    {active && (
                      <span className="player-pop-check" aria-hidden="true">
                        ✓
                      </span>
                    )}
                  </button>
                );
              })}
              {(!session || session.audio_tracks.length === 0) && (
                <div className="player-pop-row is-muted">
                  <span>此片源没有可用音轨</span>
                </div>
              )}
            </div>
          </div>

          <div className="player-pop-sec player-pop-sec--compact">
            <button
              type="button"
              role="switch"
              aria-checked={ui.nightAudioActive}
              className="player-pop-row"
              onClick={(e) => {
                blurOnPointerClick(e);
                ui.onToggleNightAudio();
              }}
            >
              <span>夜间音效</span>
              <span
                className={`player-mini-sw ${ui.nightAudioActive ? 'on' : ''}`}
                aria-hidden="true"
              >
                <i />
              </span>
            </button>
          </div>
        </>
      )}

      {ui.activePanel === 'quality' && (
        <div className="player-pop-sec">
          <div className="player-pop-kicker">
            <span>画质</span>
            <span>{deliveryLabel}</span>
          </div>
          <div role="listbox" aria-label="画质">
            {ui.qualityOptions.map((opt) => {
              const { title, detail } = formatQualityOptionParts(opt, isTranscodeAuto);
              const active = opt.id === ui.activeQualityOptionId;
              return (
                <button
                  key={opt.id}
                  type="button"
                  className={`player-pop-row is-btn ${active ? 'is-selected' : ''}`}
                  role="option"
                  aria-selected={active}
                  onClick={(e) => {
                    blurOnPointerClick(e);
                    ui.onQualityChange(opt.id);
                    closePanel();
                  }}
                >
                  <span>
                    {title}
                    {detail && <span className="player-pop-row-sub">{detail}</span>}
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
        </div>
      )}

      {ui.activePanel === 'speed' && (
        <div className="player-pop-sec">
          <div className="player-pop-kicker">
            <span>播放速度</span>
            <span>{playbackRate}×</span>
          </div>
          <div className="player-micro-grid player-micro-grid--3x2" role="listbox" aria-label="播放速度">
            {SPEED_GRID_OPTIONS.map((rate) => {
              const active = Math.abs(playbackRate - rate) < 0.01;
              return (
                <button
                  key={rate}
                  type="button"
                  className={active ? 'on' : ''}
                  role="option"
                  aria-selected={active}
                  onClick={(e) => {
                    blurOnPointerClick(e);
                    ui.onPlaybackRateChange(rate);
                    closePanel();
                  }}
                >
                  {rate}×
                </button>
              );
            })}
          </div>
        </div>
      )}

      {ui.activePanel === 'chapters' && <ChaptersPanelBody />}

      {ui.activePanel === 'more' && (
        <>
          <div className="player-pop-sec">
            <div className="player-pop-kicker">
              <span>更多设置</span>
            </div>

            <div className="player-slider-item" role="group" aria-label="画面比例">
              <div className="player-slider-head">
                <span>画面比例</span>
              </div>
              <div className="player-micro-grid">
                {VIDEO_FIT_MODES.map((mode) => {
                  const active = ui.videoFit === mode;
                  return (
                    <button
                      key={mode}
                      type="button"
                      className={active ? 'on' : ''}
                      aria-pressed={active}
                      onClick={(e) => {
                        blurOnPointerClick(e);
                        ui.onSetVideoFit(mode);
                      }}
                    >
                      {formatVideoFitLabelZh(mode)}
                    </button>
                  );
                })}
              </div>
            </div>

            <button
              type="button"
              role="switch"
              aria-checked={ui.ambientLightEnabled}
              className="player-pop-row"
              data-testid="more-ambient-light-switch"
              onClick={(e) => {
                blurOnPointerClick(e);
                ui.onToggleAmbientLight();
              }}
            >
              <span>
                环境光
                <span className="player-pop-row-inline-sub">用画面颜色填充黑边</span>
              </span>
              <span
                className={`player-mini-sw ${ui.ambientLightEnabled ? 'on' : ''}`}
                aria-hidden="true"
              >
                <i />
              </span>
            </button>

            <button
              type="button"
              role="switch"
              aria-checked={ui.nightAudioActive}
              className="player-pop-row"
              onClick={(e) => {
                blurOnPointerClick(e);
                ui.onToggleNightAudio();
              }}
            >
              <span>夜间音效</span>
              <span
                className={`player-mini-sw ${ui.nightAudioActive ? 'on' : ''}`}
                aria-hidden="true"
              >
                <i />
              </span>
            </button>
          </div>

          {ui.layoutMode !== 'desktop' && (
            <div className="player-pop-sec player-pop-sec--compact">
              {session && session.audio_tracks.length > 0 && (
                <button
                  type="button"
                  className="player-pop-row is-btn"
                  data-testid="more-audio-btn"
                  onClick={(e) => {
                    blurOnPointerClick(e);
                    ui.onSetActivePanel('audio');
                  }}
                >
                  <span>音轨</span>
                  <span className="player-pop-val">{audioSummary} ›</span>
                </button>
              )}

              {ui.qualityOptions.length > 0 && (
                <button
                  type="button"
                  className="player-pop-row is-btn"
                  data-testid="more-quality-btn"
                  onClick={(e) => {
                    blurOnPointerClick(e);
                    ui.onSetActivePanel('quality');
                  }}
                >
                  <span>画质</span>
                  <span className="player-pop-val">{qualitySummary} ›</span>
                </button>
              )}

              <button
                type="button"
                className="player-pop-row is-btn"
                data-testid="more-speed-btn"
                onClick={(e) => {
                  blurOnPointerClick(e);
                  ui.onSetActivePanel('speed');
                }}
              >
                <span>播放速度</span>
                <span className="player-pop-val">{playbackRate}× ›</span>
              </button>
            </div>
          )}

          <div className="player-pop-sec player-pop-sec--compact">
            {ui.pipSupported && (
              <button
                type="button"
                className="player-pop-row is-btn"
                onClick={(e) => {
                  blurOnPointerClick(e);
                  ui.onTogglePip();
                  closePanel();
                }}
              >
                <span>{isPip ? '退出画中画' : '画中画'}</span>
                <span className="player-pop-val">
                  {isPip ? '✓' : <kbd className="player-pop-key">P</kbd>}
                </span>
              </button>
            )}

            <button
              type="button"
              className="player-pop-row is-btn"
              onClick={(e) => {
                blurOnPointerClick(e);
                ui.onToggleStats();
                closePanel();
              }}
            >
              <span>播放信息</span>
              <span className="player-pop-val">
                {ui.showStats ? '✓' : <kbd className="player-pop-key">I</kbd>}
              </span>
            </button>

            {ui.layoutMode !== 'portrait' && (
              <button
                type="button"
                className="player-pop-row is-btn"
                onClick={(e) => {
                  blurOnPointerClick(e);
                  closePanel();
                  ui.onToggleShortcuts();
                }}
              >
                <span>键盘快捷键</span>
                <span className="player-pop-val">
                  <kbd className="player-pop-key">?</kbd>
                </span>
              </button>
            )}
          </div>

          <div className="player-pop-sec player-pop-sec--compact">
            {item && (
              <>
                <button
                  type="button"
                  className="player-pop-row is-btn"
                  aria-pressed={item.user_state.watched}
                  onClick={(e) => {
                    blurOnPointerClick(e);
                    ui.onToggleWatched();
                  }}
                >
                  <span>{item.user_state.watched ? '已看' : '标记为已看'}</span>
                  {item.user_state.watched && (
                    <span className="player-pop-check" aria-hidden="true">
                      ✓
                    </span>
                  )}
                </button>
                <button
                  type="button"
                  className="player-pop-row is-btn"
                  aria-pressed={item.user_state.favorite}
                  onClick={(e) => {
                    blurOnPointerClick(e);
                    ui.onToggleFavorite();
                  }}
                >
                  <span>{item.user_state.favorite ? '已收藏' : '收藏'}</span>
                  {item.user_state.favorite && (
                    <span className="player-pop-check" aria-hidden="true">
                      ✓
                    </span>
                  )}
                </button>
              </>
            )}

            {ui.chapters.length > 0 && (
              <button
                type="button"
                className="player-pop-row is-btn"
                onClick={(e) => {
                  blurOnPointerClick(e);
                  ui.onSetActivePanel('chapters');
                }}
              >
                <span>章节</span>
                <span className="player-pop-val">{ui.chapters.length} 章 ›</span>
              </button>
            )}
          </div>
        </>
      )}
    </div>
  );
});
