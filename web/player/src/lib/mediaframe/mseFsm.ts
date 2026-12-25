/**
 * Pure, deterministic Finite State Machine for Goby's native MSE / Safari
 * ManagedMediaSource player lifecycle.
 *
 * Strictly side-effect free: zero DOM, zero `window`, zero `setTimeout`,
 * zero `fetch`. All runtime effects are returned as explicit discriminated
 * union values interpreted by `NativeMediaFramePlayer`.
 */

import {
  allEnabledTracksEosAndIdle,
  allMseBackedTracksEosAndIdle,
  getEnabledTrackKinds,
  isTerminalPhase,
  MSE_DEFAULT_RAPID_SEEK_DEBOUNCE_MS,
  MSE_RAPID_SEEK_BURST_WINDOW_MS,
  type MseFallbackDetail,
  type MseFsmConfig,
  type MseFsmEffect,
  type MseFsmEvent,
  type MseFsmState,
  type MseFsmTransition,
  type TrackFsmState,
  type TrackKind,
} from './mseFsmTypes.ts';

export { assertMseFsmInvariants } from './mseFsmInvariants.ts';
export {
  isTerminalPhase,
  MSE_DEFAULT_RAPID_SEEK_DEBOUNCE_MS,
  MSE_RAPID_SEEK_BURST_WINDOW_MS,
  type MseFallbackDetail,
  type MseFsmConfig,
  type MseFsmEffect,
  type MseFsmEvent,
  type MseFsmState,
  type MseFsmTransition,
  type MsePhase,
  type MseSeekFsmState,
  type TrackFsmState,
  type TrackKind,
  type TrackPumpPhase,
  type TrackPumpStartMode,
} from './mseFsmTypes.ts';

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

function makeTrackState(kind: TrackKind, enabled: boolean, mseBacked = true): TrackFsmState {
  return {
    kind,
    phase: enabled ? 'idle' : 'disabled',
    mseBacked: enabled ? mseBacked : false,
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
      intentId: 0,
      pendingSec: null,
      lastCommitAtMs: -Infinity,
    },
    tracks: {
      video: makeTrackState('video', config.hasVideo, true),
      audio: makeTrackState('audio', config.hasAudio, config.audioMseBacked ?? true),
    },
    fallbackReason: null,
  };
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

  if (state.seek.pendingSec !== null) {
    effects.push({ type: 'CLEAR_SEEK_TIMER' });
  }
  if (enabled.length > 0 && state.phase !== 'idle') {
    effects.push({ type: 'ABORT_ACTIVE_PUMPS', epoch: nextEpoch, tracks: enabled });
  }
  effects.push({ type: 'TEARDOWN_RESOURCES' });

  const clearedSeek = { ...state.seek, pendingSec: null };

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
        seek: clearedSeek,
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
      seek: clearedSeek,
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
      tracks: { ...state.tracks, video: nextVideo },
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
      endOfStreamSignaled: state.tracks.audio.mseBacked ? false : state.endOfStreamSignaled,
      activeAudioTrackIdx: audioTrackIdx,
      pendingAudioTrackIdx: null,
      tracks: { ...state.tracks, audio: nextAudio },
    },
    effects,
  };
}

function canFinalizeMseEos(state: MseFsmState): boolean {
  if (state.seek.pendingSec !== null) return false;
  if (state.tracks.video.mseBacked && state.pendingVideoVariantIdx !== null) return false;
  if (state.tracks.audio.mseBacked && state.pendingAudioTrackIdx !== null) return false;
  return allMseBackedTracksEosAndIdle(state.tracks);
}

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
    const startSec = fallbackStartSec ?? state.tracks.video.supplyCursorSec ?? state.startSec;
    return startVideoSwitch(state, state.pendingVideoVariantIdx, { startSec }, effects);
  }

  if (
    state.pendingAudioTrackIdx !== null &&
    state.tracks.audio.phase !== 'disabled' &&
    state.pendingAudioTrackIdx !== state.activeAudioTrackIdx
  ) {
    const startSec = fallbackStartSec ?? state.tracks.audio.supplyCursorSec ?? state.startSec;
    return startAudioSwitch(state, state.pendingAudioTrackIdx, { startSec }, effects);
  }

  const clearedState: MseFsmState =
    state.pendingVideoVariantIdx !== null || state.pendingAudioTrackIdx !== null
      ? { ...state, pendingVideoVariantIdx: null, pendingAudioTrackIdx: null }
      : state;

  const nextEffects = [...effects];
  let endOfStreamSignaled = clearedState.endOfStreamSignaled;
  if (canFinalizeMseEos(clearedState)) {
    if (!endOfStreamSignaled) {
      endOfStreamSignaled = true;
      nextEffects.push({ type: 'FINALIZE_END_OF_STREAM' });
    }
  } else {
    endOfStreamSignaled = false;
  }

  if (clearedState.seek.pendingSec === null && allEnabledTracksEosAndIdle(clearedState.tracks)) {
    return {
      state: { ...clearedState, phase: 'ended', endOfStreamSignaled },
      effects: nextEffects,
    };
  }

  return {
    state: { ...clearedState, phase: 'ready', endOfStreamSignaled },
    effects: nextEffects,
  };
}

function startTrackForEpoch(
  track: TrackFsmState,
  nextEpoch: number,
  startSec: number,
): TrackFsmState {
  if (track.phase === 'disabled') return track;
  return {
    ...track,
    phase: 'pumping',
    epoch: nextEpoch,
    initAppended: false,
    queueIdle: true,
    supplyCursorSec: startSec,
  };
}

function commitUnbufferedSeek(
  state: MseFsmState,
  targetSec: number,
  nowMs: number,
  effects: MseFsmEffect[] = [],
  videoBuffered = false,
): MseFsmTransition {
  const nextEpoch = state.epoch + 1;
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

  // OPT-1: When video is already buffered at targetSec and only Direct-PCM audio
  // misses (e.g. short rewind beyond the 18s AudioWorklet ring), restart ONLY
  // audio and verify video supply without aborting/flushing/re-fetching video.
  const audioOnlyDirectPcmSeek =
    videoBuffered &&
    !videoSwitched &&
    state.tracks.video.phase !== 'disabled' &&
    state.tracks.audio.phase !== 'disabled' &&
    !state.tracks.audio.mseBacked;

  if (audioOnlyDirectPcmSeek) {
    const nextAudio = startTrackForEpoch(state.tracks.audio, nextEpoch, targetSec);
    effects.push(
      { type: 'ABORT_ACTIVE_PUMPS', epoch: nextEpoch, tracks: ['audio'] },
      { type: 'RESET_BUFFERS_AND_SEEK', targetSec, intentId: state.seek.intentId },
      { type: 'VERIFY_BUFFERED_SUPPLY', targetSec },
      {
        type: 'START_TRACK_PUMP',
        track: 'audio',
        epoch: nextEpoch,
        startSec: targetSec,
        mode: 'seek',
        audioTrackIdx: nextAudioIdx,
      },
    );
    if (audioSwitched) {
      effects.push({ type: 'NOTIFY_AUDIO_TRACK_CHANGED', audioTrackIdx: nextAudioIdx });
    }
    return {
      state: {
        ...state,
        phase: 'seeking',
        epoch: nextEpoch,
        activeAudioTrackIdx: nextAudioIdx,
        pendingAudioTrackIdx: null,
        seek: { ...state.seek, pendingSec: null, lastCommitAtMs: nowMs },
        tracks: { video: state.tracks.video, audio: nextAudio },
      },
      effects,
    };
  }

  const enabled = getEnabledTrackKinds(state.tracks);
  const nextVideo = startTrackForEpoch(state.tracks.video, nextEpoch, targetSec);
  const nextAudio = startTrackForEpoch(state.tracks.audio, nextEpoch, targetSec);

  effects.push(
    { type: 'ABORT_ACTIVE_PUMPS', epoch: nextEpoch, tracks: enabled },
    { type: 'RESET_BUFFERS_AND_SEEK', targetSec, intentId: state.seek.intentId },
  );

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
      seek: { ...state.seek, pendingSec: null, lastCommitAtMs: nowMs },
      tracks: { video: nextVideo, audio: nextAudio },
    },
    effects,
  };
}

function handleSourceOpen(
  state: MseFsmState,
  event: Extract<MseFsmEvent, { type: 'SOURCE_OPEN' }>,
): MseFsmTransition {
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

  const baseAudio =
    event.audioMseBacked !== undefined && state.tracks.audio.phase !== 'disabled'
      ? { ...state.tracks.audio, mseBacked: event.audioMseBacked }
      : state.tracks.audio;
  const nextVideo = startTrackForEpoch(state.tracks.video, nextEpoch, state.startSec);
  const nextAudio = startTrackForEpoch(baseAudio, nextEpoch, state.startSec);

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
      tracks: { video: nextVideo, audio: nextAudio },
    },
    effects,
  };
}

function handleSeekRequested(
  state: MseFsmState,
  event: Extract<MseFsmEvent, { type: 'SEEK_REQUESTED' }>,
): MseFsmTransition {
  if (state.phase === 'idle' || state.phase === 'opening') {
    return { state, effects: [] };
  }

  const targetSec = sanitizeSec(event.targetSec, 0);
  const nowMs = sanitizeMs(event.nowMs, 0);
  const debounceMs = Math.max(0, sanitizeMs(event.debounceMs, MSE_DEFAULT_RAPID_SEEK_DEBOUNCE_MS));

  const intentId = state.seek.intentId + 1;
  const hadPendingSeek = state.seek.pendingSec !== null;
  const effects: MseFsmEffect[] = hadPendingSeek ? [{ type: 'CLEAR_SEEK_TIMER' }] : [];
  const nextState: MseFsmState = {
    ...state,
    seek: { ...state.seek, intentId, pendingSec: null },
  };

  if (event.buffered) {
    effects.push({ type: 'VERIFY_BUFFERED_SUPPLY', targetSec });
    if (nextState.phase === 'seeking') {
      return drainPendingSwitchesOrSettle(nextState, effects, targetSec);
    }
    return { state: nextState, effects };
  }

  const isRapidBurst =
    debounceMs > 0 &&
    (hadPendingSeek || nowMs - state.seek.lastCommitAtMs < MSE_RAPID_SEEK_BURST_WINDOW_MS);

  if (isRapidBurst) {
    // The first queued seek fences all pumps. Replacing the queued target only replaces its timer.
    const nextEpoch = hadPendingSeek ? state.epoch : state.epoch + 1;
    if (!hadPendingSeek) {
      effects.push({
        type: 'ABORT_ACTIVE_PUMPS',
        epoch: nextEpoch,
        tracks: getEnabledTrackKinds(state.tracks),
      });
    }
    effects.push({ type: 'SCHEDULE_SEEK_TIMER', delayMs: debounceMs, intentId });
    return {
      state: {
        ...nextState,
        phase: 'seeking',
        epoch: nextEpoch,
        endOfStreamSignaled: false,
        seek: { intentId, pendingSec: targetSec, lastCommitAtMs: nowMs },
        tracks: hadPendingSeek ? state.tracks : stopEnabledTracks(state.tracks, nextEpoch),
      },
      effects,
    };
  }

  return commitUnbufferedSeek(nextState, targetSec, nowMs, effects, Boolean(event.videoBuffered));
}

function handleSeekTimerFired(
  state: MseFsmState,
  event: Extract<MseFsmEvent, { type: 'SEEK_TIMER_FIRED' }>,
): MseFsmTransition {
  const { intentId, pendingSec: targetSec, lastCommitAtMs } = state.seek;
  if (targetSec === null || event.intentId !== intentId) {
    return { state, effects: [] };
  }

  const nowMs = sanitizeMs(event.nowMs, lastCommitAtMs);

  if (event.buffered) {
    return drainPendingSwitchesOrSettle(
      { ...state, seek: { intentId, pendingSec: null, lastCommitAtMs: nowMs } },
      [{ type: 'VERIFY_BUFFERED_SUPPLY', targetSec }],
      targetSec,
    );
  }

  return commitUnbufferedSeek(state, targetSec, nowMs, [], Boolean(event.videoBuffered));
}

function maybeFinalizeEndOfStream(nextState: MseFsmState): MseFsmTransition {
  const effects: MseFsmEffect[] = [];
  let endOfStreamSignaled = nextState.endOfStreamSignaled;

  if (!endOfStreamSignaled && canFinalizeMseEos(nextState)) {
    endOfStreamSignaled = true;
    effects.push({ type: 'FINALIZE_END_OF_STREAM' });
  }

  if (
    nextState.seek.pendingSec === null &&
    nextState.pendingVideoVariantIdx === null &&
    nextState.pendingAudioTrackIdx === null &&
    allEnabledTracksEosAndIdle(nextState.tracks)
  ) {
    return {
      state: { ...nextState, phase: 'ended', endOfStreamSignaled },
      effects,
    };
  }

  if (endOfStreamSignaled !== nextState.endOfStreamSignaled) {
    return {
      state: { ...nextState, endOfStreamSignaled },
      effects,
    };
  }

  return { state: nextState, effects };
}

function settleIfSeekingOrSwitching(
  prevState: MseFsmState,
  nextState: MseFsmState,
): MseFsmTransition | null {
  if (
    (prevState.phase === 'seeking' && prevState.seek.pendingSec === null) ||
    prevState.phase === 'switching'
  ) {
    if (allEnabledTracksSettled(nextState.tracks)) {
      return drainPendingSwitchesOrSettle(nextState, []);
    }
    return maybeFinalizeEndOfStream(nextState);
  }
  return null;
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
    case 'DESTROY':
      return enterTerminal(state, 'destroyed', {});

    case 'FALLBACK_TRIGGERED':
      return enterTerminal(state, 'fallback', {
        reason: event.reason,
        detail: event.detail,
      });

    case 'FATAL_ERROR':
      return enterTerminal(state, 'destroyed', {
        message: event.message,
        detail: event.detail,
      });

    case 'START': {
      if (state.phase !== 'idle') return { state, effects: [] };
      if (getEnabledTrackKinds(state.tracks).length === 0) {
        return enterTerminal(state, 'fallback', { reason: 'no_enabled_tracks' });
      }
      return {
        state: { ...state, phase: 'opening' },
        effects: [{ type: 'ATTACH_MEDIA_SOURCE' }],
      };
    }

    case 'SOURCE_OPEN':
      return handleSourceOpen(state, event);

    case 'PLAYING':
      return state.hasPlayedFrame
        ? { state, effects: [] }
        : { state: { ...state, hasPlayedFrame: true }, effects: [] };

    case 'SEEK_REQUESTED':
      return handleSeekRequested(state, event);

    case 'SEEK_TIMER_FIRED':
      return handleSeekTimerFired(state, event);

    case 'SWITCH_VIDEO_VARIANT': {
      if (state.phase === 'idle' || state.tracks.video.phase === 'disabled') {
        return { state, effects: [] };
      }
      if (!Number.isInteger(event.variantIdx) || event.variantIdx < 0) {
        return { state, effects: [] };
      }
      if (event.variantIdx === state.activeVideoVariantIdx) {
        return state.pendingVideoVariantIdx !== null
          ? { state: { ...state, pendingVideoVariantIdx: null }, effects: [] }
          : { state, effects: [] };
      }
      if (
        state.phase === 'opening' ||
        state.phase === 'seeking' ||
        state.phase === 'switching'
      ) {
        return state.pendingVideoVariantIdx === event.variantIdx
          ? { state, effects: [] }
          : { state: { ...state, pendingVideoVariantIdx: event.variantIdx }, effects: [] };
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
        return state.pendingAudioTrackIdx !== null
          ? { state: { ...state, pendingAudioTrackIdx: null }, effects: [] }
          : { state, effects: [] };
      }
      if (
        state.phase === 'opening' ||
        state.phase === 'seeking' ||
        state.phase === 'switching'
      ) {
        return state.pendingAudioTrackIdx === event.audioTrackIdx
          ? { state, effects: [] }
          : { state: { ...state, pendingAudioTrackIdx: event.audioTrackIdx }, effects: [] };
      }
      const startSec = sanitizeSec(
        event.currentTimeSec,
        state.tracks.audio.supplyCursorSec ?? state.startSec,
      );
      return startAudioSwitch(
        state,
        event.audioTrackIdx,
        { startSec, replaceFromSec: event.replaceFromSec },
        [],
      );
    }

    case 'TRACK_INIT_APPENDED': {
      if (state.phase === 'idle' || state.phase === 'opening') {
        return { state, effects: [] };
      }
      const trackState = state.tracks[event.track];
      if (trackState.phase !== 'pumping' || event.epoch !== trackState.epoch) {
        return { state, effects: [] };
      }
      const nextState: MseFsmState = {
        ...state,
        tracks: {
          ...state.tracks,
          [event.track]: { ...trackState, initAppended: true },
        },
      };
      return settleIfSeekingOrSwitching(state, nextState) ?? { state: nextState, effects: [] };
    }

    case 'TRACK_PROGRESS': {
      if (state.phase === 'idle' || state.phase === 'opening') {
        return { state, effects: [] };
      }
      const trackState = state.tracks[event.track];
      if (trackState.phase !== 'pumping' || event.epoch !== trackState.epoch) {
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
      const nextState: MseFsmState = {
        ...state,
        tracks: { ...state.tracks, [event.track]: nextTrack },
      };
      return settleIfSeekingOrSwitching(state, nextState) ?? { state: nextState, effects: [] };
    }

    case 'TRACK_EOS': {
      if (state.phase === 'idle' || state.phase === 'opening') {
        return { state, effects: [] };
      }
      const trackState = state.tracks[event.track];
      if (trackState.phase !== 'pumping' || event.epoch !== trackState.epoch) {
        return { state, effects: [] };
      }
      const nextTrack: TrackFsmState = {
        ...trackState,
        phase: 'eos',
        queueIdle: event.queueIdle ?? true,
      };
      const nextState: MseFsmState = {
        ...state,
        tracks: { ...state.tracks, [event.track]: nextTrack },
      };
      return (
        settleIfSeekingOrSwitching(state, nextState) ?? maybeFinalizeEndOfStream(nextState)
      );
    }

    case 'TRACK_QUEUE_IDLE': {
      if (state.phase === 'idle' || state.phase === 'opening' || state.phase === 'ended') {
        return { state, effects: [] };
      }
      const trackState = state.tracks[event.track];
      if (trackState.phase === 'disabled' || event.epoch !== trackState.epoch) {
        return { state, effects: [] };
      }
      const nextState: MseFsmState = {
        ...state,
        endOfStreamSignaled:
          trackState.mseBacked && !event.queueIdle ? false : state.endOfStreamSignaled,
        tracks: {
          ...state.tracks,
          [event.track]: { ...trackState, queueIdle: event.queueIdle },
        },
      };
      return event.queueIdle
        ? maybeFinalizeEndOfStream(nextState)
        : { state: nextState, effects: [] };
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
          endOfStreamSignaled: trackState.mseBacked ? false : state.endOfStreamSignaled,
          tracks: { ...state.tracks, [event.track]: nextTrack },
        },
        effects: [{ type: 'ABORT_ACTIVE_PUMPS', epoch: nextEpoch, tracks: [event.track] }],
      };
    }

    case 'TRACK_RESUME': {
      if (state.phase === 'idle' || state.phase === 'opening' || state.seek.pendingSec !== null) {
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
          endOfStreamSignaled: trackState.mseBacked ? false : state.endOfStreamSignaled,
          tracks: { ...state.tracks, [event.track]: nextTrack },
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
      if (
        trackState.phase === 'disabled' ||
        event.epoch !== trackState.epoch ||
        event.recoverable
      ) {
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
