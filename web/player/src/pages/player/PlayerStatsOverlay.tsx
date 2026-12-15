import { memo, useEffect, useState, type RefObject } from 'react';
import {
  probeVideoHardwareDecode,
  type HardwareDecodeReport,
} from '../../lib/hardwareDecode.ts';
import { collectPlaybackStats, type PlaybackStatsSnapshot } from '../../lib/playerStats.ts';
import { Icon } from '../../components/Icons';
import { shallowEqual, usePlayerController, usePlayerSelector } from './playerContext.tsx';
import { blurOnPointerClick } from './types.ts';

export interface PlayerStatsOverlayProps {
  readonly open: boolean;
  readonly videoRef: RefObject<HTMLVideoElement | null>;
  readonly onClose: () => void;
}

export const PlayerStatsOverlay = memo(function PlayerStatsOverlay({
  open,
  videoRef,
  onClose,
}: PlayerStatsOverlayProps) {
  const controller = usePlayerController();
  const meter = controller.getDownloadMeter();
  const { session, selectedAudioIdx, selectedSubIdx, activeBitrateBps } = usePlayerSelector(
    (s) => ({
      session: s.session,
      selectedAudioIdx: s.selectedAudioIdx,
      selectedSubIdx: s.selectedSubIdx,
      activeBitrateBps:
        s.activeHlsLevelIdx >= 0
          ? s.hlsLevels.find((l) => l.index === s.activeHlsLevelIdx)?.bitrate
          : undefined,
    }),
    shallowEqual,
  );
  const [stats, setStats] = useState<PlaybackStatsSnapshot | null>(null);
  const [hwReport, setHwReport] = useState<HardwareDecodeReport | null>(null);

  useEffect(() => {
    if (!open) {
      setStats(null);
      setHwReport(null);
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

  const probeCodec =
    session?.native_stream?.video?.codec ||
    session?.native_stream?.video_variants?.[0]?.codec ||
    '';
  const probeWidth =
    (videoRef.current?.videoWidth ?? 0) ||
    session?.native_stream?.video_variants?.[0]?.width ||
    1920;
  const probeHeight =
    (videoRef.current?.videoHeight ?? 0) ||
    session?.native_stream?.video_variants?.[0]?.height ||
    1080;

  useEffect(() => {
    if (!open || !probeCodec) {
      return;
    }
    let cancelled = false;
    void probeVideoHardwareDecode({
      codec: probeCodec,
      width: probeWidth,
      height: probeHeight,
      bitrateBps: activeBitrateBps || session?.native_stream?.video_variants?.[0]?.bitrate_bps,
      deliveryType: session?.tier === 'direct_play' ? 'file' : 'media-source',
    }).then((rep) => {
      if (!cancelled) {
        setHwReport(rep);
      }
    });
    return () => {
      cancelled = true;
    };
  }, [open, probeCodec, probeWidth, probeHeight, activeBitrateBps, session?.tier, session?.native_stream]);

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
        {hwReport && hwReport.status !== 'unknown' && (
          <>
            <dt>Decode</dt>
            <dd
              data-testid="stats-hw-decode"
              className={
                hwReport.status === 'hardware'
                  ? 'player-stats-card__accent'
                  : hwReport.status === 'software'
                    ? 'player-stats-card__warn'
                    : undefined
              }
            >
              {hwReport.label}
            </dd>
          </>
        )}
        <dt>Audio</dt>
        <dd className={stats.wasmAudioActive ? 'player-stats-card__accent' : undefined}>
          {stats.audioLabel}
        </dd>
        <dt>Subtitles</dt>
        <dd>{stats.subtitleLabel}</dd>
        <dt>Bitrate</dt>
        <dd>{stats.bitrateLabel} · {stats.playbackRateLabel}</dd>
        <dt>Download</dt>
        <dd>{meter.label()}</dd>
        <dt>Buffer</dt>
        <dd>{stats.bufferAheadLabel}</dd>
        <dt>Frames</dt>
        <dd>{stats.framesLabel}</dd>
      </dl>
    </aside>
  );
});
