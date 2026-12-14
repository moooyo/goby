import {
  useCallback,
  useMemo,
  type Dispatch,
  type MutableRefObject,
  type SetStateAction,
} from 'react';
import type { IconName } from '../../components/Icons';
import type {
  ItemDetail,
  PlaybackSessionResponse,
  RenditionInfo,
  SubtitleTrackDTO,
} from '../../lib/api.ts';
import { formatSubtitleLabel } from '../../lib/format.ts';
import type { NativeMediaFramePlayer } from '../../lib/mediaframe/msePlayer.ts';
import { isWasmAudioActiveForSession } from '../../lib/playerStats.ts';
import { saveLocalPlaybackPrefs } from '../../lib/preferences.ts';
import {
  buildQualityOptions,
  extractSourceVideoMeta,
  resolveSubtitleSwitchAction,
  type HlsLevelSummary,
  type QualityCap,
} from '../../lib/quality.ts';
import { listSecondarySubtitleCandidates } from '../../lib/subtitles/dualSubtitle.ts';
import type { LocalSubtitleTrack } from '../../lib/subtitles/localSubtitle.ts';
import { detectSubtitleCapabilities } from '../../lib/subtitles/subtitleCapabilities.ts';
import { rememberTrackChoice } from '../../lib/trackMemory.ts';

export interface UsePlayerTracksAndQualityOptions {
  itemId: number;
  item: ItemDetail | null;
  session: PlaybackSessionResponse | null;
  renditionLadder: readonly RenditionInfo[];
  hlsLevels: readonly HlsLevelSummary[];
  activeHlsLevelIdx: number;
  setActiveHlsLevelIdx: Dispatch<SetStateAction<number>>;
  videoHeightPx: number;
  qualityCap: QualityCap | null;
  setQualityCap: Dispatch<SetStateAction<QualityCap | null>>;
  selectedQualityId: string;
  setSelectedQualityId: Dispatch<SetStateAction<string>>;
  selectedAudioIdx: number | undefined;
  setSelectedAudioIdx: Dispatch<SetStateAction<number | undefined>>;
  setNegotiatedAudioIdx: Dispatch<SetStateAction<number | undefined>>;
  selectedSubIdx: number;
  setSelectedSubIdx: Dispatch<SetStateAction<number>>;
  secondarySubIdx: number;
  setSecondarySubIdx: Dispatch<SetStateAction<number>>;
  setShowSubTune: Dispatch<SetStateAction<boolean>>;
  setLocalSubtitle: Dispatch<SetStateAction<LocalSubtitleTrack | null>>;
  setRenegotiateNonce: Dispatch<SetStateAction<number>>;
  subPreferenceTouchedRef: MutableRefObject<boolean>;
  userAudioTouchedRef: MutableRefObject<boolean>;
  userSubTouchedRef: MutableRefObject<boolean>;
  nativePlayerRef: MutableRefObject<NativeMediaFramePlayer | null>;
  resumeTargetMsRef: MutableRefObject<number | undefined>;
  latestPosMsRef: MutableRefObject<number>;
  flashHud: (label: string, icon?: IconName) => void;
  onNotify: (message: string) => void;
}

export function usePlayerTracksAndQuality({
  itemId,
  item,
  session,
  renditionLadder,
  hlsLevels,
  activeHlsLevelIdx,
  setActiveHlsLevelIdx,
  videoHeightPx,
  qualityCap,
  setQualityCap,
  selectedQualityId,
  setSelectedQualityId,
  selectedAudioIdx,
  setSelectedAudioIdx,
  setNegotiatedAudioIdx,
  selectedSubIdx,
  setSelectedSubIdx,
  secondarySubIdx,
  setSecondarySubIdx,
  setShowSubTune,
  setLocalSubtitle,
  setRenegotiateNonce,
  subPreferenceTouchedRef,
  userAudioTouchedRef,
  userSubTouchedRef,
  nativePlayerRef,
  resumeTargetMsRef,
  latestPosMsRef,
  flashHud,
  onNotify,
}: UsePlayerTracksAndQualityOptions) {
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

  const activeSubtitleTrack: SubtitleTrackDTO | undefined = useMemo(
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
      subPreferenceTouchedRef.current = true;
      userSubTouchedRef.current = true;
      setLocalSubtitle(null);
      setSelectedSubIdx(nextIdx);
      if (nextIdx < 0) {
        rememberTrackChoice({
          itemId,
          seriesId: item?.series_id,
          subtitle: { off: true },
        });
      } else {
        const chosen = session?.subtitle_tracks.find((t) => t.index === nextIdx);
        if (chosen) {
          rememberTrackChoice({
            itemId,
            seriesId: item?.series_id,
            subtitle: {
              off: false,
              language: chosen.language,
              title: chosen.title,
              is_forced: chosen.is_forced,
              codec: chosen.codec,
            },
          });
        }
      }
      if (nextIdx >= 0 && nextIdx === secondarySubIdx) {
        setSecondarySubIdx(-1);
      }
      if (nextIdx < 0) {
        setShowSubTune(false);
      }
      const subCaps = detectSubtitleCapabilities();
      const decision = resolveSubtitleSwitchAction({
        nextIdx,
        session,
        clientAssEnabled: subCaps.ass,
        clientPgsEnabled: subCaps.pgs,
        clientVobSubEnabled: subCaps.vobsub,
      });
      if (decision.mode === 'renegotiate') {
        resumeTargetMsRef.current = latestPosMsRef.current;
        setRenegotiateNonce((n) => n + 1);
        if (decision.reason === 'server_burn_in' || decision.reason === 'missing_external_url') {
          onNotify('Enabling server-rendered subtitles…');
        } else {
          onNotify('Updating subtitle stream…');
        }
      }
    },
    [
      itemId,
      item?.series_id,
      secondarySubIdx,
      session,
      onNotify,
      subPreferenceTouchedRef,
      userSubTouchedRef,
      setLocalSubtitle,
      setSelectedSubIdx,
      setSecondarySubIdx,
      setShowSubTune,
      setRenegotiateNonce,
      resumeTargetMsRef,
      latestPosMsRef,
    ],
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
      userAudioTouchedRef.current = true;
      setSelectedAudioIdx(nextIdx);
      const track = session?.audio_tracks.find((t) => t.index === nextIdx);
      if (track) {
        rememberTrackChoice({
          itemId,
          seriesId: item?.series_id,
          audio: {
            language: track.language,
            title: track.title,
            codec: track.codec,
            channels: track.channels,
          },
        });
      }
      if (nativePlayerRef.current?.selectAudioTrack(nextIdx)) {
        const label = track?.title || track?.language?.toUpperCase() || `Track ${nextIdx}`;
        onNotify(`Audio: ${label}`);
        return;
      }
      resumeTargetMsRef.current = latestPosMsRef.current;
      setNegotiatedAudioIdx(nextIdx);
    },
    [
      itemId,
      item?.series_id,
      session,
      userAudioTouchedRef,
      setSelectedAudioIdx,
      setNegotiatedAudioIdx,
      nativePlayerRef,
      resumeTargetMsRef,
      latestPosMsRef,
      onNotify,
    ],
  );

  const handleQualityChange = useCallback(
    (nextId: string) => {
      const opt = qualityOptions.find((o) => o.id === nextId);
      if (!opt) return;

      if (nextId === 'auto') {
        setSelectedQualityId('auto');
        saveLocalPlaybackPrefs({ qualityCap: 'auto' });
        if (qualityCap !== null) {
          resumeTargetMsRef.current = latestPosMsRef.current;
          setQualityCap(null);
          onNotify('Quality: Auto');
          return;
        }
        if (nativePlayerRef.current) {
          nativePlayerRef.current.selectVideoVariant('auto');
        }
        onNotify('Quality: Auto');
        return;
      }

      if (opt.id.startsWith('rung:')) {
        saveLocalPlaybackPrefs({ qualityCap: opt.id });
      }

      if (opt.hlsLevelIndex !== undefined && nativePlayerRef.current) {
        if (nativePlayerRef.current.selectVideoVariant(opt.hlsLevelIndex)) {
          setActiveHlsLevelIdx(opt.hlsLevelIndex);
          setSelectedQualityId(opt.id);
          onNotify(`Quality: ${opt.label}`);
          return;
        }
      }

      resumeTargetMsRef.current = latestPosMsRef.current;
      setSelectedQualityId(opt.id);
      setQualityCap({
        id: opt.id,
        width: opt.width ?? 0,
        height: opt.height ?? 0,
        bitrateBps: opt.bitrateBps ?? 0,
      });
      onNotify(`Switching quality to ${opt.label}…`);
    },
    [
      qualityOptions,
      qualityCap,
      onNotify,
      nativePlayerRef,
      setSelectedQualityId,
      setQualityCap,
      setActiveHlsLevelIdx,
      resumeTargetMsRef,
      latestPosMsRef,
    ],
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
