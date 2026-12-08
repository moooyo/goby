// Types for the framework-agnostic PlaybackEngine finite state machine.

import type {
  AuthSession,
  MediaItem,
  PlaybackOptions,
  PlaybackSession,
} from '../../types.ts';
import type {
  ResolvedSubtitleTrack,
  SubtitleResolutionContext,
  SubtitleSwitchDecision,
} from '../subtitles/SubtitleController.ts';
import type {
  IntroCreditsState,
  TimeInterval,
} from './IntroCreditsController.ts';
import type {
  ProgressApi,
  ProgressMediaSnapshot,
} from './ProgressReporter.ts';

export type PlaybackPhase =
  | 'idle'
  | 'negotiating'
  | 'opening'
  | 'recovering_native'
  | 'playing'
  | 'paused'
  | 'buffering'
  | 'ended'
  | 'error';

export interface PlaybackError {
  readonly code: string;
  readonly message: string;
}

export interface PlaybackEngineSnapshot {
  readonly phase: PlaybackPhase;
  readonly generation: number;
  readonly item: MediaItem | null;
  readonly session: PlaybackSession | null;
  readonly selection: PlaybackOptions;
  readonly positionSec: number;
  readonly requestedPositionSec: number;
  readonly durationSec: number;
  readonly paused: boolean;
  readonly pauseIntent: boolean;
  readonly buffering: boolean;
  readonly ended: boolean;
  readonly error: PlaybackError | null;
  readonly activeSubtitle: ResolvedSubtitleTrack;
  readonly introCredits: IntroCreditsState;
  readonly disposed: boolean;
}

export type PlaybackEngineListener = () => void;

export interface PlaybackStartOptions {
  readonly positionSec?: number;
  readonly keepPaused?: boolean;
}

export interface PlaybackNegotiationParams {
  readonly item: MediaItem;
  readonly options: PlaybackOptions;
  readonly positionSec: number;
  readonly signal: AbortSignal;
}

export interface PlaybackNegotiationResult {
  readonly session: PlaybackSession;
  readonly resolvedSelection?: PlaybackOptions;
  readonly subtitleContext?: SubtitleResolutionContext;
  readonly intro?: TimeInterval | null;
  readonly credits?: readonly TimeInterval[] | null;
  readonly hasNextEpisode?: boolean;
  readonly autoSkip?: boolean;
  readonly autoNext?: boolean;
}

export type StreamSelectionAction =
  | 'noop'
  | 'in-place-subtitle'
  | 'renegotiated';

export interface StreamSelectionResult {
  readonly action: StreamSelectionAction;
  readonly selection: PlaybackOptions;
  readonly subtitleDecision?: SubtitleSwitchDecision;
  readonly activeSubtitle?: ResolvedSubtitleTrack;
  readonly generation: number;
}

export interface PlaybackEngineDeps {
  readonly progressApi: ProgressApi;
  readonly getAuthSession: () => AuthSession | null;
  readonly negotiate: (
    params: PlaybackNegotiationParams,
  ) => Promise<PlaybackNegotiationResult>;
  readonly readMediaSnapshot?: () => ProgressMediaSnapshot;
  readonly onSubtitleTrackAttached?: (
    track: ResolvedSubtitleTrack,
    session: PlaybackSession,
    generation: number,
  ) => void;
  readonly onAutoSkip?: (targetSec: number) => void;
  readonly onAutoNext?: (item: MediaItem) => void;
  readonly onReportError?: (error: unknown) => void;
  readonly onReportRecovered?: () => void;
  readonly heartbeatIntervalMs?: number;
  readonly autoHeartbeat?: boolean;
  readonly countdownSeconds?: number;
  readonly now?: () => number;
}
