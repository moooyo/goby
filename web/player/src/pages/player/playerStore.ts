import {
  api,
  type ItemDetail,
  type ItemSummary,
  type PlaybackSessionResponse,
  type PlaybackStopRequest,
  type RenditionInfo,
} from '../../lib/api.ts';
import { BifThumbnailCache, parseBif } from '../../lib/bif.ts';
import { buildClientCapability } from '../../lib/capabilities.ts';
import { supportsDirectRanges } from '../../lib/directRange.ts';
import { secondsToMs } from '../../lib/format.ts';
import { detectNativeMseEngine } from '../../lib/mediaframe/msePlayer.ts';
import {
  computeRetryResumeTargetMs,
  formatVideoMediaError,
  resolveInitialSubtitlePreference,
  resolveNativeFallbackAction,
  resolveRequestedSubIdx,
  shouldRefreshExpiredPlaybackSession,
  type VideoMediaErrorLike,
} from '../../lib/playbackHelpers.ts';
import { ScrubCommitTracker } from '../../lib/playbackTuning.ts';
import {
  DEFAULT_USER_PREFS,
  loadLocalPlaybackPrefs,
  matchPreferredTrackIndex,
  saveLocalPlaybackPrefs,
  type LocalPlaybackPrefs,
  type UserPlaybackPrefs,
} from '../../lib/preferences.ts';
import {
  DEFAULT_RENDITION_LADDER,
  resolveSubtitleSwitchAction,
  type HlsLevelSummary,
  type QualityCap,
  type QualityOption,
  type SubtitleSwitchDecision,
} from '../../lib/quality.ts';
import { detectSubtitleCapabilities } from '../../lib/subtitles/subtitleCapabilities.ts';
import {
  loadRememberedTrackChoice,
  matchRememberedAudioTrack,
  matchRememberedSubtitleTrack,
  rememberTrackChoice,
} from '../../lib/trackMemory.ts';
import { resolveNextEpisode, resolvePreviousEpisode } from '../../lib/upNext.ts';
import { PlaybackClock } from './playbackClock.ts';
import {
  BUFFERING_DEBOUNCE_MS,
  HEARTBEAT_INTERVAL_MS,
  resolveStoredQualityCap,
} from './types.ts';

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
  readonly restart: boolean;
}

export interface PlayerState {
  readonly phase: PlaybackPhase;
  readonly mediaEpoch: number;
  readonly sessionEpoch: number;
  readonly sessionAttachedEpoch: number;
  readonly target: PlayerMediaTarget | null;
  readonly loading: boolean;
  readonly error: string;

  readonly item: ItemDetail | null;
  readonly previousEpisode: ItemSummary | null;
  readonly nextEpisode: ItemSummary | null;
  readonly seriesEpisodes: readonly ItemSummary[];

  readonly session: PlaybackSessionResponse | null;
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
  readonly buffering: boolean;
  readonly ended: boolean;
  readonly isPip: boolean;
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
}

export interface PlayerControllerDeps {
  readonly api: PlayerApiLike;
  readonly fetchFn: typeof fetch;
  readonly buildCapability: typeof buildClientCapability;
  readonly detectMseEngine: typeof detectNativeMseEngine;
  readonly detectSubtitleCaps: typeof detectSubtitleCapabilities;
  readonly loadLocalPrefs: typeof loadLocalPlaybackPrefs;
  readonly saveLocalPrefs: typeof saveLocalPlaybackPrefs;
  readonly loadTrackMemory: typeof loadRememberedTrackChoice;
  readonly saveTrackMemory: typeof rememberTrackChoice;
  readonly supportsMseHls: () => boolean;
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

const SEEKED_PROGRESS_DEBOUNCE_MS = 350;
const BIF_PREFETCH_DELAY_MS = 250;

type MutableStatePatch = { -readonly [K in keyof PlayerState]?: PlayerState[K] };

function defaultSupportsMseHls(): boolean {
  return (
    typeof window !== 'undefined' &&
    (typeof window.ManagedMediaSource === 'function' || typeof window.MediaSource === 'function')
  );
}

function createDefaultDeps(overrides?: Partial<PlayerControllerDeps>): PlayerControllerDeps {
  return {
    api,
    fetchFn: (...args) => globalThis.fetch(...args),
    buildCapability: buildClientCapability,
    detectMseEngine: detectNativeMseEngine,
    detectSubtitleCaps: detectSubtitleCapabilities,
    loadLocalPrefs: loadLocalPlaybackPrefs,
    saveLocalPrefs: saveLocalPlaybackPrefs,
    loadTrackMemory: loadRememberedTrackChoice,
    saveTrackMemory: rememberTrackChoice,
    supportsMseHls: defaultSupportsMseHls,
    now: () => Date.now(),
    setTimeout: (fn, ms) => globalThis.setTimeout(fn, ms),
    clearTimeout: (handle) => globalThis.clearTimeout(handle),
    setInterval: (fn, ms) => globalThis.setInterval(fn, ms),
    clearInterval: (handle) => globalThis.clearInterval(handle),
    ...overrides,
  };
}

function createInitialState(localPrefs: LocalPlaybackPrefs): PlayerState {
  const initialQualityCap = resolveStoredQualityCap(
    localPrefs.qualityCap,
    DEFAULT_RENDITION_LADDER,
  );
  return {
    phase: 'idle',
    mediaEpoch: 0,
    sessionEpoch: 0,
    sessionAttachedEpoch: 0,
    target: null,
    loading: true,
    error: '',

    item: null,
    previousEpisode: null,
    nextEpisode: null,
    seriesEpisodes: [],

    session: null,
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
    buffering: false,
    ended: false,
    isPip: false,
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

function formatAssetKey(target: PlayerMediaTarget | null): string {
  if (!target) return '';
  return `${target.itemId}:${target.assetId ?? 0}:${target.versionId ?? 0}`;
}

/**
 * Framework-agnostic playback state machine and orchestration store.
 *
 * Designed for direct consumption via React's `useSyncExternalStore` and pure
 * headless unit testing without React or a DOM. All async operations (item
 * metadata, series episodes, session negotiation, native MSE attach callbacks,
 * and BIF trickplay fetches) are guarded by monotonic `mediaEpoch` /
 * `sessionEpoch` counters so stale responses can never race.
 */
export class PlayerController {
  readonly playbackClock = new PlaybackClock();
  readonly scrubTracker = new ScrubCommitTracker();

  private readonly deps: PlayerControllerDeps;
  private readonly listeners = new Set<() => void>();
  private state: PlayerState;
  private prefs: UserPlaybackPrefs;
  private callbacks: PlayerControllerCallbacks;

  private capabilitiesAbort: AbortController | null = null;
  private capabilitiesLoaded = false;
  private itemAbort: AbortController | null = null;
  private episodesAbort: AbortController | null = null;
  private sessionAbort: AbortController | null = null;
  private bifAbort: AbortController | null = null;

  private bufferingTimer: TimerHandle | null = null;
  private seekedProgressTimer: TimerHandle | null = null;
  private bifPrefetchTimer: TimerHandle | null = null;
  private heartbeatTimer: TimerHandle | null = null;

  private bifCache: BifThumbnailCache | null = null;
  private bifFetchKey = '';

  private nativePlayer: NativePlayerHandle | null = null;
  private nativePlayerEpoch = -1;

  private prefTracksApplied = false;
  private seriesMemoryApplied = false;
  private subPreferenceTouched = false;
  private userAudioTouched = false;
  private userSubTouched = false;
  private pendingInitialAudioTrackIdx: number | undefined = undefined;
  private resumeTargetMs: number | undefined = undefined;
  private latestPosMs = 0;
  private latestDurMs = 0;
  private createOp = '';
  private intentRevision = 0;
  private eventSeq = 0;
  private presented = false;
  private presentedEpoch = -1;
  private directFailed = false;
  private planRefreshUsed = false;
  private rejectedWasm = new Set<string>();
  private activeSession: PlaybackSessionResponse | null = null;
  private refreshedGrant: string | null = null;
  private observedDurationMs = 0;
  private stopped = false;
  private unloadFlushed = false;

  constructor(options: PlayerControllerOptions = {}) {
    this.deps = createDefaultDeps(options.deps);
    this.prefs = options.prefs ?? DEFAULT_USER_PREFS;
    this.callbacks = options.callbacks ?? {};
    this.state = createInitialState(this.deps.loadLocalPrefs());
  }

  readonly subscribe = (listener: () => void): (() => void) => {
    this.listeners.add(listener);
    return () => {
      this.listeners.delete(listener);
    };
  };

  readonly getSnapshot = (): PlayerState => this.state;

  setPrefs(prefs: UserPlaybackPrefs): void {
    this.prefs = prefs;
  }

  setCallbacks(callbacks: PlayerControllerCallbacks): void {
    this.callbacks = callbacks;
  }

  readonly getLatestPositionMs = (): number => this.latestPosMs;

  readonly getLatestDurationMs = (): number => this.latestDurMs;

  toPresentationMs(elementSec: number): number {
    const local = Math.max(0, secondsToMs(elementSec) - (this.activeSession?.native_stream?.preroll_ms ?? 0));
    const length = this.activeSession?.part_duration_ms ?? (this.latestDurMs || Number.MAX_SAFE_INTEGER);
    return (this.activeSession?.part_offset_ms ?? 0) + Math.min(local, length);
  }

  toElementSec(logicalMs: number): number {
    const length = this.activeSession?.part_duration_ms ?? (this.latestDurMs || Number.MAX_SAFE_INTEGER);
    const position = Math.min(length, Math.max(0, logicalMs - (this.activeSession?.part_offset_ms ?? 0)));
    return (position + (this.activeSession?.native_stream?.preroll_ms ?? 0)) / 1000;
  }

  isCurrentPart(logicalMs: number): boolean {
    const session = this.activeSession;
    if (!session?.part_duration_ms) return true;
    const offset = session.part_offset_ms ?? 0;
    return logicalMs >= offset && (logicalMs < offset + session.part_duration_ms ||
      (logicalMs === session.duration_ms && offset + session.part_duration_ms === session.duration_ms));
  }

  seekPresentation(video: Pick<HTMLVideoElement, 'currentTime'>, targetMs: number): void {
    if (!Number.isFinite(targetMs)) return;
    const position = Math.min(this.latestDurMs || Number.MAX_SAFE_INTEGER, Math.max(0, Math.round(targetMs)));
    if (!this.isCurrentPart(position) || (this.state.phase === 'negotiating' && this.activeSession?.part_version_id)) {
      this.switchPart(position);
      return;
    }
    video.currentTime = this.toElementSec(position);
    this.recordPositionMs(position);
  }

  private switchPart(position: number): void {
    this.resumeTargetMs = position;
    this.directFailed = false;
    this.recordPositionMs(position);
    this.startNegotiation(true);
  }

  toSourceMs(logicalMs: number): number {
    return logicalMs - (this.activeSession?.part_offset_ms ?? 0) + (this.activeSession?.source_start_ms ?? 0);
  }

  getResumeTargetMs(): number | undefined {
    return this.resumeTargetMs;
  }

  getBifCache(): BifThumbnailCache | null {
    return this.bifCache;
  }

  isForceTranscodeActive(): boolean {
    const key = formatAssetKey(this.state.target);
    return key !== '' && this.state.forceTranscodeAssetKey === key;
  }

  /**
   * Fetches the canonical server rendition ladder once for quality switching.
   */
  loadCapabilities(): void {
    if (this.capabilitiesLoaded || this.capabilitiesAbort) return;
    const controller = new AbortController();
    this.capabilitiesAbort = controller;
    void this.deps.api
      .getPlaybackCapabilities(controller.signal)
      .then((caps) => {
        if (controller.signal.aborted) return;
        this.capabilitiesLoaded = true;
        if (caps.rendition_ladder && caps.rendition_ladder.length > 0) {
          this.patchState({ renditionLadder: caps.rendition_ladder });
        }
      })
      .catch(() => undefined)
      .finally(() => {
        if (this.capabilitiesAbort === controller) {
          this.capabilitiesAbort = null;
        }
      });
  }

  /**
   * Loads a new media target (or switches episodes without unmounting).
   * Transitions `-> loading_item -> negotiating` and starts item metadata and
   * 1-RTT playback session bootstrap in parallel.
   */
  loadMedia(target: PlayerMediaTarget): void {
    if (this.activeSession) {
      this.sendStopOnce();
    }

    this.abortMediaRequests();
    this.clearAllTimers();
    this.disposeBifCache();
    this.scrubTracker.reset();
    this.playbackClock.reset(0);

    this.nativePlayer = null;
    this.nativePlayerEpoch = -1;
    this.prefTracksApplied = false;
    this.seriesMemoryApplied = false;
    this.subPreferenceTouched = false;
    this.userAudioTouched = false;
    this.userSubTouched = false;
    this.pendingInitialAudioTrackIdx = undefined;
    this.resumeTargetMs = target.restart ? 0 : undefined;
    this.latestPosMs = 0;
    this.latestDurMs = 0;
    this.activeSession = null;
    this.directFailed = false;
    this.planRefreshUsed = false;
    this.rejectedWasm.clear();
    this.createOp = '';
    this.refreshedGrant = null;
    this.observedDurationMs = 0;
    this.stopped = false;
    this.unloadFlushed = false;

    const nextMediaEpoch = this.state.mediaEpoch + 1;
    this.patchState({
      phase: 'loading_item',
      mediaEpoch: nextMediaEpoch,
      target,
      loading: true,
      error: '',
      item: null,
      previousEpisode: null,
      nextEpisode: null,
      seriesEpisodes: [],
      session: null,
      sessionAttachedEpoch: 0,
      hlsLevels: [],
      activeHlsLevelIdx: -1,
      videoHeightPx: 0,
      selectedAudioIdx: undefined,
      negotiatedAudioIdx: undefined,
      selectedSubIdx: -1,
      secondarySubIdx: -1,
      subtitleOffsetMs: 0,
      paused: true,
      buffering: false,
      ended: false,
      durationMs: 0,
    });

    this.fetchItemMetadata(target.itemId, nextMediaEpoch);
    this.startNegotiation(false);
  }

  /**
   * Requests a fresh playback session renegotiation (e.g., subtitle client
   * fallback or manual retry), preserving the current playback position or
   * initial resume target.
   */
  readonly requestRenegotiate = (): void => {
    if (!this.state.target) return;
    this.clearBuffering();
    this.resumeTargetMs = computeRetryResumeTargetMs({
      hasSession: this.state.session !== null,
      latestPosMs: this.latestPosMs,
      currentResumeTargetMs: this.resumeTargetMs,
    });
    this.startNegotiation(true);
  };

  /**
   * Retries a failed playback session or attachment error.
   */
  readonly retry = (): void => {
    this.requestRenegotiate();
  };

  /**
   * Selects an audio track, using zero-RTT MSE hot-switching when available and
   * falling back to session renegotiation otherwise.
   */
  selectAudioTrack(nextIdx: number): AudioTrackSwitchResult {
    this.userAudioTouched = true;
    const track = this.state.session?.audio_tracks.find((t) => t.index === nextIdx);
    const label = track?.title || track?.language?.toUpperCase() || `Track ${nextIdx}`;

    if (track && this.state.target) {
      this.deps.saveTrackMemory({
        itemId: this.state.target.itemId,
        seriesId: this.state.item?.series_id,
        audio: {
          language: track.language,
          title: track.title,
          codec: track.codec,
          channels: track.channels,
        },
      });
    }

    if (
      this.nativePlayer &&
      this.nativePlayerEpoch === this.state.sessionEpoch &&
      this.nativePlayer.selectAudioTrack(nextIdx)
    ) {
      this.patchState({ selectedAudioIdx: nextIdx });
      return { mode: 'hot_switch', label };
    }

    this.resumeTargetMs = computeRetryResumeTargetMs({
      hasSession: this.state.session !== null,
      latestPosMs: this.latestPosMs,
      currentResumeTargetMs: this.resumeTargetMs,
    });
    this.patchState({
      selectedAudioIdx: nextIdx,
      negotiatedAudioIdx: nextIdx,
    });
    if (this.state.target) {
      this.startNegotiation(true);
    }
    return { mode: 'renegotiate', label };
  }

  /**
   * Selects a subtitle track (`-1` for off), persisting track memory and
   * renegotiating only when server burn-in or missing external URLs require it.
   */
  selectSubtitleTrack(nextIdx: number): SubtitleTrackSwitchResult {
    this.subPreferenceTouched = true;
    this.userSubTouched = true;

    const patch: MutableStatePatch = { selectedSubIdx: nextIdx };
    if (nextIdx >= 0 && nextIdx === this.state.secondarySubIdx) {
      patch.secondarySubIdx = -1;
    }
    this.patchState(patch);

    if (this.state.target) {
      if (nextIdx < 0) {
        this.deps.saveTrackMemory({
          itemId: this.state.target.itemId,
          seriesId: this.state.item?.series_id,
          subtitle: { off: true },
        });
      } else {
        const chosen = this.state.session?.subtitle_tracks.find((t) => t.index === nextIdx);
        if (chosen) {
          this.deps.saveTrackMemory({
            itemId: this.state.target.itemId,
            seriesId: this.state.item?.series_id,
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
    }

    const subCaps = this.deps.detectSubtitleCaps();
    const decision = resolveSubtitleSwitchAction({
      nextIdx,
      session: this.state.session,
      clientAssEnabled: subCaps.ass,
      clientPgsEnabled: subCaps.pgs,
      clientVobSubEnabled: subCaps.vobsub,
    });

    if (decision.mode === 'renegotiate' && this.state.target) {
      this.resumeTargetMs = computeRetryResumeTargetMs({
        hasSession: this.state.session !== null,
        latestPosMs: this.latestPosMs,
        currentResumeTargetMs: this.resumeTargetMs,
      });
      this.startNegotiation(true);
      return { mode: 'renegotiate', reason: decision.reason };
    }

    return { mode: 'client', reason: decision.reason };
  }

  readonly setSecondarySubtitleTrack = (nextIdx: number): void => {
    this.patchState({ secondarySubIdx: nextIdx });
  };

  setSubtitleOffsetMs(nextMs: number): number {
    const clamped = Math.max(-30_000, Math.min(30_000, Math.round(nextMs)));
    this.patchState({ subtitleOffsetMs: clamped });
    return clamped;
  }

  readonly adjustSubtitleOffsetMs = (deltaMs: number): number => {
    return this.setSubtitleOffsetMs(this.state.subtitleOffsetMs + deltaMs);
  };

  readonly resetSubtitleOffsetMs = (): void => {
    this.patchState({ subtitleOffsetMs: 0 });
  };

  /**
   * Sets or clears the server quality cap and renegotiates if a media target is
   * active.
   */
  selectQualityCap(cap: QualityCap | null): void {
    const nextId = cap ? cap.id : 'auto';
    if (nextId === 'auto' || nextId.startsWith('rung:')) {
      this.deps.saveLocalPrefs({ qualityCap: nextId });
    }
    this.resumeTargetMs = computeRetryResumeTargetMs({
      hasSession: this.state.session !== null,
      latestPosMs: this.latestPosMs,
      currentResumeTargetMs: this.resumeTargetMs,
    });
    this.patchState({
      qualityCap: cap,
      selectedQualityId: nextId,
    });
    if (this.state.target) {
      this.startNegotiation(true);
    }
  }

  /**
   * Selects a quality option from the built ladder, preferring instant ABR
   * variant locking when supported and falling back to server cap renegotiation.
   */
  selectQualityOption(opt: QualityOption): QualitySwitchResult {
    const activeNative =
      this.nativePlayer && this.nativePlayerEpoch === this.state.sessionEpoch
        ? this.nativePlayer
        : null;

    if (opt.id === 'auto') {
      this.deps.saveLocalPrefs({ qualityCap: 'auto' });
      if (this.state.qualityCap !== null) {
        this.resumeTargetMs = computeRetryResumeTargetMs({
          hasSession: this.state.session !== null,
          latestPosMs: this.latestPosMs,
          currentResumeTargetMs: this.resumeTargetMs,
        });
        this.patchState({
          selectedQualityId: 'auto',
          qualityCap: null,
        });
        if (this.state.target) {
          this.startNegotiation(true);
        }
        return { mode: 'renegotiate', label: 'Auto' };
      }
      this.patchState({ selectedQualityId: 'auto' });
      activeNative?.selectVideoVariant('auto');
      return { mode: 'instant', label: 'Auto' };
    }

    if (opt.id.startsWith('rung:')) {
      this.deps.saveLocalPrefs({ qualityCap: opt.id });
    }

    if (opt.hlsLevelIndex !== undefined && activeNative) {
      if (activeNative.selectVideoVariant(opt.hlsLevelIndex)) {
        this.patchState({
          activeHlsLevelIdx: opt.hlsLevelIndex,
          selectedQualityId: opt.id,
        });
        return { mode: 'instant', label: opt.label };
      }
    }

    this.resumeTargetMs = computeRetryResumeTargetMs({
      hasSession: this.state.session !== null,
      latestPosMs: this.latestPosMs,
      currentResumeTargetMs: this.resumeTargetMs,
    });
    this.patchState({
      selectedQualityId: opt.id,
      qualityCap: {
        id: opt.id,
        width: opt.width ?? 0,
        height: opt.height ?? 0,
        bitrateBps: opt.bitrateBps ?? 0,
      },
    });
    if (this.state.target) {
      this.startNegotiation(true);
    }
    return { mode: 'renegotiate', label: opt.label };
  }

  setVolume(nextVol: number): { volume: number; muted: boolean } {
    const clamped = Math.round(Math.min(1, Math.max(0, nextVol)) * 100) / 100;
    const nextMuted = clamped === 0;
    this.deps.saveLocalPrefs({ volume: clamped, muted: nextMuted });
    this.patchState({ volume: clamped, muted: nextMuted });
    return { volume: clamped, muted: nextMuted };
  }

  setMuted(muted: boolean): void {
    this.deps.saveLocalPrefs({ muted });
    this.patchState({ muted });
  }

  toggleMute(
    currentMuted = this.state.muted,
    currentVolume = this.state.volume,
  ): { volume: number; muted: boolean } {
    const nextMuted = !currentMuted;
    let nextVolume = currentVolume;
    if (!nextMuted && currentVolume === 0) {
      nextVolume = 0.5;
      this.deps.saveLocalPrefs({ volume: nextVolume, muted: false });
    } else {
      this.deps.saveLocalPrefs({ muted: nextMuted });
    }
    this.patchState({ volume: nextVolume, muted: nextMuted });
    return { volume: nextVolume, muted: nextMuted };
  }

  updatePlaybackRate(nextRate: number): void {
    this.deps.saveLocalPrefs({ playbackRate: nextRate });
    this.patchState({ playbackRate: nextRate });
  }

  readonly setPip = (isPip: boolean): void => {
    this.patchState({ isPip });
  };

  setActiveHlsLevelIdx(idx: number): void {
    this.patchState({ activeHlsLevelIdx: idx });
  }

  setVideoHeightPx(heightPx: number): void {
    if (heightPx > 0) {
      this.patchState({ videoHeightPx: heightPx });
    }
  }

  setError(message: string): void {
    this.clearBuffering();
    this.stopHeartbeat();
    this.patchState({
      phase: message ? 'error' : this.state.phase,
      loading: false,
      error: message,
    });
  }

  recordPositionMs(positionMs: number): void {
    const safeMs = Number.isFinite(positionMs) ? Math.max(0, Math.round(positionMs)) : 0;
    this.latestPosMs = safeMs;
    this.playbackClock.emit(safeMs);
  }

  registerNativePlayer(epoch: number, player: NativePlayerHandle): boolean {
    if (epoch !== this.state.sessionEpoch) {
      return false;
    }
    this.nativePlayer = player;
    this.nativePlayerEpoch = epoch;
    return true;
  }

  unregisterNativePlayer(player: NativePlayerHandle): void {
    if (this.nativePlayer === player) {
      this.nativePlayer = null;
      this.nativePlayerEpoch = -1;
    }
  }

  consumePendingInitialAudioTrackIdx(epoch: number): number | undefined {
    if (epoch !== this.state.sessionEpoch) {
      return undefined;
    }
    const idx = this.pendingInitialAudioTrackIdx;
    this.pendingInitialAudioTrackIdx = undefined;
    return idx;
  }

  handleAttachReady(
    epoch: number,
    variants?: readonly { width: number; height: number; bitrate_bps: number }[],
  ): void {
    if (epoch !== this.state.sessionEpoch) return;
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
    this.patchState(patch);
  }

  handleNativeVideoLoadedMetadata(epoch: number, durationSec: number, videoHeight: number): void {
    if (epoch !== this.state.sessionEpoch) return;
    const patch: MutableStatePatch = {};
    if (Number.isFinite(durationSec) && durationSec > 0) {
      this.onVideoDurationChange(secondsToMs(durationSec));
    }
    if (videoHeight > 0) {
      patch.videoHeightPx = videoHeight;
    }
    if (this.state.phase === 'attaching') {
      patch.phase = 'ready';
      patch.loading = false;
    }
    if (Object.keys(patch).length > 0) {
      this.patchState(patch);
    }
  }

  handleVideoVariantChanged(
    epoch: number,
    variant: { readonly height: number },
    index: number,
  ): void {
    if (epoch !== this.state.sessionEpoch) return;
    const patch: MutableStatePatch = { activeHlsLevelIdx: index };
    if (variant.height > 0) {
      patch.videoHeightPx = variant.height;
    }
    this.patchState(patch);
  }

  private recoverPlan(session: PlaybackSessionResponse, detail?: { httpStatus?: number; code?: string }): boolean {
    if (detail?.code === 'wasm_decode_failed') {
      const idx = this.state.selectedAudioIdx ?? session.selected_audio_idx;
      const codec = session.audio_tracks.find((track) => track.index === idx)?.codec.toLowerCase();
      if (!codec || this.rejectedWasm.has(codec)) return false;
      this.rejectedWasm.add(codec);
      this.patchState({ negotiatedAudioIdx: idx });
    } else if ((detail?.httpStatus === 409 || detail?.httpStatus === 404) && !this.planRefreshUsed) {
      this.planRefreshUsed = true;
    } else {
      return false;
    }
    this.resumeTargetMs = this.latestPosMs;
    this.startNegotiation(true);
    return true;
  }

  handleNativeFallback(
    epoch: number,
    reason: string,
    detail: { readonly httpStatus?: number; readonly code?: string } | undefined,
    supportsNativeHls: boolean,
  ): NativeFallbackOutcome {
    if (epoch !== this.state.sessionEpoch || !this.state.session) {
      return 'ignored';
    }
    this.nativePlayer = null;
    this.nativePlayerEpoch = -1;

    const session = this.state.session;
    if (this.recoverPlan(session, detail)) return 'renegotiating';
    if (
      shouldRefreshExpiredPlaybackSession({
        httpStatus: detail?.httpStatus,
        expiresAtUnixMs: session.expires_at_unix_ms,
        alreadyRefreshed: this.refreshedGrant === session.ticket,
        nowMs: this.deps.now(),
      })
    ) {
      this.refreshedGrant = session.ticket;
      this.resumeTargetMs = this.latestPosMs > 0 ? this.latestPosMs : session.position_ms;
      this.startNegotiation(true);
      return 'renegotiating';
    }

    const action = resolveNativeFallbackAction({
      reason,
      httpStatus: detail?.httpStatus,
      tier: session.tier,
      forceTranscode: this.isForceTranscodeActive(),
      supportsNativeHls,
    });

    if (action.kind === 'force_transcode') {
      this.resumeTargetMs = this.latestPosMs > 0 ? this.latestPosMs : session.position_ms;
      this.patchState({ forceTranscodeAssetKey: formatAssetKey(this.state.target) });
      this.startNegotiation(true);
      return 'renegotiating';
    }

    if (action.kind === 'safari_hls') {
      return 'safari_hls';
    }

    this.setError(action.message);
    return 'error';
  }

  handleNativeError(
    epoch: number,
    message: string,
    detail?: { readonly httpStatus?: number; readonly code?: string },
  ): 'renegotiating' | 'error' | 'ignored' {
    if (epoch !== this.state.sessionEpoch || !this.state.session) {
      return 'ignored';
    }
    this.nativePlayer = null;
    this.nativePlayerEpoch = -1;

    const session = this.state.session;
    if (this.recoverPlan(session, detail)) return 'renegotiating';
    if (
      shouldRefreshExpiredPlaybackSession({
        httpStatus: detail?.httpStatus,
        expiresAtUnixMs: session.expires_at_unix_ms,
        alreadyRefreshed: this.refreshedGrant === session.ticket,
        nowMs: this.deps.now(),
      })
    ) {
      this.refreshedGrant = session.ticket;
      this.resumeTargetMs = this.latestPosMs > 0 ? this.latestPosMs : session.position_ms;
      this.startNegotiation(true);
      return 'renegotiating';
    }

    this.setError(`Playback error (${message}).`);
    return 'error';
  }

  handleVideoElementError(epoch: number, mediaError: VideoMediaErrorLike | null | undefined): void {
    this.clearBuffering();
    if (epoch !== this.state.sessionEpoch || !this.state.session) return;
    if (this.state.session.tier === 'direct_play' && !this.directFailed &&
        (mediaError?.code === 3 || mediaError?.code === 4) && this.deps.supportsMseHls()) {
      this.directFailed = true;
      this.requestRenegotiate();
      return;
    }
    this.setError(formatVideoMediaError(mediaError));
  }

  clearBuffering(): void {
    if (this.bufferingTimer !== null) {
      this.deps.clearTimeout(this.bufferingTimer);
      this.bufferingTimer = null;
    }
    if (this.state.buffering) {
      this.patchState({ buffering: false });
    }
  }

  scheduleBuffering(): void {
    if (this.bufferingTimer !== null) return;
    this.bufferingTimer = this.deps.setTimeout(() => {
      this.bufferingTimer = null;
      this.patchState({ buffering: true });
    }, BUFFERING_DEBOUNCE_MS);
  }

  confirmPresentation(epoch: number): void {
    const session = this.activeSession;
    if (!session || this.stopped || this.presentedEpoch === epoch || this.state.sessionEpoch !== epoch ||
        this.state.sessionAttachedEpoch !== epoch || this.state.error) return;
    this.presentedEpoch = epoch;
    this.presented = true;
    void this.deps.api.reportProgress({ ...this.nextEvent(session), paused: false }).catch(() => undefined);
  }

  private nextEvent(session: PlaybackSessionResponse) {
    return {
      item_id: session.item_id, asset_id: session.asset_id, tier: session.tier,
      playback_id: session.playback_id, intent_revision: session.intent_revision,
      plan_revision: session.plan_revision, event_seq: ++this.eventSeq,
      position_ms: this.latestPosMs, presented: this.presented,
    };
  }

  onVideoPlay(): void {
    if (this.stopped && this.state.ended) {
      this.resumeTargetMs = 0;
      this.startNegotiation(true);
      return;
    }
    const patch: MutableStatePatch = { paused: false, ended: false };
    if (this.state.phase === 'attaching') {
      patch.phase = 'ready';
      patch.loading = false;
    }
    this.patchState(patch);
  }

  onVideoPause(): void {
    if (this.stopped) return;
    this.clearBuffering();
    this.patchState({ paused: true });
    const session = this.state.session;
    if (session) {
      void this.deps.api
        .reportProgress({
          ...this.nextEvent(session),
          paused: true,
        })
        .catch(() => undefined);
    }
  }

  onVideoWaiting(): void {
    this.scheduleBuffering();
  }

  onVideoPlaying(): void {
    this.clearBuffering();
    if (this.state.phase === 'attaching') {
      this.patchState({ phase: 'ready', loading: false });
    }
  }

  onVideoCanPlay(): void {
    this.clearBuffering();
    if (this.state.phase === 'attaching') {
      this.patchState({ phase: 'ready', loading: false });
    }
  }

  onVideoTimeUpdate(positionMs: number): void {
    if (this.state.phase !== 'negotiating' && !this.scrubTracker.isDragging()) {
      this.recordPositionMs(positionMs);
    }
  }

  onVideoDurationChange(durationMs: number): void {
    if (Number.isFinite(durationMs) && durationMs > 0) {
      this.observedDurationMs = Math.max(0, Math.round(durationMs) - (this.activeSession?.native_stream?.preroll_ms ?? 0));
      // A truncated MediaSource can shorten element.duration before firing ended.
      if (!this.activeSession?.duration_ms) {
        this.latestDurMs = this.observedDurationMs;
        this.patchState({ durationMs: this.latestDurMs });
      }
    }
  }

  onVideoResize(videoHeight: number): void {
    if (videoHeight > 0) {
      this.patchState({ videoHeightPx: videoHeight });
    }
  }

  onVideoSeeked(
    positionMs: number,
    isEnded: boolean,
    isPaused: boolean,
    getPaused?: () => boolean,
  ): void {
    this.clearBuffering();
    this.recordPositionMs(positionMs);
    if (!isEnded && this.state.ended) {
      this.patchState({ ended: false });
    }
    const targetSession = this.state.session;
    if (!targetSession || this.stopped || isEnded) return;

    const capturedSessionEpoch = this.state.sessionEpoch;
    if (this.seekedProgressTimer !== null) {
      this.deps.clearTimeout(this.seekedProgressTimer);
    }
    this.seekedProgressTimer = this.deps.setTimeout(() => {
      this.seekedProgressTimer = null;
      if (this.state.sessionEpoch !== capturedSessionEpoch) return;
      void this.deps.api
        .reportProgress({
          ...this.nextEvent(targetSession),
          paused: getPaused ? getPaused() : isPaused,
        })
        .catch(() => undefined);
    }, SEEKED_PROGRESS_DEBOUNCE_MS);
  }

  onVideoEnded(elementTimeSec?: number): void {
    if (this.stopped || !this.activeSession || this.state.sessionAttachedEpoch !== this.state.sessionEpoch) return;
    this.clearBuffering();
    const duration = this.activeSession.duration_ms;
    const length = this.activeSession.part_duration_ms ?? duration;
    const end = (this.activeSession.part_offset_ms ?? 0) + length;
    const last = elementTimeSec === undefined ? this.latestPosMs : this.toPresentationMs(elementTimeSec);
    const tolerance = Math.min(500, Math.ceil(length * 0.02));
    if (this.state.error || !length || last + tolerance < end ||
        (this.observedDurationMs > 0 && this.observedDurationMs + tolerance < length)) {
      this.recordPositionMs(last);
      this.setError(this.state.error || 'Playback ended before the expected end of this item.');
      this.sendStopOnce();
      return;
    }
    if (end < duration) {
      this.switchPart(end);
      return;
    }
    this.patchState({ paused: true, ended: true });
    this.recordPositionMs(this.latestDurMs);
    this.sendStopOnce();
  }

  async toggleWatched(): Promise<{ watched: boolean } | null> {
    const item = this.state.item;
    if (!item) return null;
    const epoch = this.state.mediaEpoch;
    const updated = await this.deps.api.setWatched(item.id, !item.user_state.watched);
    if (epoch === this.state.mediaEpoch && this.state.item?.id === item.id) {
      this.patchState({
        item: {
          ...this.state.item,
          user_state: { ...this.state.item.user_state, watched: updated.watched },
        },
      });
    }
    this.callbacks.onStateChanged?.();
    return { watched: updated.watched };
  }

  async toggleFavorite(): Promise<{ favorite: boolean } | null> {
    const item = this.state.item;
    if (!item) return null;
    const epoch = this.state.mediaEpoch;
    const updated = await this.deps.api.setFavorite(item.id, !item.user_state.favorite);
    if (epoch === this.state.mediaEpoch && this.state.item?.id === item.id) {
      this.patchState({
        item: {
          ...this.state.item,
          user_state: { ...this.state.item.user_state, favorite: updated.favorite },
        },
      });
    }
    this.callbacks.onStateChanged?.();
    return { favorite: updated.favorite };
  }

  readonly ensureBifLoaded = (): void => {
    const session = this.state.session;
    if (!session || !session.asset_id || !session.ticket) return;
    const key = `${session.asset_id}:${session.media_revision}`;
    if (this.bifFetchKey === key) return;
    this.bifFetchKey = key;

    let bifUrl: string;
    try {
      bifUrl = this.deps.api.getTrickplayBifUrl(session.asset_id, session.ticket);
    } catch {
      return;
    }

    const controller = new AbortController();
    this.bifAbort = controller;
    const epoch = this.state.mediaEpoch;

    void (async () => {
      try {
        const resp = await this.deps.fetchFn(bifUrl, {
          signal: controller.signal,
          credentials: 'omit',
        });
        if (!resp.ok) return;
        const buf = await resp.arrayBuffer();
        if (controller.signal.aborted || this.state.mediaEpoch !== epoch) return;
        const archive = parseBif(buf);
        if (archive.frames.length === 0) return;
        this.bifCache?.dispose();
        this.bifCache = new BifThumbnailCache(archive);
        this.patchState({ bifReadyNonce: this.state.bifReadyNonce + 1 });
      } catch {
        // Ignore network/abort/parse errors; scrubbing still works without thumbnails.
      }
    })();
  };

  readonly scheduleBifPrefetch = (): void => {
    if (!this.state.session || this.bifFetchKey !== '') return;
    if (this.bifPrefetchTimer !== null) return;
    this.bifPrefetchTimer = this.deps.setTimeout(() => {
      this.bifPrefetchTimer = null;
      this.ensureBifLoaded();
    }, BIF_PREFETCH_DELAY_MS);
  };

  readonly sendStopOnce = (): void => {
    if (this.stopped) return;
    const active = this.activeSession;
    if (!active) return;
    this.stopped = true;
    this.stopHeartbeat();
    if (this.seekedProgressTimer !== null) {
      this.deps.clearTimeout(this.seekedProgressTimer);
      this.seekedProgressTimer = null;
    }
    const event: PlaybackStopRequest = {
      ...this.nextEvent(active),
      terminal_op_id: `${active.playback_id}:${this.eventSeq}`,
      reason: this.state.error ? 'error' : !this.presented ? 'aborted' : this.state.ended ? 'completed' : 'normal',
      duration_ms: active.duration_ms,
    };
    void this.commitStop(event);
  };

  private async commitStop(event: PlaybackStopRequest): Promise<void> {
    for (let attempt = 0; attempt < 3; attempt++) {
      try {
        await this.deps.api.reportStop(event);
      } catch (err) {
        const status = (err as { status?: number } | null)?.status;
        if (attempt === 2 || (status && status < 500 && status !== 429)) return;
        await new Promise<void>((resolve) => this.deps.setTimeout(resolve, 250 * 2 ** attempt));
        continue;
      }
      this.callbacks.onStateChanged?.();
      return;
    }
  }

  readonly flushProgressOnUnload = (): void => {
    if (this.unloadFlushed || this.stopped) return;
    const active = this.activeSession;
    if (!active) return;
    this.unloadFlushed = true;
    this.deps.api.reportProgressKeepalive({
      ...this.nextEvent(active),
      paused: true,
    });
  };

  /**
   * Stops playback, reports final stop once, cancels all in-flight requests and
   * timers, and releases BIF object URLs. Calling `loadMedia()` again after
   * `dispose()` cleanly starts a new epoch (e.g., React StrictMode remounts).
   */
  dispose(): void {
    this.sendStopOnce();
    this.capabilitiesAbort?.abort();
    this.capabilitiesAbort = null;
    this.abortMediaRequests();
    this.clearAllTimers();
    this.disposeBifCache();
    this.scrubTracker.reset();
    this.nativePlayer = null;
    this.nativePlayerEpoch = -1;
    this.activeSession = null;

    this.patchState({
      phase: 'idle',
      mediaEpoch: this.state.mediaEpoch + 1,
      sessionEpoch: this.state.sessionEpoch + 1,
      loading: false,
      buffering: false,
      session: null,
      sessionAttachedEpoch: 0,
      hlsLevels: [],
      activeHlsLevelIdx: -1,
    });
  }

  private fetchItemMetadata(itemId: number, mediaEpoch: number): void {
    const controller = new AbortController();
    this.itemAbort = controller;
    void this.deps.api
      .getItem(itemId, controller.signal)
      .then((detail) => {
        if (controller.signal.aborted || this.state.mediaEpoch !== mediaEpoch) return;
        this.patchState({ item: detail });
        this.applySeriesTrackMemoryIfNeeded();
        if (detail.kind === 'episode' && detail.series_id) {
          this.fetchSeriesEpisodes(detail, detail.series_id, mediaEpoch);
        }
      })
      .catch(() => undefined);
  }

  private fetchSeriesEpisodes(detail: ItemDetail, seriesId: number, mediaEpoch: number): void {
    this.episodesAbort?.abort();
    const controller = new AbortController();
    this.episodesAbort = controller;
    void this.deps.api
      .getSeriesEpisodes(seriesId, undefined, controller.signal)
      .then((resp) => {
        if (controller.signal.aborted || this.state.mediaEpoch !== mediaEpoch) return;
        const eps = resp.items ?? [];
        this.patchState({
          seriesEpisodes: eps,
          previousEpisode: resolvePreviousEpisode(detail, eps),
          nextEpisode: resolveNextEpisode(detail, eps),
        });
      })
      .catch(() => undefined);
  }

  private startNegotiation(isRenegotiate: boolean): void {
    const target = this.state.target;
    if (!target) return;

    this.sessionAbort?.abort();
    this.stopHeartbeat();
    if (this.seekedProgressTimer !== null) {
      this.deps.clearTimeout(this.seekedProgressTimer);
      this.seekedProgressTimer = null;
    }
    this.clearBuffering();

    const controller = new AbortController();
    this.sessionAbort = controller;
    const nextSessionEpoch = this.state.sessionEpoch + 1;
    if (this.stopped || !this.createOp) {
      this.activeSession = null;
      this.createOp = Array.from(crypto.getRandomValues(new Uint32Array(4)), (v) => v.toString(16).padStart(8, '0')).join('');
      this.intentRevision = 0;
      this.eventSeq = 0;
      this.presented = false;
    }
    const intent = ++this.intentRevision;
    this.stopped = false;
    this.unloadFlushed = false;

    this.patchState({
      phase: 'negotiating',
      sessionEpoch: nextSessionEpoch,
      loading: true,
      error: '',
      ended: false,
      buffering: false,
      renegotiateCount: isRenegotiate
        ? this.state.renegotiateCount + 1
        : this.state.renegotiateCount,
    });

    const capability = this.deps.buildCapability({
      supportsMseHls: this.deps.supportsMseHls(),
      supportsNativeHls: this.callbacks.getSupportsNativeHls?.() ?? false,
      maxWidth: this.state.qualityCap?.width,
      maxHeight: this.state.qualityCap?.height,
      maxBitrateBps: this.state.qualityCap?.bitrateBps,
    });

    if (this.directFailed) capability.prefer_cmaf_hls = true;
    if (this.prefs.parallel_downloads > 1) {
      const ranges = supportsDirectRanges();
      if (ranges || this.deps.supportsMseHls()) {
        capability.prefer_parallel_buffering = true;
        capability.supports_direct_ranges = ranges;
      }
    }
    if (this.rejectedWasm.size && capability.client_wasm_audio_codecs) {
      capability.client_wasm_audio_codecs = capability.client_wasm_audio_codecs.filter((name) => !this.rejectedWasm.has(name));
    }
    const preferredSubIdx = resolveRequestedSubIdx({
      selectedSubIdx: this.state.selectedSubIdx,
      subPreferenceTouched: this.subPreferenceTouched,
      preferredSubLang: this.prefs.preferred_sub_lang,
    });

    const forceTranscode = this.isForceTranscodeActive();
    const versionId = this.activeSession?.part_version_id ?? target.versionId;
    const crossing = this.activeSession?.part_version_id && this.resumeTargetMs !== undefined &&
      !this.isCurrentPart(this.resumeTargetMs);

    void this.deps.api
      .startPlaybackSession(
        {
          item_id: target.itemId,
          selection: target.assetId ? 'asset' : versionId ? 'version' : 'auto',
          version_id: versionId,
          require_subtitle: this.userSubTouched && preferredSubIdx !== undefined && preferredSubIdx >= 0,
          create_op_id: this.activeSession ? undefined : this.createOp,
          playback_id: this.activeSession?.playback_id,
          intent_revision: intent,
          asset_id: target.assetId,
          track_source_asset_id: crossing ? this.activeSession?.asset_id : undefined,
          preferred_audio_idx: crossing ? this.state.selectedAudioIdx : this.state.negotiatedAudioIdx,
          preferred_sub_idx: preferredSubIdx,
          start_position_ms: this.resumeTargetMs,
          force_transcode: forceTranscode || undefined,
          client: capability,
        },
        controller.signal,
      )
      .then((resp) => {
        if (controller.signal.aborted || this.state.sessionEpoch !== nextSessionEpoch) return;
        this.handleSessionNegotiated(resp, target, nextSessionEpoch);
      })
      .catch((err) => {
        if (controller.signal.aborted || this.state.sessionEpoch !== nextSessionEpoch) return;
        this.stopHeartbeat();
        this.patchState({
          phase: 'error',
          loading: false,
          error: err instanceof Error ? err.message : 'Unable to start playback session.',
        });
      });
  }

  private handleSessionNegotiated(
    resp: PlaybackSessionResponse,
    target: PlayerMediaTarget,
    sessionEpoch: number,
  ): void {
    // Preference resolution below may immediately issue another plan request.
    if (resp.part_version_id && this.activeSession && this.activeSession.asset_id !== resp.asset_id) {
      this.patchState({ selectedAudioIdx: resp.selected_audio_idx, negotiatedAudioIdx: resp.selected_audio_idx,
        selectedSubIdx: resp.selected_sub_idx, secondarySubIdx: -1 });
    }
    this.activeSession = resp;
    this.intentRevision = Math.max(this.intentRevision, resp.intent_revision);
    let preferredHotAudioIdx: number | undefined;
    let prefAudioNeedsRenegotiation = false;
    let subNeedsRenegotiation = false;
    let resolvedAudioIdx =
      this.state.selectedAudioIdx === undefined && resp.selected_audio_idx >= 0
        ? resp.selected_audio_idx
        : this.state.selectedAudioIdx;
    let nextSubIdx = this.state.selectedSubIdx;

    if (!this.prefTracksApplied) {
      this.prefTracksApplied = true;
      const knownSeriesId = this.state.item?.series_id;
      if (knownSeriesId) {
        this.seriesMemoryApplied = true;
      }
      const remembered = this.deps.loadTrackMemory(target.itemId, knownSeriesId);
      const prefAudio =
        matchRememberedAudioTrack(resp.audio_tracks, remembered?.audio) ??
        matchPreferredTrackIndex(resp.audio_tracks, this.prefs.preferred_audio_lang);
      if (prefAudio !== undefined && prefAudio !== resp.selected_audio_idx) {
        resolvedAudioIdx = prefAudio;
        const mseEngine = this.deps.detectMseEngine(resp.native_stream);
        const hotAudio = mseEngine
          ? resp.native_stream?.audio_tracks?.find(
              (a) =>
                a.index === prefAudio &&
                mseEngine.ctor.isTypeSupported(`audio/mp4; codecs="${a.codec}"`),
            )
          : undefined;
        if (hotAudio) {
          preferredHotAudioIdx = prefAudio;
        } else {
          prefAudioNeedsRenegotiation = true;
        }
      }

      if (!this.subPreferenceTouched) {
        const subCaps = this.deps.detectSubtitleCaps();
        const rememberedSub = matchRememberedSubtitleTrack(
          resp.subtitle_tracks,
          remembered?.subtitle,
        );
        if (rememberedSub !== undefined) {
          this.subPreferenceTouched = true;
          nextSubIdx = rememberedSub;
          const switchDecision = resolveSubtitleSwitchAction({
            nextIdx: rememberedSub,
            session: resp,
            clientAssEnabled: subCaps.ass,
            clientPgsEnabled: subCaps.pgs,
            clientVobSubEnabled: subCaps.vobsub,
          });
          if (switchDecision.mode === 'renegotiate') {
            subNeedsRenegotiation = true;
          }
        } else {
          const subDecision = resolveInitialSubtitlePreference({
            session: resp,
            preferredSubLang: this.prefs.preferred_sub_lang,
            currentSelectedSubIdx: nextSubIdx,
            clientAssEnabled: subCaps.ass,
            clientPgsEnabled: subCaps.pgs,
            clientVobSubEnabled: subCaps.vobsub,
          });
          if (subDecision.markTouched) {
            this.subPreferenceTouched = true;
          }
          nextSubIdx = subDecision.nextSubIdx;
          if (subDecision.shouldRenegotiate) {
            subNeedsRenegotiation = true;
          }
        }
      }
    } else if (!this.subPreferenceTouched && resp.selected_sub_idx >= 0 && nextSubIdx < 0) {
      nextSubIdx = resp.selected_sub_idx;
    }

    if (prefAudioNeedsRenegotiation || subNeedsRenegotiation) {
      this.resumeTargetMs = resp.position_ms;
      this.patchState({
        selectedAudioIdx: resolvedAudioIdx,
        negotiatedAudioIdx: prefAudioNeedsRenegotiation
          ? resolvedAudioIdx
          : this.state.negotiatedAudioIdx,
        selectedSubIdx: nextSubIdx,
      });
      this.startNegotiation(true);
      return;
    }

    this.observedDurationMs = 0;
    this.pendingInitialAudioTrackIdx = preferredHotAudioIdx;
    this.latestPosMs = resp.position_ms;
    this.latestDurMs = resp.duration_ms;
    this.playbackClock.emit(resp.position_ms);
    this.syncBifForSession(resp);

    this.patchState({
      phase: 'attaching',
      loading: false,
      error: '',
      session: resp,
      sessionAttachedEpoch: sessionEpoch,
      durationMs: resp.duration_ms,
      hlsLevels: [],
      activeHlsLevelIdx: -1,
      videoHeightPx: 0,
      selectedAudioIdx: resolvedAudioIdx,
      selectedSubIdx: nextSubIdx,
    });

    this.startHeartbeat(resp);
    this.applySeriesTrackMemoryIfNeeded();
  }

  private applySeriesTrackMemoryIfNeeded(): void {
    const target = this.state.target;
    const seriesId = this.state.item?.series_id;
    const session = this.state.session;
    if (!target || !seriesId || !session || session.item_id !== target.itemId || this.seriesMemoryApplied) {
      return;
    }
    this.seriesMemoryApplied = true;
    const remembered = this.deps.loadTrackMemory(target.itemId, seriesId);
    if (!remembered) return;

    const patch: MutableStatePatch = {};
    let needsRenegotiate = false;

    if (!this.userAudioTouched && remembered.audio) {
      const memAudio = matchRememberedAudioTrack(session.audio_tracks, remembered.audio);
      const currentAudio = this.state.selectedAudioIdx ?? session.selected_audio_idx;
      if (memAudio !== undefined && memAudio !== currentAudio) {
        patch.selectedAudioIdx = memAudio;
        const hotSwitched =
          this.nativePlayer &&
          this.nativePlayerEpoch === this.state.sessionEpoch &&
          this.nativePlayer.selectAudioTrack(memAudio);
        if (!hotSwitched) {
          patch.negotiatedAudioIdx = memAudio;
          needsRenegotiate = true;
        }
      }
    }

    if (!this.userSubTouched && remembered.subtitle) {
      const memSub = matchRememberedSubtitleTrack(session.subtitle_tracks, remembered.subtitle);
      if (memSub !== undefined && memSub !== this.state.selectedSubIdx) {
        this.subPreferenceTouched = true;
        patch.selectedSubIdx = memSub;
        const subCaps = this.deps.detectSubtitleCaps();
        const switchDecision = resolveSubtitleSwitchAction({
          nextIdx: memSub,
          session,
          clientAssEnabled: subCaps.ass,
          clientPgsEnabled: subCaps.pgs,
          clientVobSubEnabled: subCaps.vobsub,
        });
        if (switchDecision.mode === 'renegotiate') {
          needsRenegotiate = true;
        }
      }
    }

    if (Object.keys(patch).length > 0) {
      this.patchState(patch);
    }

    if (needsRenegotiate) {
      this.resumeTargetMs = this.latestPosMs;
      this.startNegotiation(true);
    }
  }

  private syncBifForSession(session: PlaybackSessionResponse | null): void {
    const key = session ? `${session.asset_id}:${session.media_revision}` : '';
    if (this.bifFetchKey !== key) {
      this.disposeBifCache();
      this.scrubTracker.reset();
      this.callbacks.onAssetReset?.();
    }
  }

  private disposeBifCache(): void {
    if (this.bifPrefetchTimer !== null) {
      this.deps.clearTimeout(this.bifPrefetchTimer);
      this.bifPrefetchTimer = null;
    }
    this.bifAbort?.abort();
    this.bifAbort = null;
    this.bifCache?.dispose();
    this.bifCache = null;
    this.bifFetchKey = '';
  }

  private startHeartbeat(session: PlaybackSessionResponse): void {
    this.stopHeartbeat();
    const capturedEpoch = this.state.sessionEpoch;
    this.heartbeatTimer = this.deps.setInterval(() => {
      if (this.state.sessionEpoch !== capturedEpoch) return;
      const playing = this.callbacks.isVideoPlaying
        ? this.callbacks.isVideoPlaying()
        : !this.state.paused && this.state.phase === 'ready';
      if (!playing) return;
      void this.deps.api
        .reportProgress({
          ...this.nextEvent(session),
          paused: false,
        })
        .catch(() => undefined);
    }, HEARTBEAT_INTERVAL_MS);
  }

  private stopHeartbeat(): void {
    if (this.heartbeatTimer !== null) {
      this.deps.clearInterval(this.heartbeatTimer);
      this.heartbeatTimer = null;
    }
  }

  private abortMediaRequests(): void {
    this.itemAbort?.abort();
    this.itemAbort = null;
    this.episodesAbort?.abort();
    this.episodesAbort = null;
    this.sessionAbort?.abort();
    this.sessionAbort = null;
  }

  private clearAllTimers(): void {
    if (this.bufferingTimer !== null) {
      this.deps.clearTimeout(this.bufferingTimer);
      this.bufferingTimer = null;
    }
    if (this.seekedProgressTimer !== null) {
      this.deps.clearTimeout(this.seekedProgressTimer);
      this.seekedProgressTimer = null;
    }
    if (this.bifPrefetchTimer !== null) {
      this.deps.clearTimeout(this.bifPrefetchTimer);
      this.bifPrefetchTimer = null;
    }
    this.stopHeartbeat();
  }

  private patchState(patch: Partial<PlayerState>): void {
    let changed = false;
    for (const key of Object.keys(patch) as (keyof PlayerState)[]) {
      if (!Object.is(this.state[key], patch[key])) {
        changed = true;
        break;
      }
    }
    if (!changed) return;
    this.state = { ...this.state, ...patch };
    for (const listener of this.listeners) {
      listener();
    }
  }
}
