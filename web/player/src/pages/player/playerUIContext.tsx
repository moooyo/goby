import { createContext, useContext, type ReactNode, type RefObject } from 'react';
import type { PlaybackMarker, PlaybackSubtitleTrack } from '../../lib/api.ts';
import type { QualityOption } from '../../lib/quality.ts';
import type { HudFeedback } from './types.ts';
import type { AutoSkipUndoState } from './useUpNextAndMarkers.ts';

export interface PlayerUIContextValue {
  // Element / imperative refs
  readonly videoRef: RefObject<HTMLVideoElement | null>;
  readonly resetScrubRef: RefObject<() => void>;
  readonly subTuneAnchorRef: RefObject<HTMLDivElement | null>;

  // Stable chrome & transport state
  readonly isFullscreen: boolean;
  readonly pipSupported: boolean;
  readonly effectiveDurationMs: number;
  readonly chapters: readonly PlaybackMarker[];
  readonly nightAudioActive: boolean;
  readonly videoFitLabel: string;

  // Track, quality & subtitle tuning state
  readonly qualityOptions: readonly QualityOption[];
  readonly activeQualityOptionId: string;
  readonly secondarySubCandidates: readonly PlaybackSubtitleTrack[];
  readonly hasLocalSubtitle: boolean;
  readonly canUpdatePrefs: boolean;
  readonly subFontScale: number;
  readonly subBgOpacity: number;
  readonly subBottomOffset: number;
  readonly subBrightness: number;

  // Popover, sheet, modal & overlay visibility state
  readonly showSubTune: boolean;
  readonly showMobileSheet: boolean;
  readonly showShortcuts: boolean;
  readonly undoAutoSkip: AutoSkipUndoState | null;
  readonly upNextVisible: boolean;
  readonly nextEpisodeThumbUrl: string;
  readonly autoPlayNext: boolean;

  // Callbacks & actions
  readonly onHoverChange: (hovering: boolean) => void;
  readonly onFocusChange: (focused: boolean) => void;
  readonly onWakeChrome: () => void;
  readonly onScrubbingChange: (scrubbing: boolean) => void;
  readonly onTogglePlayPause: () => void;
  readonly onSeekByMs: (deltaMs: number) => void;
  readonly onToggleMute: () => void;
  readonly onVolumeChange: (nextVol: number) => void;
  readonly onSelectChapter: (startMs: number) => void;
  readonly onQualityChange: (nextId: string) => void;
  readonly onAudioChange: (nextIdx: number) => void;
  readonly onSubtitleChange: (nextIdx: number) => void;
  readonly onPickLocalSubtitle: () => void;
  readonly onToggleSubTune: () => void;
  readonly onCloseSubTune: () => void;
  readonly onSubFontScaleChange: (next: number) => void;
  readonly onSubBgOpacityChange: (next: number) => void;
  readonly onSubBottomOffsetChange: (next: number) => void;
  readonly onSubBrightnessChange: (next: number) => void;
  readonly onPlaybackRateChange: (nextRate: number) => void;
  readonly onToggleMobileSheet: () => void;
  readonly onCloseMobileSheet: () => void;
  readonly onCloseShortcuts: () => void;
  readonly onToggleNightAudio: () => void;
  readonly onCycleVideoFit: () => void;
  readonly onTogglePip: () => void;
  readonly onToggleFullscreen: () => void;
  readonly onExit: () => void;
  readonly onSkipActiveMarker: () => void;
  readonly onUndoAutoSkip: () => void;
  readonly onPlayNextEpisode: () => void;
  readonly onDismissUpNext: () => void;
  readonly onToggleAutoPlayNext: (next: boolean) => void;
}

/**
 * High-churn transient HUD state isolated from PlayerUIContext so 1-second Up Next
 * ticks, HUD flashes, chapter transitions, and idle chrome hides do not re-render
 * stable control bar and modal consumers.
 */
export interface PlayerHudContextValue {
  readonly isChromeHidden: boolean;
  readonly activeChapter: PlaybackMarker | null;
  readonly hudFeedback: HudFeedback | null;
  readonly activeMarker: PlaybackMarker | undefined;
  readonly upNextCountdown: number;
  readonly upNextProgressPct: number;
}

const PlayerUIContext = createContext<PlayerUIContextValue | null>(null);
const PlayerHudContext = createContext<PlayerHudContextValue | null>(null);

export interface PlayerUIProviderProps {
  readonly value: PlayerUIContextValue;
  readonly children: ReactNode;
}

export function PlayerUIProvider({ value, children }: PlayerUIProviderProps) {
  return <PlayerUIContext.Provider value={value}>{children}</PlayerUIContext.Provider>;
}

export function usePlayerUI(): PlayerUIContextValue {
  const ctx = useContext(PlayerUIContext);
  if (!ctx) {
    throw new Error('usePlayerUI must be used within a PlayerUIProvider');
  }
  return ctx;
}

export interface PlayerHudProviderProps {
  readonly value: PlayerHudContextValue;
  readonly children: ReactNode;
}

export function PlayerHudProvider({ value, children }: PlayerHudProviderProps) {
  return <PlayerHudContext.Provider value={value}>{children}</PlayerHudContext.Provider>;
}

export function usePlayerHud(): PlayerHudContextValue {
  const ctx = useContext(PlayerHudContext);
  if (!ctx) {
    throw new Error('usePlayerHud must be used within a PlayerHudProvider');
  }
  return ctx;
}
