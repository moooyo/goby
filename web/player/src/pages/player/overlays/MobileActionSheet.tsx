import { memo, useRef, type CSSProperties } from 'react';
import { useModalFocusTrap } from '@goby/shared/modalFocusTrap';
import { formatTimestampMs } from '../../../lib/format.ts';
import { formatSubtitleOffsetMs, type SubtitleStyle } from '../../../lib/preferences.ts';
import { PLAYBACK_SPEED_OPTIONS } from '../../../lib/upNext.ts';
import { Icon } from '../../../components/Icons';
import { shallowEqual, usePlayerController, usePlayerSelector } from '../playerContext.tsx';
import {
  formatAudioOptionParts,
  formatAudioShortLabel,
  formatQualityOptionParts,
  formatSubtitleOptionParts,
} from '../playerLabels.ts';
import { usePlayerHud, usePlayerUI } from '../playerUIContext.tsx';
import { blurOnPointerClick } from '../types.ts';

const SUBTITLE_STYLE_OPTIONS: readonly { value: SubtitleStyle; label: string }[] = [
  { value: 'shadow', label: '阴影' },
  { value: 'outline', label: '描边' },
  { value: 'background', label: '底框' },
];

function PanelHeading({
  title,
  onBack,
  onClose,
}: {
  title: string;
  onBack?: () => void;
  onClose: () => void;
}) {
  return (
    <div className="player-panel-heading">
      <span className="player-panel-heading__title">
        {onBack && (
          <button
            type="button"
            className="player-icon player-panel-heading__back"
            aria-label="返回上一级"
            title="返回"
            onClick={(e) => {
              blurOnPointerClick(e);
              onBack();
            }}
          >
            <Icon name="back" size={14} />
          </button>
        )}
        <span>{title}</span>
      </span>
      <button
        type="button"
        className="player-icon"
        aria-label="关闭"
        title="关闭"
        onClick={(e) => {
          blurOnPointerClick(e);
          onClose();
        }}
      >
        <Icon name="close" size={14} />
      </button>
    </div>
  );
}

const ChaptersPanelBody = memo(function ChaptersPanelBody() {
  const { chapters, onSelectChapter, onSetActivePanel } = usePlayerUI();
  const { activeChapter } = usePlayerHud();

  return (
    <div className="player-panel-options" role="listbox" aria-label="章节">
      {chapters.map((ch, idx) => {
        const active = activeChapter?.start_ms === ch.start_ms;
        return (
          <button
            key={`${ch.start_ms}-${idx}`}
            type="button"
            className="player-option"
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
              <small>{formatTimestampMs(ch.start_ms)}</small>
            </span>
            {active && <Icon name="check" size={18} />}
          </button>
        );
      })}
    </div>
  );
});

export const MobileActionSheet = memo(function MobileActionSheet() {
  const controller = usePlayerController();
  const ui = usePlayerUI();
  const panelRef = useRef<HTMLDivElement>(null);

  const isHandledPanel =
    ui.activePanel !== null && ui.activePanel !== 'danmaku';

  useModalFocusTrap({ active: isHandledPanel, containerRef: panelRef });

  const {
    item,
    session,
    nextEpisode,
    selectedAudioIdx,
    selectedSubIdx,
    secondarySubIdx,
    subtitleOffsetMs,
    playbackRate,
    volume,
    muted,
    isPip,
  } = usePlayerSelector(
    (s) => ({
      item: s.item?.id === ui.itemId ? s.item : null,
      session: s.session?.item_id === ui.itemId ? s.session : null,
      nextEpisode: s.nextEpisode,
      selectedAudioIdx: s.selectedAudioIdx,
      selectedSubIdx: s.selectedSubIdx,
      secondarySubIdx: s.secondarySubIdx,
      subtitleOffsetMs: s.subtitleOffsetMs,
      playbackRate: s.playbackRate,
      volume: s.volume,
      muted: s.muted,
      isPip: s.isPip,
    }),
    shallowEqual,
  );

  if (!isHandledPanel) return null;

  const closePanel = () => ui.onSetActivePanel(null);
  const currentAudioIdx = selectedAudioIdx ?? session?.selected_audio_idx;
  const activeAudioTrack = session?.audio_tracks.find((t) => t.index === currentAudioIdx);
  const audioShort = formatAudioShortLabel(activeAudioTrack);
  const canTuneSubtitle =
    session !== null &&
    (selectedSubIdx >= 0 || ui.hasLocalSubtitle) &&
    session.subtitle_delivery !== 'burn_in';
  const isTranscodeAuto = session?.tier === 'window_transcode';

  let panelTitle = '播放设置';
  if (ui.activePanel === 'subtitles') panelTitle = '字幕';
  else if (ui.activePanel === 'subtitle-tune') panelTitle = '字幕同步与样式';
  else if (ui.activePanel === 'audio') panelTitle = '音轨';
  else if (ui.activePanel === 'speed') panelTitle = '播放速度';
  else if (ui.activePanel === 'quality') panelTitle = '画质';
  else if (ui.activePanel === 'chapters') panelTitle = '章节';

  return (
    <div
      ref={panelRef}
      tabIndex={-1}
      className={`player-panel ${ui.activePanel === 'subtitle-tune' ? 'player-panel--wide' : ''}`}
      role="dialog"
      aria-modal="true"
      aria-label={panelTitle}
      data-testid={`player-panel-${ui.activePanel}`}
      onClick={(e) => e.stopPropagation()}
      onPointerDown={(e) => e.stopPropagation()}
    >
      <PanelHeading
        title={panelTitle}
        onBack={
          ui.activePanel === 'subtitle-tune'
            ? () => ui.onSetActivePanel('subtitles')
            : ui.activePanel === 'chapters'
              ? () => ui.onSetActivePanel('more')
              : undefined
        }
        onClose={closePanel}
      />

      {ui.activePanel === 'subtitles' && (
        <div className="player-panel-options" role="listbox" aria-label="字幕">
          <button
            type="button"
            className="player-option"
            role="option"
            aria-selected={selectedSubIdx < 0 && !ui.hasLocalSubtitle}
            onClick={(e) => {
              blurOnPointerClick(e);
              ui.onSubtitleChange(-1);
              closePanel();
            }}
          >
            <span>关闭字幕</span>
            {selectedSubIdx < 0 && !ui.hasLocalSubtitle && <Icon name="check" size={18} />}
          </button>

          {ui.hasLocalSubtitle && (
            <button
              type="button"
              className="player-option"
              role="option"
              aria-selected={true}
              onClick={(e) => {
                blurOnPointerClick(e);
                closePanel();
              }}
            >
              <span>
                {ui.localSubtitleLabel ?? '本地字幕'}
                <small>本地载入</small>
              </span>
              <Icon name="check" size={18} />
            </button>
          )}

          {session?.subtitle_tracks.map((track) => {
            const { title, detail } = formatSubtitleOptionParts(track);
            const active = !ui.hasLocalSubtitle && selectedSubIdx === track.index;
            return (
              <button
                key={track.index}
                type="button"
                className="player-option"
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
                  {detail && <small>{detail}</small>}
                </span>
                {active && <Icon name="check" size={18} />}
              </button>
            );
          })}

          {(!session || session.subtitle_tracks.length === 0) && !ui.hasLocalSubtitle && (
            <p className="player-panel-note">此片源没有可用字幕。</p>
          )}

          <div className="player-panel-divider" />

          {canTuneSubtitle && (
            <button
              type="button"
              className="player-option player-option--nav"
              data-testid="open-subtitle-tune-btn"
              onClick={(e) => {
                blurOnPointerClick(e);
                ui.onSetActivePanel('subtitle-tune');
              }}
            >
              <span>
                同步与样式
                <small>
                  {subtitleOffsetMs === 0
                    ? '字号、样式与时间轴'
                    : `当前偏移 ${formatSubtitleOffsetMs(subtitleOffsetMs)}`}
                </small>
              </span>
              <Icon name="chevronRight" size={16} />
            </button>
          )}

          <button
            type="button"
            className="player-option player-option--nav"
            onClick={(e) => {
              blurOnPointerClick(e);
              closePanel();
              ui.onPickLocalSubtitle();
            }}
          >
            <span>
              载入本地字幕
              <small>.srt / .vtt / .ass / .sup</small>
            </span>
            <Icon name="chevronRight" size={16} />
          </button>

          {ui.hasLocalSubtitle && (
            <button
              type="button"
              className="player-option"
              onClick={(e) => {
                blurOnPointerClick(e);
                ui.onClearLocalSubtitle();
              }}
            >
              <span>清除本地字幕</span>
            </button>
          )}
        </div>
      )}

      {ui.activePanel === 'subtitle-tune' && (
        <div className="player-panel-options subtitle-tune-body">
          <div className="subtitle-tune-section">
            <div className="subtitle-tune-row-head">
              <span>时间轴同步</span>
              <strong className="subtitle-tune-value">{formatSubtitleOffsetMs(subtitleOffsetMs)}</strong>
            </div>
            <div className="subtitle-tune-offsets">
              <button type="button" onClick={() => controller.adjustSubtitleOffsetMs(-500)}>-500</button>
              <button type="button" onClick={() => controller.adjustSubtitleOffsetMs(-100)}>-100</button>
              <button type="button" onClick={controller.resetSubtitleOffsetMs}>归零</button>
              <button type="button" onClick={() => controller.adjustSubtitleOffsetMs(100)}>+100</button>
              <button type="button" onClick={() => controller.adjustSubtitleOffsetMs(500)}>+500</button>
            </div>
          </div>

          {ui.canUpdatePrefs && (
            <div className="subtitle-tune-section">
              <div className="subtitle-tune-style-row" role="group" aria-label="样式">
                <span>样式</span>
                <div className="danmaku-segmented">
                  {SUBTITLE_STYLE_OPTIONS.map((opt) => {
                    const active = ui.subStyle === opt.value;
                    return (
                      <button
                        key={opt.value}
                        type="button"
                        className={`danmaku-segmented__btn ${active ? 'is-active' : ''}`}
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

              <label className="subtitle-tune-slider">
                <span>
                  字号 <em>{Math.round(ui.subFontScale * 100)}%</em>
                </span>
                <input
                  type="range"
                  aria-label="字号"
                  min={0.75}
                  max={1.75}
                  step={0.05}
                  value={ui.subFontScale}
                  onChange={(e) => ui.onSubFontScaleChange(Number(e.target.value))}
                />
              </label>

              <label className="subtitle-tune-slider">
                <span>
                  背景不透明度 <em>{Math.round(ui.subBgOpacity * 100)}%</em>
                </span>
                <input
                  type="range"
                  aria-label="背景不透明度"
                  min={0}
                  max={1}
                  step={0.05}
                  value={ui.subBgOpacity}
                  onChange={(e) => ui.onSubBgOpacityChange(Number(e.target.value))}
                />
              </label>

              <label className="subtitle-tune-slider">
                <span>
                  底部位置 <em>{ui.subBottomOffset}%</em>
                </span>
                <input
                  type="range"
                  aria-label="底部位置"
                  min={0}
                  max={16}
                  step={1}
                  value={ui.subBottomOffset}
                  onChange={(e) => ui.onSubBottomOffsetChange(Number(e.target.value))}
                />
              </label>

              <label className="subtitle-tune-slider">
                <span>
                  HDR 亮度 <em>{Math.round(ui.subBrightness * 100)}%</em>
                </span>
                <input
                  type="range"
                  aria-label="HDR 亮度"
                  min={0.5}
                  max={1}
                  step={0.05}
                  value={ui.subBrightness}
                  onChange={(e) => ui.onSubBrightnessChange(Number(e.target.value))}
                />
              </label>
            </div>
          )}

          {ui.secondarySubCandidates.length > 0 && (
            <div className="subtitle-tune-section">
              <div className="subtitle-tune-row-head">
                <span>双语副字幕</span>
              </div>
              <div className="subtitle-tune-dual-list" role="listbox" aria-label="双语副字幕">
                <button
                  type="button"
                  className="player-option"
                  role="option"
                  aria-selected={secondarySubIdx < 0}
                  onClick={(e) => {
                    blurOnPointerClick(e);
                    controller.setSecondarySubtitleTrack(-1);
                  }}
                >
                  <span>关闭</span>
                  {secondarySubIdx < 0 && <Icon name="check" size={18} />}
                </button>
                {ui.secondarySubCandidates.map((track) => {
                  const { title, detail } = formatSubtitleOptionParts(track);
                  const active = secondarySubIdx === track.index;
                  return (
                    <button
                      key={track.index}
                      type="button"
                      className="player-option"
                      role="option"
                      aria-selected={active}
                      onClick={(e) => {
                        blurOnPointerClick(e);
                        controller.setSecondarySubtitleTrack(track.index);
                      }}
                    >
                      <span>
                        {title}
                        {detail && <small>{detail}</small>}
                      </span>
                      {active && <Icon name="check" size={18} />}
                    </button>
                  );
                })}
              </div>
            </div>
          )}
        </div>
      )}

      {ui.activePanel === 'audio' && (
        <div className="player-panel-options" role="listbox" aria-label="音轨">
          {session?.audio_tracks.map((track) => {
            const { title, detail } = formatAudioOptionParts(track);
            const active = currentAudioIdx === track.index;
            return (
              <button
                key={track.index}
                type="button"
                className="player-option"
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
                  {detail && <small>{detail}</small>}
                </span>
                {active && <Icon name="check" size={18} />}
              </button>
            );
          })}
          {(!session || session.audio_tracks.length === 0) && (
            <p className="player-panel-note">此片源没有可用音轨。</p>
          )}
        </div>
      )}

      {ui.activePanel === 'speed' && (
        <div className="player-panel-options" role="listbox" aria-label="播放速度">
          {PLAYBACK_SPEED_OPTIONS.map((rate) => {
            const active = Math.abs(playbackRate - rate) < 0.01;
            return (
              <button
                key={rate}
                type="button"
                className="player-option"
                role="option"
                aria-selected={active}
                onClick={(e) => {
                  blurOnPointerClick(e);
                  ui.onPlaybackRateChange(rate);
                  closePanel();
                }}
              >
                <span>{rate === 1 ? '1×（正常）' : `${rate}×`}</span>
                {active && <Icon name="check" size={18} />}
              </button>
            );
          })}
        </div>
      )}

      {ui.activePanel === 'quality' && (
        <div className="player-panel-options" role="listbox" aria-label="画质">
          {ui.qualityOptions.map((opt) => {
            const { title, detail } = formatQualityOptionParts(opt, isTranscodeAuto);
            const active = opt.id === ui.activeQualityOptionId;
            return (
              <button
                key={opt.id}
                type="button"
                className="player-option"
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
                  {detail && <small>{detail}</small>}
                </span>
                {active && <Icon name="check" size={18} />}
              </button>
            );
          })}
        </div>
      )}

      {ui.activePanel === 'chapters' && <ChaptersPanelBody />}

      {ui.activePanel === 'more' && (
        <div className="player-panel-options" aria-label="播放设置">
          {nextEpisode && ui.hasEpisodes && (
            <button
              type="button"
              className="player-option player-option--nav"
              onClick={(e) => {
                blurOnPointerClick(e);
                closePanel();
                ui.onPlayNextEpisode();
              }}
            >
              <span>下一集</span>
              <Icon name="chevronRight" size={16} />
            </button>
          )}

          {session && session.audio_tracks.length > 0 && (
            <button
              type="button"
              className="player-option player-option--nav"
              onClick={(e) => {
                blurOnPointerClick(e);
                ui.onSetActivePanel('audio');
              }}
            >
              <span>音轨</span>
              <span className="player-option__meta">
                {audioShort}
                <Icon name="chevronRight" size={16} />
              </span>
            </button>
          )}

          <button
            type="button"
            className="player-option player-option--nav"
            onClick={(e) => {
              blurOnPointerClick(e);
              ui.onSetActivePanel('speed');
            }}
          >
            <span>播放速度</span>
            <span className="player-option__meta">
              {playbackRate}×
              <Icon name="chevronRight" size={16} />
            </span>
          </button>

          {ui.canUseDanmaku && (
            <button
              type="button"
              className="player-option player-option--nav"
              data-testid="more-panel-danmaku-btn"
              onClick={(e) => {
                blurOnPointerClick(e);
                ui.onSetActivePanel('danmaku');
              }}
            >
              <span>弹幕</span>
              <span className="player-option__meta">
                <span className={ui.danmakuEnabled ? 'player-option__badge is-on' : 'player-option__badge'}>
                  {ui.danmakuEnabled ? '开' : '关'}
                </span>
                <Icon name="chevronRight" size={16} />
              </span>
            </button>
          )}

          <div className="player-panel-volume">
            <button
              type="button"
              className="player-icon"
              aria-label={muted ? '取消静音' : '静音'}
              title={muted ? '取消静音' : '静音'}
              onClick={(e) => {
                blurOnPointerClick(e);
                ui.onToggleMute();
              }}
            >
              <Icon name={muted || volume === 0 ? 'mute' : 'volume'} size={18} />
            </button>
            <input
              type="range"
              className="volume-slider"
              min={0}
              max={1}
              step={0.05}
              value={muted ? 0 : volume}
              aria-label="音量"
              style={{ '--range-fill': `${(muted ? 0 : volume) * 100}%` } as CSSProperties}
              onChange={(e) => ui.onVolumeChange(Number(e.target.value))}
            />
          </div>

          <div className="player-panel-divider" />

          {ui.chapters.length > 0 && (
            <button
              type="button"
              className="player-option player-option--nav"
              onClick={(e) => {
                blurOnPointerClick(e);
                ui.onSetActivePanel('chapters');
              }}
            >
              <span>章节</span>
              <span className="player-option__meta">
                {ui.chapters.length} 章
                <Icon name="chevronRight" size={16} />
              </span>
            </button>
          )}

          <button
            type="button"
            className="player-option"
            aria-pressed={ui.nightAudioActive}
            onClick={(e) => {
              blurOnPointerClick(e);
              ui.onToggleNightAudio();
            }}
          >
            <span>
              夜间音效
              <small>增强对白并压低响声</small>
            </span>
            {ui.nightAudioActive && <Icon name="check" size={18} />}
          </button>

          <button
            type="button"
            className="player-option player-option--nav"
            onClick={(e) => {
              blurOnPointerClick(e);
              ui.onCycleVideoFit();
            }}
          >
            <span>画面比例</span>
            <span className="player-option__meta">{ui.videoFitLabel}</span>
          </button>

          <button
            type="button"
            className="player-option player-option--nav"
            onClick={(e) => {
              blurOnPointerClick(e);
              closePanel();
              ui.onPickLocalSubtitle();
            }}
          >
            <span>载入本地字幕</span>
            <Icon name="chevronRight" size={16} />
          </button>

          {canTuneSubtitle && (
            <button
              type="button"
              className="player-option player-option--nav"
              onClick={(e) => {
                blurOnPointerClick(e);
                ui.onSetActivePanel('subtitle-tune');
              }}
            >
              <span>字幕同步与样式</span>
              <Icon name="chevronRight" size={16} />
            </button>
          )}

          {ui.pipSupported && (
            <button
              type="button"
              className="player-option"
              onClick={(e) => {
                blurOnPointerClick(e);
                ui.onTogglePip();
                closePanel();
              }}
            >
              <span>{isPip ? '退出画中画' : '画中画'}</span>
              {isPip && <Icon name="check" size={18} />}
            </button>
          )}

          {item && (
            <>
              <div className="player-panel-divider" />
              <button
                type="button"
                className="player-option"
                aria-pressed={item.user_state.watched}
                onClick={(e) => {
                  blurOnPointerClick(e);
                  ui.onToggleWatched();
                }}
              >
                <span>{item.user_state.watched ? '已看' : '标记为已看'}</span>
                {item.user_state.watched && <Icon name="check" size={18} />}
              </button>
              <button
                type="button"
                className="player-option"
                aria-pressed={item.user_state.favorite}
                onClick={(e) => {
                  blurOnPointerClick(e);
                  ui.onToggleFavorite();
                }}
              >
                <span>{item.user_state.favorite ? '已收藏' : '收藏'}</span>
                {item.user_state.favorite && <Icon name="heartFilled" size={18} />}
              </button>
            </>
          )}

          <div className="player-panel-divider" />

          <button
            type="button"
            className="player-option"
            onClick={(e) => {
              blurOnPointerClick(e);
              ui.onToggleStats();
              closePanel();
            }}
          >
            <span>播放信息</span>
            {ui.showStats && <Icon name="check" size={18} />}
          </button>

          <button
            type="button"
            className="player-option player-option--nav"
            onClick={(e) => {
              blurOnPointerClick(e);
              closePanel();
              ui.onToggleShortcuts();
            }}
          >
            <span>快捷键</span>
            <Icon name="chevronRight" size={16} />
          </button>
        </div>
      )}
    </div>
  );
});
