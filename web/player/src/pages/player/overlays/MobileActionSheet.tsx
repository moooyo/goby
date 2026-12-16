import { memo, useRef } from 'react';
import { useModalFocusTrap } from '@goby/shared/modalFocusTrap';
import { formatSubtitleLabel, formatTimestampMs } from '../../../lib/format.ts';
import { formatPlaybackSpeedLabel, PLAYBACK_SPEED_OPTIONS } from '../../../lib/upNext.ts';
import { formatSubtitleOffsetMs } from '../../../lib/preferences.ts';
import { Icon } from '../../../components/Icons';
import { shallowEqual, usePlayerController, usePlayerSelector } from '../playerContext.tsx';
import { usePlayerHud, usePlayerUI } from '../playerUIContext.tsx';

const MobileChapterPicker = memo(function MobileChapterPicker() {
  const { chapters, onSelectChapter, onCloseMobileSheet } = usePlayerUI();
  const { activeChapter } = usePlayerHud();
  if (chapters.length === 0) return null;
  return (
    <label className="player-mobile-sheet__field">
      <span>Chapters</span>
      <select
        value={activeChapter ? activeChapter.start_ms : chapters[0]!.start_ms}
        onChange={(e) => {
          onSelectChapter(Number(e.target.value));
          onCloseMobileSheet();
        }}
      >
        {chapters.map((ch, idx) => (
          <option key={`${ch.start_ms}-${idx}`} value={ch.start_ms}>
            {`${formatTimestampMs(ch.start_ms)} · ${ch.title || `Chapter ${idx + 1}`}`}
          </option>
        ))}
      </select>
    </label>
  );
});

export const MobileActionSheet = memo(function MobileActionSheet() {
  const controller = usePlayerController();
  const ui = usePlayerUI();
  const sheetRef = useRef<HTMLDivElement>(null);

  useModalFocusTrap({ active: ui.showMobileSheet, containerRef: sheetRef });

  const {
    session,
    selectedAudioIdx,
    selectedSubIdx,
    secondarySubIdx,
    subtitleOffsetMs,
    playbackRate,
    isPip,
  } = usePlayerSelector(
    (s) => ({
      session: s.session,
      selectedAudioIdx: s.selectedAudioIdx,
      selectedSubIdx: s.selectedSubIdx,
      secondarySubIdx: s.secondarySubIdx,
      subtitleOffsetMs: s.subtitleOffsetMs,
      playbackRate: s.playbackRate,
      isPip: s.isPip,
    }),
    shallowEqual,
  );

  if (!ui.showMobileSheet) return null;

  return (
    <div
      className="player-modal-backdrop player-modal-backdrop--sheet"
      role="presentation"
      onClick={(e) => {
        if (e.target === e.currentTarget) {
          ui.onCloseMobileSheet();
        }
      }}
    >
      <div
        ref={sheetRef}
        tabIndex={-1}
        className="player-mobile-sheet"
        role="dialog"
        aria-modal="true"
        aria-label="Playback settings and tracks"
      >
        <div className="player-mobile-sheet__header">
          <strong>Tracks &amp; Settings</strong>
          <button
            type="button"
            className="btn btn--ghost btn--icon"
            aria-label="Close playback settings"
            onClick={ui.onCloseMobileSheet}
          >
            <Icon name="close" size={16} />
          </button>
        </div>

        <div className="player-mobile-sheet__body">
          {session && ui.qualityOptions.length > 1 && (
            <label className="player-mobile-sheet__field">
              <span>Quality</span>
              <select
                value={ui.activeQualityOptionId}
                onChange={(e) => ui.onQualityChange(e.target.value)}
              >
                {ui.qualityOptions.map((opt) => (
                  <option key={opt.id} value={opt.id}>
                    {opt.label}
                  </option>
                ))}
              </select>
            </label>
          )}

          {session && session.audio_tracks.length > 0 && (
            <label className="player-mobile-sheet__field">
              <span>Audio</span>
              <select
                value={selectedAudioIdx ?? session.selected_audio_idx}
                onChange={(e) => ui.onAudioChange(Number(e.target.value))}
              >
                {session.audio_tracks.map((track) => (
                  <option key={track.index} value={track.index}>
                    {[
                      track.title || track.language?.toUpperCase() || `Track ${track.index}`,
                      track.codec.toUpperCase(),
                      track.channels ? `${track.channels}ch` : '',
                    ]
                      .filter(Boolean)
                      .join(' · ')}
                  </option>
                ))}
              </select>
            </label>
          )}

          {session && session.subtitle_tracks.length > 0 && (
            <label className="player-mobile-sheet__field">
              <span>Subtitles</span>
              <select
                value={selectedSubIdx}
                onChange={(e) => ui.onSubtitleChange(Number(e.target.value))}
              >
                <option value={-1}>Subtitles Off</option>
                {session.subtitle_tracks.map((track) => (
                  <option key={track.index} value={track.index}>
                    {formatSubtitleLabel(track)}
                  </option>
                ))}
              </select>
            </label>
          )}

          {session &&
            (selectedSubIdx >= 0 || ui.hasLocalSubtitle) &&
            session.subtitle_delivery !== 'burn_in' && (
              <div className="player-mobile-sheet__subtune">
                <div className="subtitle-tune-popover__header">
                  <span>Subtitle Sync</span>
                  <span className="subtitle-tune-popover__value">
                    {formatSubtitleOffsetMs(subtitleOffsetMs)}
                  </span>
                </div>
                <div className="subtitle-tune-popover__offsets">
                  <button
                    type="button"
                    className="btn btn--ghost"
                    onClick={() => controller.adjustSubtitleOffsetMs(-500)}
                  >
                    -500ms
                  </button>
                  <button
                    type="button"
                    className="btn btn--ghost"
                    onClick={() => controller.adjustSubtitleOffsetMs(-100)}
                  >
                    -100ms
                  </button>
                  <button
                    type="button"
                    className="btn btn--ghost"
                    onClick={controller.resetSubtitleOffsetMs}
                  >
                    0ms
                  </button>
                  <button
                    type="button"
                    className="btn btn--ghost"
                    onClick={() => controller.adjustSubtitleOffsetMs(100)}
                  >
                    +100ms
                  </button>
                  <button
                    type="button"
                    className="btn btn--ghost"
                    onClick={() => controller.adjustSubtitleOffsetMs(500)}
                  >
                    +500ms
                  </button>
                </div>
                {ui.canUpdatePrefs && (
                  <div className="subtitle-tune-popover__styles">
                    <label className="subtitle-tune-popover__slider">
                      <span>Size ({Math.round(ui.subFontScale * 100)}%)</span>
                      <input
                        type="range"
                        min={0.75}
                        max={1.75}
                        step={0.05}
                        value={ui.subFontScale}
                        onChange={(e) => ui.onSubFontScaleChange(Number(e.target.value))}
                      />
                    </label>
                    <label className="subtitle-tune-popover__slider">
                      <span>Background ({Math.round(ui.subBgOpacity * 100)}%)</span>
                      <input
                        type="range"
                        min={0}
                        max={1}
                        step={0.05}
                        value={ui.subBgOpacity}
                        onChange={(e) => ui.onSubBgOpacityChange(Number(e.target.value))}
                      />
                    </label>
                    <label className="subtitle-tune-popover__slider">
                      <span>Bottom Offset ({ui.subBottomOffset}%)</span>
                      <input
                        type="range"
                        min={0}
                        max={16}
                        step={1}
                        value={ui.subBottomOffset}
                        onChange={(e) => ui.onSubBottomOffsetChange(Number(e.target.value))}
                      />
                    </label>
                    <label className="subtitle-tune-popover__slider">
                      <span>HDR Brightness ({Math.round(ui.subBrightness * 100)}%)</span>
                      <input
                        type="range"
                        min={0.5}
                        max={1}
                        step={0.05}
                        value={ui.subBrightness}
                        onChange={(e) => ui.onSubBrightnessChange(Number(e.target.value))}
                      />
                    </label>
                  </div>
                )}
              </div>
            )}

          {ui.secondarySubCandidates.length > 0 && (
            <label className="player-mobile-sheet__field">
              <span>Secondary Subtitle (Dual)</span>
              <select
                value={secondarySubIdx}
                onChange={(e) => controller.setSecondarySubtitleTrack(Number(e.target.value))}
              >
                <option value={-1}>Off</option>
                {ui.secondarySubCandidates.map((track) => (
                  <option key={track.index} value={track.index}>
                    {formatSubtitleLabel(track)}
                  </option>
                ))}
              </select>
            </label>
          )}

          <label className="player-mobile-sheet__field">
            <span>Playback Speed</span>
            <select
              value={playbackRate}
              onChange={(e) => ui.onPlaybackRateChange(Number(e.target.value))}
            >
              {PLAYBACK_SPEED_OPTIONS.map((rate) => (
                <option key={rate} value={rate}>
                  {formatPlaybackSpeedLabel(rate)}
                </option>
              ))}
            </select>
          </label>

          <MobileChapterPicker />

          <button
            type="button"
            className={`btn btn--ghost btn--block player-mobile-sheet__action ${
              ui.nightAudioActive ? 'is-active' : ''
            }`}
            aria-pressed={ui.nightAudioActive}
            onClick={ui.onToggleNightAudio}
          >
            <Icon name="audio" size={16} />
            <span>{ui.nightAudioActive ? 'Night Audio: On' : 'Night Audio (Dialogue Boost)'}</span>
          </button>

          <button
            type="button"
            className="btn btn--ghost btn--block player-mobile-sheet__action"
            onClick={ui.onCycleVideoFit}
          >
            <Icon name="fullscreen" size={16} />
            <span>{`Video Zoom: ${ui.videoFitLabel}`}</span>
          </button>

          <button
            type="button"
            className="btn btn--ghost btn--block player-mobile-sheet__action"
            onClick={() => {
              ui.onCloseMobileSheet();
              ui.onPickLocalSubtitle();
            }}
          >
            <Icon name="subtitles" size={16} />
            <span>Load Local Subtitle (.srt / .vtt / .ass / .sup)</span>
          </button>

          {ui.pipSupported && (
            <button
              type="button"
              className={`btn btn--ghost btn--block player-mobile-sheet__action ${
                isPip ? 'is-active' : ''
              }`}
              onClick={() => {
                ui.onTogglePip();
                ui.onCloseMobileSheet();
              }}
            >
              <Icon name="pip" size={16} />
              <span>{isPip ? 'Exit Picture-in-Picture' : 'Picture-in-Picture'}</span>
            </button>
          )}
        </div>
      </div>
    </div>
  );
});
