import type { QueryCache } from '@goby/shared/queryCache';
import {
  api,
  type ItemDetail,
  type ItemSummary,
  type PlaybackMarker,
  type PlaybackSessionResponse,
  type RenditionInfo,
} from '../../lib/api.ts';
import { VideoAudioEnhancer, type AudioEnhanceMode } from '../../lib/audioEnhancer.ts';
import {
  buildClientCapability,
  ensureHardwareDecodeCapabilitiesWarmed,
  isHardwareDecodeCapabilitiesWarmed,
} from '../../lib/capabilities.ts';
import { detectNativeMseEngine } from '../../lib/mediaframe/mseDetect.ts';
import {
  loadLocalPlaybackPrefs,
  saveLocalPlaybackPrefs,
  type LocalPlaybackPrefs,
  type UserPlaybackPrefs,
} from '../../lib/preferences.ts';
import {
  DEFAULT_RENDITION_LADDER,
  type HlsLevelSummary,
  type QualityCap,
  type SubtitleSwitchDecision,
} from '../../lib/quality.ts';
import type { DetailPlaybackSelection } from '../../lib/detailPlaybackSelection.ts';
import { detectSubtitleCapabilities } from '../../lib/subtitles/subtitleCapabilities.ts';
import { loadRememberedTrackChoice, rememberTrackChoice } from '../../lib/trackMemory.ts';
import {
  createDefaultPlaybackAdapter,
  type PlaybackAdapterFactory,
} from './playbackAdapter.ts';
import { resolveStoredQualityCap } from './types.ts';

export type PlaybackPhase =
  | 'idle'
  | 'loading_item'
  | 'negotiating'
  | 'attaching'
  | 'ready'
  | 'error';

export interface PlayerMediaTarget {
  readonly itemId: number;
  readonly assetId?: number;
  readonly versionId?: number;
  readonly initialPlayback?: DetailPlaybackSelection;
  readonly seriesId?: number;
  readonly restart: boolean;
}

export interface InitialAutoSkipInfo {
  readonly marker: PlaybackMarker;
  readonly key: string;
  readonly fromMs: number;
}

export function formatAutoSkipMarkerKey(
  marker: Pick<PlaybackMarker, 'kind' | 'start_ms' | 'end_ms'>,
): string {
  return `${marker.kind}:${marker.start_ms}:${marker.end_ms}`;
}

export function findInitialAutoSkipIntroMarker(
  markers: readonly PlaybackMarker[] | undefined,
  positionMs: number,
): PlaybackMarker | undefined {
  return markers?.find(
    (m) =>
      (m.kind === 'intro' || m.kind === 'recap') &&
      positionMs >= m.start_ms &&
      positionMs < m.end_ms - 1000,
  );
}

export interface PlayerState {
  readonly phase: PlaybackPhase;
  readonly mediaEpoch: number;
  readonly sessionEpoch: number;
  readonly target: PlayerMediaTarget | null;
  readonly loading: boolean;
  readonly error: string;

  readonly item: ItemDetail | null;
  readonly previousEpisode: ItemSummary | null;
  readonly nextEpisode: ItemSummary | null;
  readonly seriesEpisodes: readonly ItemSummary[];

  readonly session: PlaybackSessionResponse | null;
  readonly initialAutoSkip: InitialAutoSkipInfo | null;
  readonly renditionLadder: readonly RenditionInfo[];
  readonly hlsLevels: readonly HlsLevelSummary[];
  readonly activeHlsLevelIdx: number;
  readonly videoHeightPx: number;
  readonly qualityCap: QualityCap | null;
  readonly selectedQualityId: string;
  readonly forceTranscodeAssetKey: string;
  readonly renegotiateCount: number;

  readonly selectedAudioIdx: number | undefined;
  readonly negotiatedAudioIdx: number | undefined;
  readonly selectedSubIdx: number;
  readonly secondarySubIdx: number;
  readonly subtitleOffsetMs: number;

  readonly paused: boolean;
  readonly autoplayBlocked: boolean;
  readonly buffering: boolean;
  readonly ended: boolean;
  readonly isPip: boolean;
  readonly nightMode: boolean;
  readonly durationMs: number;
  readonly volume: number;
  readonly muted: boolean;
  readonly playbackRate: number;

  readonly bifReadyNonce: number;
}

export interface NativePlayerHandle {
  selectAudioTrack(trackIndex: number): boolean;
  selectVideoVariant(target: 'auto' | number): boolean;
}

export interface AudioTrackSwitchResult {
  readonly mode: 'hot_switch' | 'renegotiate';
  readonly label: string;
}

export interface SubtitleTrackSwitchResult {
  readonly mode: 'client' | 'renegotiate';
  readonly reason: SubtitleSwitchDecision['reason'];
}

export interface QualitySwitchResult {
  readonly mode: 'instant' | 'renegotiate';
  readonly label: string;
}

export type NativeFallbackOutcome = 'renegotiating' | 'safari_hls' | 'error' | 'ignored';

export type TimerHandle = ReturnType<typeof globalThis.setTimeout>;

export interface PlayerApiLike {
  getPlaybackCapabilities: typeof api.getPlaybackCapabilities;
  getItem: typeof api.getItem;
  getSeriesEpisodes: typeof api.getSeriesEpisodes;
  startPlaybackSession: typeof api.startPlaybackSession;
  reportProgress: typeof api.reportProgress;
  reportProgressKeepalive: typeof api.reportProgressKeepalive;
  reportStop: typeof api.reportStop;
  setWatched: typeof api.setWatched;
  setFavorite: typeof api.setFavorite;
  getTrickplayBifUrl: typeof api.getTrickplayBifUrl;
  resolveMediaUrl: typeof api.resolveMediaUrl;
}

export interface VideoAudioEnhancerLike {
  getMode(): AudioEnhanceMode;
  apply(video: HTMLMediaElement | null, mode: AudioEnhanceMode): boolean;
  destroy(): void;
}

export interface PlayerControllerDeps {
  readonly api: PlayerApiLike;
  readonly queryCache?: QueryCache;
  readonly fetchFn: typeof fetch;
  readonly buildCapability: typeof buildClientCapability;
  readonly ensureCapabilitiesWarmed?: (timeoutMs?: number) => Promise<void> | void;
  readonly detectMseEngine: typeof detectNativeMseEngine;
  readonly detectSubtitleCaps: typeof detectSubtitleCapabilities;
  readonly loadLocalPrefs: typeof loadLocalPlaybackPrefs;
  readonly saveLocalPrefs: typeof saveLocalPlaybackPrefs;
  readonly loadTrackMemory: typeof loadRememberedTrackChoice;
  readonly saveTrackMemory: typeof rememberTrackChoice;
  readonly supportsMseHls: () => boolean;
  readonly createAdapter: PlaybackAdapterFactory;
  readonly createAudioEnhancer: () => VideoAudioEnhancerLike;
  readonly now: () => number;
  readonly setTimeout: (fn: () => void, ms: number) => TimerHandle;
  readonly clearTimeout: (handle: TimerHandle) => void;
  readonly setInterval: (fn: () => void, ms: number) => TimerHandle;
  readonly clearInterval: (handle: TimerHandle) => void;
}

export interface PlayerControllerCallbacks {
  onStateChanged?: () => void;
  onAssetReset?: () => void;
  getSupportsNativeHls?: () => boolean;
  isVideoPlaying?: () => boolean;
}

export interface PlayerControllerOptions {
  readonly prefs?: UserPlaybackPrefs;
  readonly callbacks?: PlayerControllerCallbacks;
  readonly deps?: Partial<PlayerControllerDeps>;
}

export type MutableStatePatch = { -readonly [K in keyof PlayerState]?: PlayerState[K] };

export function defaultSupportsMseHls(): boolean {
  return (
    typeof window !== 'undefined' &&
    (typeof window.ManagedMediaSource === 'function' || typeof window.MediaSource === 'function')
  );
}

export function createDefaultDeps(overrides?: Partial<PlayerControllerDeps>): PlayerControllerDeps {
  const detectMseEngine = overrides?.detectMseEngine ?? detectNativeMseEngine;
  return {
    api,
    fetchFn: (...args) => globalThis.fetch(...args),
    buildCapability: buildClientCapability,
    ensureCapabilitiesWarmed: (timeoutMs = 50) =>
      isHardwareDecodeCapabilitiesWarmed()
        ? undefined
        : ensureHardwareDecodeCapabilitiesWarmed(timeoutMs),
    detectMseEngine,
    detectSubtitleCaps: detectSubtitleCapabilities,
    loadLocalPrefs: loadLocalPlaybackPrefs,
    saveLocalPrefs: saveLocalPlaybackPrefs,
    loadTrackMemory: loadRememberedTrackChoice,
    saveTrackMemory: rememberTrackChoice,
    supportsMseHls: defaultSupportsMseHls,
    createAdapter: createDefaultPlaybackAdapter(detectMseEngine),
    createAudioEnhancer: () => new VideoAudioEnhancer(),
    now: () => Date.now(),
    setTimeout: (fn, ms) => globalThis.setTimeout(fn, ms),
    clearTimeout: (handle) => globalThis.clearTimeout(handle),
    setInterval: (fn, ms) => globalThis.setInterval(fn, ms),
    clearInterval: (handle) => globalThis.clearInterval(handle),
    ...overrides,
  };
}

export function createInitialState(localPrefs: LocalPlaybackPrefs): PlayerState {
  const initialQualityCap = resolveStoredQualityCap(
    localPrefs.qualityCap,
    DEFAULT_RENDITION_LADDER,
  );
  return {
    phase: 'idle',
    mediaEpoch: 0,
    sessionEpoch: 0,
    target: null,
    loading: true,
    error: '',

    item: null,
    previousEpisode: null,
    nextEpisode: null,
    seriesEpisodes: [],

    session: null,
    initialAutoSkip: null,
    renditionLadder: DEFAULT_RENDITION_LADDER,
    hlsLevels: [],
    activeHlsLevelIdx: -1,
    videoHeightPx: 0,
    qualityCap: initialQualityCap,
    selectedQualityId: initialQualityCap ? initialQualityCap.id : 'auto',
    forceTranscodeAssetKey: '',
    renegotiateCount: 0,

    selectedAudioIdx: undefined,
    negotiatedAudioIdx: undefined,
    selectedSubIdx: -1,
    secondarySubIdx: -1,
    subtitleOffsetMs: 0,

    paused: true,
    autoplayBlocked: false,
    buffering: false,
    ended: false,
    isPip: false,
    nightMode: false,
    durationMs: 0,
    volume: localPrefs.volume,
    muted: localPrefs.muted,
    playbackRate: localPrefs.playbackRate,

    bifReadyNonce: 0,
  };
}

// A new media element must start inside its half-open interval. In particular,
// dragging to the very end from another file must not restart the final file.
export function initialPartPositionMs(session: PlaybackSessionResponse): number {
  const local = Math.max(0, session.position_ms - (session.part_offset_ms ?? 0));
  return session.part_duration_ms ? Math.min(local, session.part_duration_ms - 1) : local;
}

export function formatAssetKey(target: PlayerMediaTarget | null): string {
  if (!target) return '';
  return `${target.itemId}:${target.assetId ?? 0}:${target.versionId ?? 0}`;
}

export interface PreservedSeriesEpisodes {
  readonly seriesEpisodes: readonly ItemSummary[];
  readonly previousEpisode: ItemSummary | null;
  readonly nextEpisode: ItemSummary | null;
}

export function createMediaResetPatch(
  target: PlayerMediaTarget,
  nextMediaEpoch: number,
  preservedEpisodes?: PreservedSeriesEpisodes,
): MutableStatePatch {
  return {
    phase: 'loading_item',
    mediaEpoch: nextMediaEpoch,
    target,
    loading: true,
    error: '',
    item: null,
    previousEpisode: preservedEpisodes?.previousEpisode ?? null,
    nextEpisode: preservedEpisodes?.nextEpisode ?? null,
    seriesEpisodes: preservedEpisodes?.seriesEpisodes ?? [],
    session: null,
    initialAutoSkip: null,
    hlsLevels: [],
    activeHlsLevelIdx: -1,
    videoHeightPx: 0,
    selectedAudioIdx: undefined,
    negotiatedAudioIdx: target.initialPlayback?.audioIndex,
    selectedSubIdx: target.initialPlayback?.subtitleIndex ?? -1,
    secondarySubIdx: -1,
    subtitleOffsetMs: 0,
    paused: true,
    autoplayBlocked: false,
    buffering: false,
    ended: false,
    durationMs: 0,
  };
}

export function createDisposePatch(mediaEpoch: number, sessionEpoch: number): MutableStatePatch {
  return {
    phase: 'idle',
    mediaEpoch: mediaEpoch + 1,
    sessionEpoch: sessionEpoch + 1,
    loading: false,
    buffering: false,
    session: null,
    initialAutoSkip: null,
    hlsLevels: [],
    activeHlsLevelIdx: -1,
    nightMode: false,
  };
}

export function createAttachReadyPatch(
  variants?: readonly { width: number; height: number; bitrate_bps: number }[],
): MutableStatePatch {
  const patch: MutableStatePatch = {
    phase: 'ready',
    loading: false,
  };
  if (variants && variants.length > 0) {
    patch.hlsLevels = variants.map((v, index) => ({
      index,
      width: v.width,
      height: v.height,
      bitrate: v.bitrate_bps,
    }));
    patch.activeHlsLevelIdx = 0;
    if (variants[0]!.height > 0) {
      patch.videoHeightPx = variants[0]!.height;
    }
  }
  return patch;
}

export function createNegotiatingPatch(
  nextSessionEpoch: number,
  renegotiateCount: number,
  isRenegotiate: boolean,
): MutableStatePatch {
  return {
    phase: 'negotiating',
    sessionEpoch: nextSessionEpoch,
    loading: true,
    error: '',
    ended: false,
    buffering: false,
    renegotiateCount: isRenegotiate ? renegotiateCount + 1 : renegotiateCount,
  };
}

export function createAttachingPatch(
  resp: PlaybackSessionResponse,
  selectedAudioIdx: number | undefined,
  selectedSubIdx: number,
): MutableStatePatch {
  return {
    phase: 'attaching',
    loading: false,
    error: '',
    session: resp,
    durationMs: resp.duration_ms,
    hlsLevels: [],
    activeHlsLevelIdx: -1,
    videoHeightPx: 0,
    selectedAudioIdx,
    selectedSubIdx,
  };
}

export function computeVolumeChange(nextVol: number): { volume: number; muted: boolean } {
  const clamped = Math.round(Math.min(1, Math.max(0, nextVol)) * 100) / 100;
  return { volume: clamped, muted: clamped === 0 };
}

export function computeToggleMute(
  currentMuted: boolean,
  currentVolume: number,
): { volume: number; muted: boolean; volumeChanged: boolean } {
  const nextMuted = !currentMuted;
  if (!nextMuted && currentVolume === 0) {
    return { volume: 0.5, muted: false, volumeChanged: true };
  }
  return { volume: currentVolume, muted: nextMuted, volumeChanged: false };
}
