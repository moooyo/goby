import { useCallback, useMemo, type Dispatch, type SetStateAction } from 'react';
import type { IconName } from '../../components/Icons';
import type { PlaybackSubtitleTrack } from '../../lib/api.ts';
import { formatSubtitleLabel } from '../../lib/format.ts';
import { isWasmAudioActiveForSession } from '../../lib/playerStats.ts';
import { buildQualityOptions, extractSourceVideoMeta } from '../../lib/quality.ts';
import { listSecondarySubtitleCandidates } from '../../lib/subtitles/dualSubtitle.ts';
import type { LocalSubtitleTrack } from '../../lib/subtitles/localSubtitle.ts';
import { shallowEqual, usePlayerController, usePlayerSelector } from './playerContext.tsx';

export interface UsePlayerTracksAndQualityOptions {
  setLocalSubtitle: Dispatch<SetStateAction<LocalSubtitleTrack | null>>;
  setShowSubTune: Dispatch<SetStateAction<boolean>>;
  flashHud: (label: string, icon?: IconName) => void;
  onNotify: (message: string) => void;
}

export function usePlayerTracksAndQuality({
  setLocalSubtitle,
  setShowSubTune,
  flashHud,
  onNotify,
}: UsePlayerTracksAndQualityOptions) {
  const controller = usePlayerController();
  const {
    item,
    session,
    renditionLadder,
    hlsLevels,
    activeHlsLevelIdx,
    videoHeightPx,
    qualityCap,
    selectedQualityId,
    selectedAudioIdx,
    selectedSubIdx,
  } = usePlayerSelector(
    (s) => ({
      item: s.item,
      session: s.session,
      renditionLadder: s.renditionLadder,
      hlsLevels: s.hlsLevels,
      activeHlsLevelIdx: s.activeHlsLevelIdx,
      videoHeightPx: s.videoHeightPx,
      qualityCap: s.qualityCap,
      selectedQualityId: s.selectedQualityId,
      selectedAudioIdx: s.selectedAudioIdx,
      selectedSubIdx: s.selectedSubIdx,
    }),
    shallowEqual,
  );

  const sourceVideoMeta = useMemo(
    () => extractSourceVideoMeta(item, session?.asset_id),
    [item, session?.asset_id],
  );

  const qualityOptions = useMemo(
    () =>
      buildQualityOptions({
        ladder: renditionLadder,
        source: sourceVideoMeta,
        session,
        hlsLevels,
        activeHlsLevelIdx,
        hasManualCap: qualityCap !== null,
      }),
    [renditionLadder, sourceVideoMeta, session, hlsLevels, activeHlsLevelIdx, qualityCap],
  );

  const activeQualityOptionId = useMemo(() => {
    if (qualityOptions.some((o) => o.id === selectedQualityId)) {
      return selectedQualityId;
    }
    return 'auto';
  }, [qualityOptions, selectedQualityId]);

  const activeSubtitleTrack: PlaybackSubtitleTrack | undefined = useMemo(
    () =>
      selectedSubIdx >= 0
        ? session?.subtitle_tracks.find((t) => t.index === selectedSubIdx)
        : undefined,
    [session, selectedSubIdx],
  );

  const activeHeightBadge = useMemo(() => {
    if (activeHlsLevelIdx >= 0) {
      const lvl = hlsLevels.find((l) => l.index === activeHlsLevelIdx);
      if (lvl?.height && lvl.height > 0) return `${lvl.height}p`;
    }
    if (videoHeightPx > 0) return `${videoHeightPx}p`;
    if (qualityCap?.height && qualityCap.height > 0) return `${qualityCap.height}p`;
    if (sourceVideoMeta?.height && sourceVideoMeta.height > 0) return `${sourceVideoMeta.height}p`;
    return '';
  }, [activeHlsLevelIdx, hlsLevels, videoHeightPx, qualityCap, sourceVideoMeta]);

  const secondarySubCandidates = useMemo(
    () => listSecondarySubtitleCandidates(session?.subtitle_tracks, selectedSubIdx),
    [session?.subtitle_tracks, selectedSubIdx],
  );

  const wasmAudioActive = useMemo(
    () => isWasmAudioActiveForSession(session, selectedAudioIdx),
    [session, selectedAudioIdx],
  );

  const handleSubtitleChange = useCallback(
    (nextIdx: number) => {
      setLocalSubtitle(null);
      if (nextIdx < 0) {
        setShowSubTune(false);
      }
      const result = controller.selectSubtitleTrack(nextIdx);
      if (result.mode === 'renegotiate') {
        if (result.reason === 'server_burn_in' || result.reason === 'missing_external_url') {
          onNotify('Enabling server-rendered subtitles…');
        } else {
          onNotify('Updating subtitle stream…');
        }
      }
    },
    [controller, setLocalSubtitle, setShowSubTune, onNotify],
  );

  const cycleSubtitles = useCallback(() => {
    const tracks = session?.subtitle_tracks;
    if (!tracks || tracks.length === 0) return;
    if (selectedSubIdx < 0) {
      const first = tracks[0]!;
      handleSubtitleChange(first.index);
      flashHud(`Subtitles: ${formatSubtitleLabel(first)}`, 'subtitles');
      return;
    }
    const curPos = tracks.findIndex((t) => t.index === selectedSubIdx);
    if (curPos < 0 || curPos === tracks.length - 1) {
      handleSubtitleChange(-1);
      flashHud('Subtitles Off', 'subtitles');
      return;
    }
    const next = tracks[curPos + 1]!;
    handleSubtitleChange(next.index);
    flashHud(`Subtitles: ${formatSubtitleLabel(next)}`, 'subtitles');
  }, [session, selectedSubIdx, handleSubtitleChange, flashHud]);

  const handleAudioChange = useCallback(
    (nextIdx: number) => {
      const result = controller.selectAudioTrack(nextIdx);
      if (result.mode === 'hot_switch') {
        onNotify(`Audio: ${result.label}`);
      }
    },
    [controller, onNotify],
  );

  const handleQualityChange = useCallback(
    (nextId: string) => {
      const opt = qualityOptions.find((o) => o.id === nextId);
      if (!opt) return;

      const result = controller.selectQualityOption(opt);
      if (opt.id === 'auto') {
        onNotify('Quality: Auto');
        return;
      }
      if (result.mode === 'instant') {
        onNotify(`Quality: ${result.label}`);
        return;
      }
      onNotify(`Switching quality to ${result.label}…`);
    },
    [controller, qualityOptions, onNotify],
  );

  return {
    qualityOptions,
    activeQualityOptionId,
    activeSubtitleTrack,
    activeHeightBadge,
    secondarySubCandidates,
    wasmAudioActive,
    handleSubtitleChange,
    cycleSubtitles,
    handleAudioChange,
    handleQualityChange,
  };
}
