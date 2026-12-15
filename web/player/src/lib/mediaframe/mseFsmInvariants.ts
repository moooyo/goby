import {
  allEnabledTracksEosAndIdle,
  getEnabledTrackKinds,
  type MseFsmState,
} from './mseFsmTypes.ts';

function invariant(condition: boolean, message: string): void {
  if (!condition) {
    throw new Error(`MSE FSM invariant violated: ${message}`);
  }
}

/**
 * Verifies all structural and lifecycle invariants on an `MseFsmState`.
 *
 * Guarded so Vite production builds statically eliminate the assertion body
 * while DEV builds and Node unit/DST tests execute every check.
 */
export function assertMseFsmInvariants(state: MseFsmState): void {
  if (
    typeof import.meta.env !== 'undefined' &&
    !import.meta.env.DEV &&
    import.meta.env.MODE !== 'test'
  ) {
    return;
  }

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
      'seek.pendingSec must be finite >= 0 when timerActive',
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
