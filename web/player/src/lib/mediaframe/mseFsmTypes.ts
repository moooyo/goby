/**
 * State, event, effect, and configuration types for Goby's native MSE / Safari
 * ManagedMediaSource Finite State Machine.
 */

export const MSE_RAPID_SEEK_BURST_WINDOW_MS = 320;
export const MSE_DEFAULT_RAPID_SEEK_DEBOUNCE_MS = 120;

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
  readonly mseBacked: boolean;
  readonly epoch: number;
  readonly initAppended: boolean;
  readonly queueIdle: boolean;
  readonly supplyCursorSec: number | null;
}

export interface MseSeekFsmState {
  // User intent advances independently of track pump epochs.
  readonly intentId: number;
  readonly pendingSec: number | null;
  readonly lastCommitAtMs: number;
}

export interface MseFsmState {
  readonly phase: MsePhase;
  // Allocator for pump epochs; callbacks are fenced by their own track's epoch.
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
  readonly audioMseBacked?: boolean;
  readonly startSec?: number;
  readonly initialVideoVariantIdx?: number;
  readonly initialAudioTrackIdx?: number;
}

export type MseFsmEvent =
  | { readonly type: 'START' }
  | { readonly type: 'SOURCE_OPEN'; readonly audioMseBacked?: boolean }
  | { readonly type: 'PLAYING' }
  | {
      readonly type: 'SEEK_REQUESTED';
      readonly targetSec: number;
      readonly nowMs: number;
      readonly buffered: boolean;
      readonly videoBuffered?: boolean;
      readonly debounceMs?: number;
    }
  | {
      readonly type: 'SEEK_TIMER_FIRED';
      readonly intentId: number;
      readonly buffered?: boolean;
      readonly videoBuffered?: boolean;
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
      readonly intentId: number;
    }
  | {
      readonly type: 'RESET_BUFFERS_AND_SEEK';
      readonly targetSec: number;
      readonly intentId: number;
    }
  | {
      readonly type: 'VERIFY_BUFFERED_SUPPLY';
      readonly targetSec: number;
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

export function isTerminalPhase(phase: MsePhase): boolean {
  return phase === 'fallback' || phase === 'destroyed';
}

export function getEnabledTrackKinds(tracks: MseFsmState['tracks']): TrackKind[] {
  const out: TrackKind[] = [];
  if (tracks.video.phase !== 'disabled') out.push('video');
  if (tracks.audio.phase !== 'disabled') out.push('audio');
  return out;
}

export function allEnabledTracksEosAndIdle(tracks: MseFsmState['tracks']): boolean {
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

export function allMseBackedTracksEosAndIdle(tracks: MseFsmState['tracks']): boolean {
  let hasMseBacked = false;
  for (const kind of ['video', 'audio'] as const) {
    const t = tracks[kind];
    if (t.phase === 'disabled' || !t.mseBacked) continue;
    hasMseBacked = true;
    if (t.phase !== 'eos' || !t.queueIdle) {
      return false;
    }
  }
  return hasMseBacked;
}
