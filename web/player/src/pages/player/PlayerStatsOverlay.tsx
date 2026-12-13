import { useEffect, useState, type RefObject } from 'react';
import type { PlaybackSessionResponse } from '../../lib/api.ts';
import { collectPlaybackStats, type PlaybackStatsSnapshot } from '../../lib/playerStats.ts';
import { Icon } from '../../components/Icons';
import { blurOnPointerClick } from './types.ts';

export interface PlayerStatsOverlayProps {
  readonly open: boolean;
  readonly videoRef: RefObject<HTMLVideoElement | null>;
  readonly session: PlaybackSessionResponse | null;
  readonly selectedAudioIdx: number | undefined;
  readonly selectedSubIdx: number;
  readonly activeBitrateBps?: number;
  readonly onClose: () => void;
}

export function PlayerStatsOverlay({
  open,
  videoRef,
  session,
  selectedAudioIdx,
  selectedSubIdx,
  activeBitrateBps,
  onClose,
}: PlayerStatsOverlayProps) {
  const [stats, setStats] = useState<PlaybackStatsSnapshot | null>(null);

  useEffect(() => {
    if (!open) {
      setStats(null);
      return;
    }
    const sample = () => {
      setStats(
        collectPlaybackStats({
          video: videoRef.current,
          session,
          selectedAudioIdx,
          selectedSubIdx,
          activeBitrateBps,
        }),
      );
    };
    sample();
    const timer = window.setInterval(sample, 500);
    return () => window.clearInterval(timer);
  }, [open, videoRef, session, selectedAudioIdx, selectedSubIdx, activeBitrateBps]);

  if (!open || !stats) {
    return null;
  }

  return (
    <aside
      className="player-stats-card"
      data-testid="player-stats-overlay"
      aria-label="Playback technical info"
      onClick={(e) => e.stopPropagation()}
      onPointerDown={(e) => e.stopPropagation()}
    >
      <div className="player-stats-card__header">
        <strong>Playback Info</strong>
        <button
          type="button"
          className="btn btn--ghost btn--icon player-stats-card__close"
          aria-label="Close playback info"
          title="Close (I)"
          onClick={(e) => {
            blurOnPointerClick(e);
            onClose();
          }}
        >
          <Icon name="close" size={14} />
        </button>
      </div>
      <dl className="player-stats-card__grid">
        <dt>Delivery</dt>
        <dd>{stats.tierLabel} · {stats.engineLabel}</dd>
        <dt>Video</dt>
        <dd>{stats.resolutionLabel} · {stats.videoCodecLabel}</dd>
        <dt>Audio</dt>
        <dd className={stats.wasmAudioActive ? 'player-stats-card__accent' : undefined}>
          {stats.audioLabel}
        </dd>
        <dt>Subtitles</dt>
        <dd>{stats.subtitleLabel}</dd>
        <dt>Bitrate</dt>
        <dd>{stats.bitrateLabel} · {stats.playbackRateLabel}</dd>
        <dt>Buffer</dt>
        <dd>{stats.bufferAheadLabel}</dd>
        <dt>Frames</dt>
        <dd>{stats.framesLabel}</dd>
      </dl>
    </aside>
  );
}
