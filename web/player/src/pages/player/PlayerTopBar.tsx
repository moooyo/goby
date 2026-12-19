import { memo, type ReactNode } from 'react';
import { Icon } from '../../components/Icons';
import { shallowEqual, usePlayerSelector } from './playerContext.tsx';
import { formatAudioShortLabel, formatSubtitleOptionParts } from './playerLabels.ts';
import { usePlayerUI } from './playerUIContext.tsx';
import { blurOnPointerClick } from './types.ts';

export interface PlayerTopBarProps {
  itemId: number;
  seriesTitle?: string;
  settingsOpen: boolean;
  danmakuControl?: ReactNode;
  onExit: () => void;
  onToggleSettings: () => void;
  onHoverChange: (hovering: boolean) => void;
  onFocusChange: (focused: boolean) => void;
  onWakeChrome: () => void;
}

export const PlayerTopBar = memo(function PlayerTopBar({
  itemId,
  seriesTitle,
  settingsOpen,
  danmakuControl,
  onExit,
  onToggleSettings,
  onHoverChange,
  onFocusChange,
  onWakeChrome,
}: PlayerTopBarProps) {
  const { activePanel, hasLocalSubtitle, localSubtitleLabel, onTogglePanel } = usePlayerUI();
  const { item, session, phase, selectedAudioIdx, selectedSubIdx } = usePlayerSelector(
    (s) => ({
      item: s.item?.id === itemId ? s.item : null,
      session: s.session?.item_id === itemId ? s.session : null,
      phase: s.phase,
      selectedAudioIdx: s.selectedAudioIdx,
      selectedSubIdx: s.selectedSubIdx,
    }),
    shallowEqual,
  );

  const isEpisode = item?.kind === 'episode';
  const seasonEpisode = isEpisode
    ? [
        item.group_num != null ? `第 ${item.group_num} 季` : '',
        item.item_num != null ? `第 ${item.item_num} 集` : '',
      ]
        .filter(Boolean)
        .join(' ')
    : '';

  const headingTitle = isEpisode
    ? seriesTitle || item.title
    : (item?.title ?? '正在载入');

  const subtitleText = isEpisode
    ? [seasonEpisode, seriesTitle ? item.title : ''].filter(Boolean).join(' · ')
    : [item?.release_year, item?.genres?.slice(0, 3).join(' / ')].filter(Boolean).join(' · ');

  const noSubtitles =
    (phase === 'attaching' || phase === 'ready') &&
    session !== null &&
    session.subtitle_tracks.length === 0;
  const hasSubtitleMenu =
    session !== null && (session.subtitle_tracks.length > 0 || hasLocalSubtitle);
  const subtitleTrack = session?.subtitle_tracks.find((track) => track.index === selectedSubIdx);
  const subTitleDetail = hasLocalSubtitle
    ? (localSubtitleLabel ?? '本地字幕')
    : subtitleTrack
      ? formatSubtitleOptionParts(subtitleTrack).title
      : '关闭';
  const subActive = Boolean(subtitleTrack || hasLocalSubtitle);
  const subPanelOpen = activePanel === 'subtitles' || activePanel === 'subtitle-tune';

  const activeAudioTrack = session?.audio_tracks.find(
    (track) => track.index === (selectedAudioIdx ?? session.selected_audio_idx),
  );
  const audioShortLabel = formatAudioShortLabel(activeAudioTrack);

  return (
    <header
      className="player-topbar"
      onPointerEnter={() => onHoverChange(true)}
      onPointerLeave={() => onHoverChange(false)}
      onFocus={() => {
        onWakeChrome();
        onFocusChange(true);
      }}
      onBlur={(e) => {
        if (!e.currentTarget.contains(e.relatedTarget)) onFocusChange(false);
      }}
    >
      <button
        type="button"
        className="player-bar-btn player-back"
        aria-label="返回（Esc）"
        title="返回（Esc）"
        onClick={(e) => {
          blurOnPointerClick(e);
          onExit();
        }}
      >
        <Icon name="back" size={20} />
      </button>

      <div className="player-title">
        <h1>{headingTitle}</h1>
        {subtitleText && <p>{subtitleText}</p>}
      </div>

      <div className="player-topbar__tools">
        {hasSubtitleMenu ? (
          <button
            type="button"
            className={`player-bar-btn ${subActive ? 'is-active' : ''} ${subPanelOpen ? 'is-open' : ''}`}
            data-panel-trigger="subtitles"
            data-testid="subtitles-panel-btn"
            title={`字幕（C） · ${subTitleDetail}`}
            aria-label="字幕"
            aria-expanded={subPanelOpen}
            onClick={(e) => {
              blurOnPointerClick(e);
              onTogglePanel('subtitles');
            }}
          >
            <Icon name="subtitles" size={18} />
          </button>
        ) : noSubtitles && !hasLocalSubtitle ? (
          <button
            type="button"
            className="player-bar-btn is-unavailable"
            data-panel-trigger="subtitles"
            data-testid="subtitles-unavailable-btn"
            aria-disabled="true"
            title="此片源没有字幕"
            aria-label="字幕：此片源没有字幕"
            onClick={(e) => {
              e.preventDefault();
              blurOnPointerClick(e);
            }}
          >
            <Icon name="subtitles" size={18} />
          </button>
        ) : null}

        {danmakuControl}

        {session && session.audio_tracks.length > 0 && (
          <button
            type="button"
            className={`player-bar-btn ${activePanel === 'audio' ? 'is-open' : ''}`}
            data-panel-trigger="audio"
            data-testid="audio-panel-btn"
            title={`音轨 · ${audioShortLabel}`}
            aria-label="音轨"
            aria-expanded={activePanel === 'audio'}
            onClick={(e) => {
              blurOnPointerClick(e);
              onTogglePanel('audio');
            }}
          >
            <Icon name="audio" size={18} />
          </button>
        )}

        <button
          type="button"
          className={`player-bar-btn ${settingsOpen ? 'is-open' : ''}`}
          data-panel-trigger="more"
          data-testid="player-more-settings-btn"
          aria-label="更多设置"
          aria-expanded={settingsOpen}
          title="更多设置"
          onClick={(e) => {
            blurOnPointerClick(e);
            onToggleSettings();
          }}
        >
          <Icon name="moreHorizontal" size={18} />
        </button>
      </div>
    </header>
  );
});
