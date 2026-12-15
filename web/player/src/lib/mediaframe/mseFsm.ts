/**
 * Pure, deterministic Finite State Machine for Goby's native MSE / Safari
 * ManagedMediaSource player lifecycle.
 *
 * Strictly side-effect free: zero DOM, zero `window`, zero `setTimeout`,
 * zero `fetch`. All runtime effects are returned as explicit discriminated
 * union values interpreted by `NativeMediaFramePlayer`.
 */

export const MSE_RAPID_SEEK_BURST_WINDOW_MS = 180;
export const MSE_DEFAULT_RAPID_SEEK_DEBOUNCE_MS = 60;

export type MsePhase =
  | 'idle'
  | 'opening'
  | 'ready'
  | 'seeking'
  | 'switching'
  | 'ended'
  | 'fallback'
  | 'destroyed';

export type TrackKind = 'video' | 'audio';

export type TrackPumpPhase = 'disabled' | 'idle' | 'pumping' | 'eos' | 'error';

export type TrackPumpStartMode = 'initial' | 'seek' | 'switch' | 'resume' | 'rewind';

export interface MseFallbackDetail {
  readonly httpStatus?: number;
  readonly code?: string;
  readonly deterministic?: boolean;
}

export interface TrackFsmState {
  readonly kind: TrackKind;
  readonly phase: TrackPumpPhase;
  readonly epoch: number;
  readonly initAppended: boolean;
  readonly queueIdle: boolean;
  readonly supplyCursorSec: number | null;
}

export interface MseSeekFsmState {
  readonly pendingSec: number | null;
  readonly timerActive: boolean;
  readonly lastCommitAtMs: number;
  readonly burstCount: number;
}

export interface MseFsmState {
  readonly phase: MsePhase;
  readonly epoch: number;
  readonly startSec: number;
  readonly hasPlayedFrame: boolean;
  readonly readyNotified: boolean;
  readonly endOfStreamSignaled: boolean;
  readonly activeVideoVariantIdx: number;
  readonly pendingVideoVariantIdx: number | null;
  readonly activeAudioTrackIdx: number;
  readonly pendingAudioTrackIdx: number | null;
  readonly seek: MseSeekFsmState;
  readonly tracks: {
    readonly video: TrackFsmState;
    readonly audio: TrackFsmState;
  };
  readonly fallbackReason: string | null;
}

export interface MseFsmConfig {
  readonly hasVideo: boolean;
  readonly hasAudio: boolean;
  readonly startSec?: number;
  readonly initialVideoVariantIdx?: number;
  readonly initialAudioTrackIdx?: number;
}

export type MseFsmEvent =
  | { readonly type: 'START' }
  | { readonly type: 'SOURCE_OPEN' }
  | { readonly type: 'PLAYING' }
  | {
      readonly type: 'SEEK_REQUESTED';
      readonly targetSec: number;
      readonly nowMs: number;
      readonly buffered: boolean;
      readonly debounceMs?: number;
    }
  | {
      readonly type: 'SEEK_TIMER_FIRED';
      readonly epoch?: number;
      readonly buffered?: boolean;
      readonly nowMs?: number;
    }
  | {
      readonly type: 'SWITCH_VIDEO_VARIANT';
      readonly variantIdx: number;
      readonly currentTimeSec?: number;
      readonly isAutoUpgrade?: boolean;
      readonly replaceFromSec?: number;
      readonly pullFromSec?: number;
    }
  | {
      readonly type: 'SWITCH_AUDIO_TRACK';
      readonly audioTrackIdx: number;
      readonly currentTimeSec?: number;
      readonly replaceFromSec?: number;
    }
  | {
      readonly type: 'TRACK_INIT_APPENDED';
      readonly track: TrackKind;
      readonly epoch: number;
    }
  | {
      readonly type: 'TRACK_PROGRESS';
      readonly track: TrackKind;
      readonly epoch: number;
      readonly supplyCursorSec?: number | null;
      readonly queueIdle?: boolean;
    }
  | {
      readonly type: 'TRACK_EOS';
      readonly track: TrackKind;
      readonly epoch: number;
      readonly queueIdle?: boolean;
    }
  | {
      readonly type: 'TRACK_QUEUE_IDLE';
      readonly track: TrackKind;
      readonly epoch: number;
      readonly queueIdle: boolean;
    }
  | {
      readonly type: 'TRACK_ABORT_FOR_EVICTION';
      readonly track: TrackKind;
      readonly resetInit?: boolean;
    }
  | {
      readonly type: 'TRACK_RESUME';
      readonly track: TrackKind;
      readonly startSec: number;
      readonly mode: 'resume' | 'rewind';
      readonly resetInit?: boolean;
    }
  | {
      readonly type: 'TRACK_ERROR';
      readonly track: TrackKind;
      readonly epoch: number;
      readonly recoverable: boolean;
      readonly fallbackReason: string;
      readonly detail?: MseFallbackDetail;
      readonly canFallback?: boolean;
    }
  | {
      readonly type: 'FALLBACK_TRIGGERED';
      readonly reason: string;
      readonly detail?: MseFallbackDetail;
    }
  | {
      readonly type: 'FATAL_ERROR';
      readonly message: string;
      readonly detail?: MseFallbackDetail;
    }
  | { readonly type: 'DESTROY' };

export type MseFsmEffect =
  | { readonly type: 'ATTACH_MEDIA_SOURCE' }
  | {
      readonly type: 'ABORT_ACTIVE_PUMPS';
      readonly epoch: number;
      readonly tracks: readonly TrackKind[];
    }
  | { readonly type: 'CLEAR_SEEK_TIMER' }
  | {
      readonly type: 'SCHEDULE_SEEK_TIMER';
      readonly delayMs: number;
      readonly targetSec: number;
      readonly epoch: number;
    }
  | {
      readonly type: 'RESET_BUFFERS_AND_SEEK';
      readonly targetSec: number;
      readonly epoch: number;
    }
  | {
      readonly type: 'VERIFY_BUFFERED_SUPPLY';
      readonly targetSec: number;
      readonly hadPendingAbort: boolean;
    }
  | {
      readonly type: 'START_TRACK_PUMP';
      readonly track: TrackKind;
      readonly epoch: number;
      readonly startSec: number;
      readonly mode: TrackPumpStartMode;
      readonly variantIdx?: number;
      readonly audioTrackIdx?: number;
      readonly isAutoUpgrade?: boolean;
      readonly replaceFromSec?: number;
    }
  | { readonly type: 'FINALIZE_END_OF_STREAM' }
  | { readonly type: 'NOTIFY_READY' }
  | {
      readonly type: 'NOTIFY_VIDEO_VARIANT_CHANGED';
      readonly variantIdx: number;
    }
  | {
      readonly type: 'NOTIFY_AUDIO_TRACK_CHANGED';
      readonly audioTrackIdx: number;
    }
  | {
      readonly type: 'NOTIFY_FALLBACK';
      readonly reason: string;
      readonly detail?: MseFallbackDetail;
    }
  | {
      readonly type: 'NOTIFY_ERROR';
      readonly message: string;
      readonly detail?: MseFallbackDetail;
    }
  | { readonly type: 'TEARDOWN_RESOURCES' };

export interface MseFsmTransition {
  readonly state: MseFsmState;
  readonly effects: MseFsmEffect[];
}

function sanitizeSec(value: number | undefined, fallback = 0): number {
  if (typeof value !== 'number' || !Number.isFinite(value)) {
    return fallback;
  }
  return Math.max(0, value);
}

function sanitizeMs(value: number | undefined, fallback = 0): number {
  if (typeof value !== 'number' || !Number.isFinite(value)) {
    return fallback;
  }
  return value;
}

function makeTrackState(kind: TrackKind, enabled: boolean): TrackFsmState {
  return {
    kind,
    phase: enabled ? 'idle' : 'disabled',
    epoch: 0,
    initAppended: false,
    queueIdle: true,
    supplyCursorSec: null,
  };
}

export function createInitialMseFsmState(config: MseFsmConfig): MseFsmState {
  return {
    phase: 'idle',
    epoch: 0,
    startSec: sanitizeSec(config.startSec, 0),
    hasPlayedFrame: false,
    readyNotified: false,
    endOfStreamSignaled: false,
    activeVideoVariantIdx: config.initialVideoVariantIdx ?? 0,
    pendingVideoVariantIdx: null,
    activeAudioTrackIdx: config.initialAudioTrackIdx ?? -1,
    pendingAudioTrackIdx: null,
    seek: {
      pendingSec: null,
      timerActive: false,
      lastCommitAtMs: -Infinity,
      burstCount: 0,
    },
    tracks: {
      video: makeTrackState('video', config.hasVideo),
      audio: makeTrackState('audio', config.hasAudio),
    },
    fallbackReason: null,
  };
}

export function isTerminalPhase(phase: MsePhase): boolean {
  return phase === 'fallback' || phase === 'destroyed';
}

function getEnabledTrackKinds(tracks: MseFsmState['tracks']): TrackKind[] {
  const out: TrackKind[] = [];
  if (tracks.video.phase !== 'disabled') out.push('video');
  if (tracks.audio.phase !== 'disabled') out.push('audio');
  return out;
}

function allEnabledTracksSettled(tracks: MseFsmState['tracks']): boolean {
  let hasEnabled = false;
  for (const kind of ['video', 'audio'] as const) {
    const t = tracks[kind];
    if (t.phase === 'disabled') continue;
    hasEnabled = true;
    if (!t.initAppended && t.phase !== 'eos') {
      return false;
    }
  }
  return hasEnabled;
}

function allEnabledTracksEosAndIdle(tracks: MseFsmState['tracks']): boolean {
  let hasEnabled = false;
  for (const kind of ['video', 'audio'] as const) {
    const t = tracks[kind];
    if (t.phase === 'disabled') continue;
    hasEnabled = true;
    if (t.phase !== 'eos' || !t.queueIdle) {
      return false;
    }
  }
  return hasEnabled;
}

function stopEnabledTracks(
  tracks: MseFsmState['tracks'],
  nextEpoch: number,
  erroredTrack?: TrackKind,
): MseFsmState['tracks'] {
  const stopOne = (t: TrackFsmState): TrackFsmState => {
    if (t.phase === 'disabled') return t;
    return {
      ...t,
      phase: erroredTrack === t.kind ? 'error' : 'idle',
      epoch: nextEpoch,
      supplyCursorSec: null,
    };
  };
  return {
    video: stopOne(tracks.video),
    audio: stopOne(tracks.audio),
  };
}

function enterTerminal(
  state: MseFsmState,
  targetPhase: 'fallback' | 'destroyed',
  opts: {
    readonly reason?: string;
    readonly message?: string;
    readonly detail?: MseFallbackDetail;
    readonly erroredTrack?: TrackKind;
  },
): MseFsmTransition {
  const nextEpoch = state.epoch + 1;
  const enabled = getEnabledTrackKinds(state.tracks);
  const effects: MseFsmEffect[] = [];

  if (state.seek.timerActive) {
    effects.push({ type: 'CLEAR_SEEK_TIMER' });
  }
  if (enabled.length > 0 && state.phase !== 'idle') {
    effects.push({ type: 'ABORT_ACTIVE_PUMPS', epoch: nextEpoch, tracks: enabled });
  }
  effects.push({ type: 'TEARDOWN_RESOURCES' });

  if (targetPhase === 'fallback') {
    const reason = opts.reason && opts.reason.length > 0 ? opts.reason : 'fallback';
    effects.push({
      type: 'NOTIFY_FALLBACK',
      reason,
      ...(opts.detail !== undefined ? { detail: opts.detail } : {}),
    });
    return {
      state: {
        ...state,
        phase: 'fallback',
        epoch: nextEpoch,
        endOfStreamSignaled: false,
        pendingVideoVariantIdx: null,
        pendingAudioTrackIdx: null,
        seek: {
          pendingSec: null,
          timerActive: false,
          lastCommitAtMs: state.seek.lastCommitAtMs,
          burstCount: 0,
        },
        tracks: stopEnabledTracks(state.tracks, nextEpoch, opts.erroredTrack),
        fallbackReason: reason,
      },
      effects,
    };
  }

  if (opts.message !== undefined) {
    effects.push({
      type: 'NOTIFY_ERROR',
      message: opts.message,
      ...(opts.detail !== undefined ? { detail: opts.detail } : {}),
    });
  }

  return {
    state: {
      ...state,
      phase: 'destroyed',
      epoch: nextEpoch,
      endOfStreamSignaled: false,
      pendingVideoVariantIdx: null,
      pendingAudioTrackIdx: null,
      seek: {
        pendingSec: null,
        timerActive: false,
        lastCommitAtMs: state.seek.lastCommitAtMs,
        burstCount: 0,
      },
      tracks: stopEnabledTracks(state.tracks, nextEpoch, opts.erroredTrack),
    },
    effects,
  };
}

function startVideoSwitch(
  state: MseFsmState,
  variantIdx: number,
  opts: {
    readonly startSec: number;
    readonly isAutoUpgrade?: boolean;
    readonly replaceFromSec?: number;
  },
  existingEffects: MseFsmEffect[],
): MseFsmTransition {
  const nextEpoch = state.epoch + 1;
  const startSec = sanitizeSec(opts.startSec, state.startSec);
  const nextVideo: TrackFsmState = {
    ...state.tracks.video,
    phase: 'pumping',
    epoch: nextEpoch,
    initAppended: false,
    queueIdle: true,
    supplyCursorSec: startSec,
  };
  const effects: MseFsmEffect[] = [
    ...existingEffects,
    { type: 'ABORT_ACTIVE_PUMPS', epoch: nextEpoch, tracks: ['video'] },
    {
      type: 'START_TRACK_PUMP',
      track: 'video',
      epoch: nextEpoch,
      startSec,
      mode: 'switch',
      variantIdx,
      ...(opts.isAutoUpgrade !== undefined ? { isAutoUpgrade: opts.isAutoUpgrade } : {}),
      ...(opts.replaceFromSec !== undefined
        ? { replaceFromSec: sanitizeSec(opts.replaceFromSec, startSec) }
        : {}),
    },
    { type: 'NOTIFY_VIDEO_VARIANT_CHANGED', variantIdx },
  ];
  return {
    state: {
      ...state,
      phase: 'switching',
      epoch: nextEpoch,
      endOfStreamSignaled: false,
      activeVideoVariantIdx: variantIdx,
      pendingVideoVariantIdx: null,
      tracks: {
        ...state.tracks,
        video: nextVideo,
      },
    },
    effects,
  };
}

function startAudioSwitch(
  state: MseFsmState,
  audioTrackIdx: number,
  opts: {
    readonly startSec: number;
    readonly replaceFromSec?: number;
  },
  existingEffects: MseFsmEffect[],
): MseFsmTransition {
  const nextEpoch = state.epoch + 1;
  const startSec = sanitizeSec(opts.startSec, state.startSec);
  const nextAudio: TrackFsmState = {
    ...state.tracks.audio,
    phase: 'pumping',
    epoch: nextEpoch,
    initAppended: false,
    queueIdle: true,
    supplyCursorSec: startSec,
  };
  const effects: MseFsmEffect[] = [
    ...existingEffects,
    { type: 'ABORT_ACTIVE_PUMPS', epoch: nextEpoch, tracks: ['audio'] },
    {
      type: 'START_TRACK_PUMP',
      track: 'audio',
      epoch: nextEpoch,
      startSec,
      mode: 'switch',
      audioTrackIdx,
      ...(opts.replaceFromSec !== undefined
        ? { replaceFromSec: sanitizeSec(opts.replaceFromSec, startSec) }
        : {}),
    },
    { type: 'NOTIFY_AUDIO_TRACK_CHANGED', audioTrackIdx },
  ];
  return {
    state: {
      ...state,
      phase: 'switching',
      epoch: nextEpoch,
      endOfStreamSignaled: false,
      activeAudioTrackIdx: audioTrackIdx,
      pendingAudioTrackIdx: null,
      tracks: {
        ...state.tracks,
        audio: nextAudio,
      },
    },
    effects,
  };
}

/**
 * Attempts to drain any queued video/audio switch once a seek or in-flight
 * switch has settled, or transitions cleanly to `'ended'` / `'ready'`.
 */
function drainPendingSwitchesOrSettle(
  state: MseFsmState,
  effects: MseFsmEffect[],
  fallbackStartSec?: number,
): MseFsmTransition {
  if (
    state.pendingVideoVariantIdx !== null &&
    state.tracks.video.phase !== 'disabled' &&
    state.pendingVideoVariantIdx !== state.activeVideoVariantIdx
  ) {
    const startSec =
      fallbackStartSec ?? state.tracks.video.supplyCursorSec ?? state.startSec;
    return startVideoSwitch(
      state,
      state.pendingVideoVariantIdx,
      { startSec },
      effects,
    );
  }

  if (
    state.pendingAudioTrackIdx !== null &&
    state.tracks.audio.phase !== 'disabled' &&
    state.pendingAudioTrackIdx !== state.activeAudioTrackIdx
  ) {
    const startSec =
      fallbackStartSec ?? state.tracks.audio.supplyCursorSec ?? state.startSec;
    return startAudioSwitch(
      state,
      state.pendingAudioTrackIdx,
      { startSec },
      effects,
    );
  }

  const clearedState: MseFsmState =
    state.pendingVideoVariantIdx !== null || state.pendingAudioTrackIdx !== null
      ? {
          ...state,
          pendingVideoVariantIdx: null,
          pendingAudioTrackIdx: null,
        }
      : state;

  if (
    !clearedState.seek.timerActive &&
    allEnabledTracksEosAndIdle(clearedState.tracks)
  ) {
    if (!clearedState.endOfStreamSignaled) {
      return {
        state: {
          ...clearedState,
          phase: 'ended',
          endOfStreamSignaled: true,
        },
        effects: [...effects, { type: 'FINALIZE_END_OF_STREAM' }],
      };
    }
    return {
      state: {
        ...clearedState,
        phase: 'ended',
      },
      effects,
    };
  }

  return {
    state: {
      ...clearedState,
      phase: 'ready',
      endOfStreamSignaled: false,
    },
    effects,
  };
}

function commitUnbufferedSeek(
  state: MseFsmState,
  targetSec: number,
  nowMs: number,
): MseFsmTransition {
  const nextEpoch = state.epoch + 1;
  const enabled = getEnabledTrackKinds(state.tracks);
  const nextVideoIdx =
    state.pendingVideoVariantIdx !== null && state.tracks.video.phase !== 'disabled'
      ? state.pendingVideoVariantIdx
      : state.activeVideoVariantIdx;
  const videoSwitched =
    state.pendingVideoVariantIdx !== null &&
    state.tracks.video.phase !== 'disabled' &&
    nextVideoIdx !== state.activeVideoVariantIdx;
  const nextAudioIdx =
    state.pendingAudioTrackIdx !== null && state.tracks.audio.phase !== 'disabled'
      ? state.pendingAudioTrackIdx
      : state.activeAudioTrackIdx;
  const audioSwitched =
    state.pendingAudioTrackIdx !== null &&
    state.tracks.audio.phase !== 'disabled' &&
    nextAudioIdx !== state.activeAudioTrackIdx;

  const nextVideo: TrackFsmState =
    state.tracks.video.phase === 'disabled'
      ? state.tracks.video
      : {
          ...state.tracks.video,
          phase: 'pumping',
          epoch: nextEpoch,
          initAppended: false,
          queueIdle: true,
          supplyCursorSec: targetSec,
        };
  const nextAudio: TrackFsmState =
    state.tracks.audio.phase === 'disabled'
      ? state.tracks.audio
      : {
          ...state.tracks.audio,
          phase: 'pumping',
          epoch: nextEpoch,
          initAppended: false,
          queueIdle: true,
          supplyCursorSec: targetSec,
        };

  const effects: MseFsmEffect[] = [
    { type: 'ABORT_ACTIVE_PUMPS', epoch: nextEpoch, tracks: enabled },
    { type: 'RESET_BUFFERS_AND_SEEK', targetSec, epoch: nextEpoch },
  ];

  if (nextVideo.phase !== 'disabled') {
    effects.push({
      type: 'START_TRACK_PUMP',
      track: 'video',
      epoch: nextEpoch,
      startSec: targetSec,
      mode: 'seek',
      variantIdx: nextVideoIdx,
    });
  }
  if (nextAudio.phase !== 'disabled') {
    effects.push({
      type: 'START_TRACK_PUMP',
      track: 'audio',
      epoch: nextEpoch,
      startSec: targetSec,
      mode: 'seek',
      audioTrackIdx: nextAudioIdx,
    });
  }
  if (videoSwitched) {
    effects.push({ type: 'NOTIFY_VIDEO_VARIANT_CHANGED', variantIdx: nextVideoIdx });
  }
  if (audioSwitched) {
    effects.push({ type: 'NOTIFY_AUDIO_TRACK_CHANGED', audioTrackIdx: nextAudioIdx });
  }

  return {
    state: {
      ...state,
      phase: 'seeking',
      epoch: nextEpoch,
      endOfStreamSignaled: false,
      activeVideoVariantIdx: nextVideoIdx,
      pendingVideoVariantIdx: null,
      activeAudioTrackIdx: nextAudioIdx,
      pendingAudioTrackIdx: null,
      seek: {
        pendingSec: null,
        timerActive: false,
        lastCommitAtMs: nowMs,
        burstCount: 0,
      },
      tracks: {
        video: nextVideo,
        audio: nextAudio,
      },
    },
    effects,
  };
}

/**
 * Pure deterministic transition function for the MSE/MMS player lifecycle.
 */
export function transitionMseFsm(
  state: MseFsmState,
  event: MseFsmEvent,
): MseFsmTransition {
  // Terminal states are strictly absorbing: zero state change and zero effects.
  if (isTerminalPhase(state.phase)) {
    return { state, effects: [] };
  }

  switch (event.type) {
    case 'DESTROY': {
      return enterTerminal(state, 'destroyed', {});
    }

    case 'FALLBACK_TRIGGERED': {
      return enterTerminal(state, 'fallback', {
        reason: event.reason,
        detail: event.detail,
      });
    }

    case 'FATAL_ERROR': {
      return enterTerminal(state, 'destroyed', {
        message: event.message,
        detail: event.detail,
      });
    }

    case 'START': {
      if (state.phase !== 'idle') {
        return { state, effects: [] };
      }
      if (getEnabledTrackKinds(state.tracks).length === 0) {
        return enterTerminal(state, 'fallback', { reason: 'no_enabled_tracks' });
      }
      return {
        state: {
          ...state,
          phase: 'opening',
        },
        effects: [{ type: 'ATTACH_MEDIA_SOURCE' }],
      };
    }

    case 'SOURCE_OPEN': {
      if (state.phase !== 'opening') {
        return { state, effects: [] };
      }
      const enabled = getEnabledTrackKinds(state.tracks);
      if (enabled.length === 0) {
        return enterTerminal(state, 'fallback', { reason: 'no_enabled_tracks' });
      }

      const nextEpoch = state.epoch + 1;
      const videoIdx =
        state.pendingVideoVariantIdx !== null && state.tracks.video.phase !== 'disabled'
          ? state.pendingVideoVariantIdx
          : state.activeVideoVariantIdx;
      const audioIdx =
        state.pendingAudioTrackIdx !== null && state.tracks.audio.phase !== 'disabled'
          ? state.pendingAudioTrackIdx
          : state.activeAudioTrackIdx;

      const nextVideo: TrackFsmState =
        state.tracks.video.phase === 'disabled'
          ? state.tracks.video
          : {
              ...state.tracks.video,
              phase: 'pumping',
              epoch: nextEpoch,
              initAppended: false,
              queueIdle: true,
              supplyCursorSec: state.startSec,
            };
      const nextAudio: TrackFsmState =
        state.tracks.audio.phase === 'disabled'
          ? state.tracks.audio
          : {
              ...state.tracks.audio,
              phase: 'pumping',
              epoch: nextEpoch,
              initAppended: false,
              queueIdle: true,
              supplyCursorSec: state.startSec,
            };

      const effects: MseFsmEffect[] = [];
      if (nextVideo.phase !== 'disabled') {
        effects.push({
          type: 'START_TRACK_PUMP',
          track: 'video',
          epoch: nextEpoch,
          startSec: state.startSec,
          mode: 'initial',
          variantIdx: videoIdx,
        });
      }
      if (nextAudio.phase !== 'disabled') {
        effects.push({
          type: 'START_TRACK_PUMP',
          track: 'audio',
          epoch: nextEpoch,
          startSec: state.startSec,
          mode: 'initial',
          audioTrackIdx: audioIdx,
        });
      }
      if (nextVideo.phase !== 'disabled' && videoIdx >= 0) {
        effects.push({ type: 'NOTIFY_VIDEO_VARIANT_CHANGED', variantIdx: videoIdx });
      }
      if (!state.readyNotified) {
        effects.push({ type: 'NOTIFY_READY' });
      }

      return {
        state: {
          ...state,
          phase: 'ready',
          epoch: nextEpoch,
          readyNotified: true,
          endOfStreamSignaled: false,
          activeVideoVariantIdx: videoIdx,
          pendingVideoVariantIdx: null,
          activeAudioTrackIdx: audioIdx,
          pendingAudioTrackIdx: null,
          tracks: {
            video: nextVideo,
            audio: nextAudio,
          },
        },
        effects,
      };
    }

    case 'PLAYING': {
      if (state.hasPlayedFrame) {
        return { state, effects: [] };
      }
      return {
        state: {
          ...state,
          hasPlayedFrame: true,
        },
        effects: [],
      };
    }

    case 'SEEK_REQUESTED': {
      if (state.phase === 'idle' || state.phase === 'opening') {
        return { state, effects: [] };
      }

      const targetSec = sanitizeSec(event.targetSec, 0);
      const nowMs = sanitizeMs(event.nowMs, 0);
      const debounceMs = Math.max(
        0,
        sanitizeMs(event.debounceMs, MSE_DEFAULT_RAPID_SEEK_DEBOUNCE_MS),
      );

      if (event.buffered) {
        const hadPendingAbort = state.seek.timerActive;
        const effects: MseFsmEffect[] = [];
        let nextState = state;

        if (hadPendingAbort) {
          effects.push({ type: 'CLEAR_SEEK_TIMER' });
          nextState = {
            ...nextState,
            epoch: nextState.epoch + 1,
            seek: {
              pendingSec: null,
              timerActive: false,
              lastCommitAtMs: nextState.seek.lastCommitAtMs,
              burstCount: 0,
            },
          };
        }

        effects.push({
          type: 'VERIFY_BUFFERED_SUPPLY',
          targetSec,
          hadPendingAbort,
        });

        if (nextState.phase === 'seeking') {
          return drainPendingSwitchesOrSettle(nextState, effects, targetSec);
        }

        return { state: nextState, effects };
      }

      const isRapidBurst =
        debounceMs > 0 &&
        (state.seek.timerActive ||
          nowMs - state.seek.lastCommitAtMs < MSE_RAPID_SEEK_BURST_WINDOW_MS);

      if (isRapidBurst) {
        const nextEpoch = state.epoch + 1;
        const enabled = getEnabledTrackKinds(state.tracks);
        const effects: MseFsmEffect[] = [];
        if (state.seek.timerActive) {
          effects.push({ type: 'CLEAR_SEEK_TIMER' });
        }
        effects.push({ type: 'ABORT_ACTIVE_PUMPS', epoch: nextEpoch, tracks: enabled });
        effects.push({
          type: 'SCHEDULE_SEEK_TIMER',
          delayMs: debounceMs,
          targetSec,
          epoch: nextEpoch,
        });
        return {
          state: {
            ...state,
            phase: 'seeking',
            epoch: nextEpoch,
            endOfStreamSignaled: false,
            seek: {
              pendingSec: targetSec,
              timerActive: true,
              lastCommitAtMs: nowMs,
              burstCount: state.seek.burstCount + 1,
            },
            tracks: stopEnabledTracks(state.tracks, nextEpoch),
          },
          effects,
        };
      }

      return commitUnbufferedSeek(state, targetSec, nowMs);
    }

    case 'SEEK_TIMER_FIRED': {
      if (state.phase === 'idle' || state.phase === 'opening') {
        return { state, effects: [] };
      }
      if (!state.seek.timerActive || state.seek.pendingSec === null) {
        return { state, effects: [] };
      }
      if (event.epoch !== undefined && event.epoch !== state.epoch) {
        return { state, effects: [] };
      }

      const targetSec = state.seek.pendingSec;
      const nowMs =
        event.nowMs !== undefined
          ? sanitizeMs(event.nowMs, state.seek.lastCommitAtMs)
          : state.seek.lastCommitAtMs;

      if (event.buffered) {
        const cleared: MseFsmState = {
          ...state,
          epoch: state.epoch + 1,
          seek: {
            pendingSec: null,
            timerActive: false,
            lastCommitAtMs: nowMs,
            burstCount: 0,
          },
        };
        const effects: MseFsmEffect[] = [
          {
            type: 'VERIFY_BUFFERED_SUPPLY',
            targetSec,
            hadPendingAbort: true,
          },
        ];
        return drainPendingSwitchesOrSettle(cleared, effects, targetSec);
      }

      return commitUnbufferedSeek(state, targetSec, nowMs);
    }

    case 'SWITCH_VIDEO_VARIANT': {
      if (state.phase === 'idle' || state.tracks.video.phase === 'disabled') {
        return { state, effects: [] };
      }
      if (!Number.isInteger(event.variantIdx) || event.variantIdx < 0) {
        return { state, effects: [] };
      }
      if (event.variantIdx === state.activeVideoVariantIdx) {
        if (state.pendingVideoVariantIdx !== null) {
          return {
            state: { ...state, pendingVideoVariantIdx: null },
            effects: [],
          };
        }
        return { state, effects: [] };
      }

      if (
        state.phase === 'opening' ||
        state.phase === 'seeking' ||
        state.phase === 'switching'
      ) {
        if (state.pendingVideoVariantIdx === event.variantIdx) {
          return { state, effects: [] };
        }
        return {
          state: {
            ...state,
            pendingVideoVariantIdx: event.variantIdx,
          },
          effects: [],
        };
      }

      const startSec = sanitizeSec(
        event.pullFromSec ?? event.currentTimeSec,
        state.tracks.video.supplyCursorSec ?? state.startSec,
      );
      return startVideoSwitch(
        state,
        event.variantIdx,
        {
          startSec,
          isAutoUpgrade: event.isAutoUpgrade,
          replaceFromSec: event.replaceFromSec,
        },
        [],
      );
    }

    case 'SWITCH_AUDIO_TRACK': {
      if (state.phase === 'idle' || state.tracks.audio.phase === 'disabled') {
        return { state, effects: [] };
      }
      if (!Number.isInteger(event.audioTrackIdx) || event.audioTrackIdx < 0) {
        return { state, effects: [] };
      }
      if (event.audioTrackIdx === state.activeAudioTrackIdx) {
        if (state.pendingAudioTrackIdx !== null) {
          return {
            state: { ...state, pendingAudioTrackIdx: null },
            effects: [],
          };
        }
        return { state, effects: [] };
      }

      if (
        state.phase === 'opening' ||
        state.phase === 'seeking' ||
        state.phase === 'switching'
      ) {
        if (state.pendingAudioTrackIdx === event.audioTrackIdx) {
          return { state, effects: [] };
        }
        return {
          state: {
            ...state,
            pendingAudioTrackIdx: event.audioTrackIdx,
          },
          effects: [],
        };
      }

      const startSec = sanitizeSec(
        event.currentTimeSec,
        state.tracks.audio.supplyCursorSec ?? state.startSec,
      );
      return startAudioSwitch(
        state,
        event.audioTrackIdx,
        {
          startSec,
          replaceFromSec: event.replaceFromSec,
        },
        [],
      );
    }

    case 'TRACK_INIT_APPENDED': {
      if (state.phase === 'idle' || state.phase === 'opening') {
        return { state, effects: [] };
      }
      const trackState = state.tracks[event.track];
      if (
        trackState.phase !== 'pumping' ||
        event.epoch !== trackState.epoch
      ) {
        return { state, effects: [] };
      }

      const nextTracks: MseFsmState['tracks'] = {
        ...state.tracks,
        [event.track]: {
          ...trackState,
          initAppended: true,
        },
      };
      const nextState: MseFsmState = {
        ...state,
        tracks: nextTracks,
      };

      if (
        (state.phase === 'seeking' && !state.seek.timerActive) ||
        state.phase === 'switching'
      ) {
        if (allEnabledTracksSettled(nextTracks)) {
          return drainPendingSwitchesOrSettle(nextState, []);
        }
      }
      return { state: nextState, effects: [] };
    }

    case 'TRACK_PROGRESS': {
      if (state.phase === 'idle' || state.phase === 'opening') {
        return { state, effects: [] };
      }
      const trackState = state.tracks[event.track];
      if (
        trackState.phase !== 'pumping' ||
        event.epoch !== trackState.epoch
      ) {
        return { state, effects: [] };
      }

      const nextTrack: TrackFsmState = {
        ...trackState,
        initAppended: true,
        supplyCursorSec:
          event.supplyCursorSec !== undefined
            ? event.supplyCursorSec === null
              ? null
              : sanitizeSec(event.supplyCursorSec, 0)
            : trackState.supplyCursorSec,
        queueIdle: event.queueIdle !== undefined ? event.queueIdle : trackState.queueIdle,
      };
      const nextTracks: MseFsmState['tracks'] = {
        ...state.tracks,
        [event.track]: nextTrack,
      };
      const nextState: MseFsmState = {
        ...state,
        tracks: nextTracks,
      };

      if (
        (state.phase === 'seeking' && !state.seek.timerActive) ||
        state.phase === 'switching'
      ) {
        if (allEnabledTracksSettled(nextTracks)) {
          return drainPendingSwitchesOrSettle(nextState, []);
        }
      }
      return { state: nextState, effects: [] };
    }

    case 'TRACK_EOS': {
      if (state.phase === 'idle' || state.phase === 'opening') {
        return { state, effects: [] };
      }
      const trackState = state.tracks[event.track];
      if (
        trackState.phase !== 'pumping' ||
        event.epoch !== trackState.epoch
      ) {
        return { state, effects: [] };
      }

      const nextTrack: TrackFsmState = {
        ...trackState,
        phase: 'eos',
        queueIdle: event.queueIdle ?? true,
      };
      const nextTracks: MseFsmState['tracks'] = {
        ...state.tracks,
        [event.track]: nextTrack,
      };
      const nextState: MseFsmState = {
        ...state,
        tracks: nextTracks,
      };

      if (
        (state.phase === 'seeking' && !state.seek.timerActive) ||
        state.phase === 'switching'
      ) {
        if (allEnabledTracksSettled(nextTracks)) {
          return drainPendingSwitchesOrSettle(nextState, []);
        }
        return { state: nextState, effects: [] };
      }

      if (
        !nextState.seek.timerActive &&
        nextState.pendingVideoVariantIdx === null &&
        nextState.pendingAudioTrackIdx === null &&
        !nextState.endOfStreamSignaled &&
        allEnabledTracksEosAndIdle(nextTracks)
      ) {
        return {
          state: {
            ...nextState,
            phase: 'ended',
            endOfStreamSignaled: true,
          },
          effects: [{ type: 'FINALIZE_END_OF_STREAM' }],
        };
      }

      return { state: nextState, effects: [] };
    }

    case 'TRACK_QUEUE_IDLE': {
      if (
        state.phase === 'idle' ||
        state.phase === 'opening' ||
        state.phase === 'ended'
      ) {
        return { state, effects: [] };
      }
      const trackState = state.tracks[event.track];
      if (
        trackState.phase === 'disabled' ||
        event.epoch !== trackState.epoch
      ) {
        return { state, effects: [] };
      }

      const nextTrack: TrackFsmState = {
        ...trackState,
        queueIdle: event.queueIdle,
      };
      const nextTracks: MseFsmState['tracks'] = {
        ...state.tracks,
        [event.track]: nextTrack,
      };
      const nextState: MseFsmState = {
        ...state,
        tracks: nextTracks,
      };

      if (
        event.queueIdle &&
        !nextState.seek.timerActive &&
        nextState.pendingVideoVariantIdx === null &&
        nextState.pendingAudioTrackIdx === null &&
        !nextState.endOfStreamSignaled &&
        allEnabledTracksEosAndIdle(nextTracks)
      ) {
        return {
          state: {
            ...nextState,
            phase: 'ended',
            endOfStreamSignaled: true,
          },
          effects: [{ type: 'FINALIZE_END_OF_STREAM' }],
        };
      }

      return { state: nextState, effects: [] };
    }

    case 'TRACK_ABORT_FOR_EVICTION': {
      if (state.phase === 'idle' || state.phase === 'opening') {
        return { state, effects: [] };
      }
      const trackState = state.tracks[event.track];
      if (trackState.phase === 'disabled') {
        return { state, effects: [] };
      }

      const nextEpoch = state.epoch + 1;
      const nextTrack: TrackFsmState = {
        ...trackState,
        phase: 'idle',
        epoch: nextEpoch,
        initAppended: event.resetInit ? false : trackState.initAppended,
        supplyCursorSec: null,
      };
      return {
        state: {
          ...state,
          phase: state.phase === 'ended' ? 'ready' : state.phase,
          epoch: nextEpoch,
          endOfStreamSignaled: false,
          tracks: {
            ...state.tracks,
            [event.track]: nextTrack,
          },
        },
        effects: [
          { type: 'ABORT_ACTIVE_PUMPS', epoch: nextEpoch, tracks: [event.track] },
        ],
      };
    }

    case 'TRACK_RESUME': {
      if (
        state.phase === 'idle' ||
        state.phase === 'opening' ||
        state.seek.timerActive
      ) {
        return { state, effects: [] };
      }
      const trackState = state.tracks[event.track];
      if (trackState.phase === 'disabled') {
        return { state, effects: [] };
      }

      const nextEpoch = state.epoch + 1;
      const startSec = sanitizeSec(event.startSec, 0);
      const nextTrack: TrackFsmState = {
        ...trackState,
        phase: 'pumping',
        epoch: nextEpoch,
        initAppended: event.resetInit ? false : trackState.initAppended,
        queueIdle: true,
        supplyCursorSec: startSec,
      };
      const startEffect: MseFsmEffect =
        event.track === 'video'
          ? {
              type: 'START_TRACK_PUMP',
              track: 'video',
              epoch: nextEpoch,
              startSec,
              mode: event.mode,
              variantIdx: state.activeVideoVariantIdx,
            }
          : {
              type: 'START_TRACK_PUMP',
              track: 'audio',
              epoch: nextEpoch,
              startSec,
              mode: event.mode,
              audioTrackIdx: state.activeAudioTrackIdx,
            };

      return {
        state: {
          ...state,
          phase: state.phase === 'ended' ? 'ready' : state.phase,
          epoch: nextEpoch,
          endOfStreamSignaled: false,
          tracks: {
            ...state.tracks,
            [event.track]: nextTrack,
          },
        },
        effects: [
          { type: 'ABORT_ACTIVE_PUMPS', epoch: nextEpoch, tracks: [event.track] },
          startEffect,
        ],
      };
    }

    case 'TRACK_ERROR': {
      if (state.phase === 'idle' || state.phase === 'opening') {
        return { state, effects: [] };
      }
      const trackState = state.tracks[event.track];
      if (trackState.phase === 'disabled') {
        return { state, effects: [] };
      }
      if (event.epoch !== trackState.epoch) {
        return { state, effects: [] };
      }
      if (event.recoverable) {
        return { state, effects: [] };
      }

      const shouldFallback =
        (event.canFallback ?? true) &&
        (!state.hasPlayedFrame || event.detail?.httpStatus === 422);

      if (shouldFallback) {
        return enterTerminal(state, 'fallback', {
          reason: event.fallbackReason,
          detail: event.detail,
          erroredTrack: event.track,
        });
      }

      return enterTerminal(state, 'destroyed', {
        message: event.fallbackReason,
        detail: event.detail,
        erroredTrack: event.track,
      });
    }
  }
}

function invariant(condition: boolean, message: string): void {
  if (!condition) {
    throw new Error(`MSE FSM invariant violated: ${message}`);
  }
}

/**
 * Verifies all structural and lifecycle invariants on an `MseFsmState`.
 * Exported for Deterministic Simulation Tests and unit tests.
 */
export function assertMseFsmInvariants(state: MseFsmState): void {
  invariant(
    Number.isInteger(state.epoch) && state.epoch >= 0,
    `epoch must be a non-negative integer, got ${state.epoch}`,
  );
  invariant(
    Number.isFinite(state.startSec) && state.startSec >= 0,
    `startSec must be finite and >= 0, got ${state.startSec}`,
  );
  invariant(
    !Number.isNaN(state.seek.lastCommitAtMs),
    'seek.lastCommitAtMs must not be NaN',
  );
  invariant(
    state.tracks.video.kind === 'video',
    `video track kind mismatch: ${state.tracks.video.kind}`,
  );
  invariant(
    state.tracks.audio.kind === 'audio',
    `audio track kind mismatch: ${state.tracks.audio.kind}`,
  );

  for (const kind of ['video', 'audio'] as const) {
    const t = state.tracks[kind];
    invariant(
      Number.isInteger(t.epoch) && t.epoch >= 0 && t.epoch <= state.epoch,
      `${kind} track epoch (${t.epoch}) out of bounds [0, ${state.epoch}]`,
    );
    if (t.phase === 'disabled') {
      invariant(
        t.epoch === 0 && !t.initAppended && t.supplyCursorSec === null,
        `disabled ${kind} track must have epoch=0, initAppended=false, supplyCursorSec=null`,
      );
    }
    if (t.supplyCursorSec !== null) {
      invariant(
        Number.isFinite(t.supplyCursorSec) && t.supplyCursorSec >= 0,
        `${kind} supplyCursorSec must be finite >= 0, got ${t.supplyCursorSec}`,
      );
    }
  }

  // Seek timer invariants.
  invariant(
    state.seek.timerActive === (state.seek.pendingSec !== null),
    `seek.timerActive (${state.seek.timerActive}) must match pendingSec !== null (${state.seek.pendingSec})`,
  );
  if (state.seek.timerActive) {
    invariant(
      state.phase === 'seeking',
      `seek.timerActive requires phase='seeking', got '${state.phase}'`,
    );
    invariant(
      state.seek.pendingSec !== null &&
        Number.isFinite(state.seek.pendingSec) &&
        state.seek.pendingSec >= 0,
      `seek.pendingSec must be finite >= 0 when timerActive`,
    );
    invariant(
      Number.isInteger(state.seek.burstCount) && state.seek.burstCount >= 1,
      `seek.burstCount must be >= 1 when timerActive, got ${state.seek.burstCount}`,
    );
    for (const kind of getEnabledTrackKinds(state.tracks)) {
      invariant(
        state.tracks[kind].phase === 'idle',
        `enabled ${kind} track must be 'idle' while seek debounce timer is active, got '${state.tracks[kind].phase}'`,
      );
    }
  } else {
    invariant(
      state.seek.burstCount === 0,
      `seek.burstCount must be 0 when timerActive is false, got ${state.seek.burstCount}`,
    );
  }

  // Pending switch invariants.
  if (state.tracks.video.phase === 'disabled') {
    invariant(
      state.pendingVideoVariantIdx === null,
      'pendingVideoVariantIdx must be null when video track is disabled',
    );
  }
  if (state.tracks.audio.phase === 'disabled') {
    invariant(
      state.pendingAudioTrackIdx === null,
      'pendingAudioTrackIdx must be null when audio track is disabled',
    );
  }
  if (state.pendingVideoVariantIdx !== null) {
    invariant(
      state.pendingVideoVariantIdx !== state.activeVideoVariantIdx,
      `pendingVideoVariantIdx (${state.pendingVideoVariantIdx}) must differ from activeVideoVariantIdx`,
    );
    invariant(
      state.phase === 'opening' ||
        state.phase === 'seeking' ||
        state.phase === 'switching',
      `pendingVideoVariantIdx only valid in opening/seeking/switching, got '${state.phase}'`,
    );
  }
  if (state.pendingAudioTrackIdx !== null) {
    invariant(
      state.pendingAudioTrackIdx !== state.activeAudioTrackIdx,
      `pendingAudioTrackIdx (${state.pendingAudioTrackIdx}) must differ from activeAudioTrackIdx`,
    );
    invariant(
      state.phase === 'opening' ||
        state.phase === 'seeking' ||
        state.phase === 'switching',
      `pendingAudioTrackIdx only valid in opening/seeking/switching, got '${state.phase}'`,
    );
  }

  // Phase-specific invariants.
  switch (state.phase) {
    case 'idle': {
      invariant(state.epoch === 0, `idle phase must have epoch=0, got ${state.epoch}`);
      invariant(!state.readyNotified, 'idle phase must have readyNotified=false');
      invariant(!state.endOfStreamSignaled, 'idle phase must have endOfStreamSignaled=false');
      invariant(state.fallbackReason === null, 'idle phase must have fallbackReason=null');
      for (const kind of getEnabledTrackKinds(state.tracks)) {
        invariant(
          state.tracks[kind].phase === 'idle' && state.tracks[kind].epoch === 0,
          `idle phase enabled ${kind} track must be idle with epoch=0`,
        );
      }
      break;
    }

    case 'opening': {
      invariant(!state.readyNotified, 'opening phase must have readyNotified=false');
      invariant(!state.endOfStreamSignaled, 'opening phase must have endOfStreamSignaled=false');
      invariant(state.fallbackReason === null, 'opening phase must have fallbackReason=null');
      for (const kind of getEnabledTrackKinds(state.tracks)) {
        invariant(
          state.tracks[kind].phase === 'idle',
          `opening phase enabled ${kind} track must be idle`,
        );
      }
      break;
    }

    case 'ready':
    case 'seeking':
    case 'switching': {
      invariant(state.readyNotified, `${state.phase} phase must have readyNotified=true`);
      invariant(state.epoch >= 1, `${state.phase} phase must have epoch >= 1`);
      invariant(
        !state.endOfStreamSignaled,
        `${state.phase} phase must have endOfStreamSignaled=false`,
      );
      invariant(
        state.fallbackReason === null,
        `${state.phase} phase must have fallbackReason=null`,
      );
      invariant(
        getEnabledTrackKinds(state.tracks).length > 0,
        `${state.phase} phase must have at least one enabled track`,
      );
      break;
    }

    case 'ended': {
      invariant(state.readyNotified, 'ended phase must have readyNotified=true');
      invariant(state.epoch >= 1, 'ended phase must have epoch >= 1');
      invariant(state.endOfStreamSignaled, 'ended phase must have endOfStreamSignaled=true');
      invariant(state.fallbackReason === null, 'ended phase must have fallbackReason=null');
      invariant(
        allEnabledTracksEosAndIdle(state.tracks),
        'ended phase requires all enabled tracks to be eos and queueIdle',
      );
      break;
    }

    case 'fallback': {
      invariant(
        state.fallbackReason !== null && state.fallbackReason.length > 0,
        'fallback phase must have a non-empty fallbackReason',
      );
      invariant(!state.endOfStreamSignaled, 'fallback phase must have endOfStreamSignaled=false');
      for (const kind of getEnabledTrackKinds(state.tracks)) {
        invariant(
          state.tracks[kind].phase !== 'pumping',
          `fallback phase ${kind} track must not be pumping`,
        );
      }
      break;
    }

    case 'destroyed': {
      invariant(
        !state.endOfStreamSignaled,
        'destroyed phase must have endOfStreamSignaled=false',
      );
      for (const kind of getEnabledTrackKinds(state.tracks)) {
        invariant(
          state.tracks[kind].phase !== 'pumping',
          `destroyed phase ${kind} track must not be pumping`,
        );
      }
      break;
    }
  }
}
