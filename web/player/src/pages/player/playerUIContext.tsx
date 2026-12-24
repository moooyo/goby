import { createContext, useContext, type ReactNode, type RefObject } from 'react';
import type { PlaybackMarker, PlaybackSubtitleTrack } from '../../lib/api.ts';
import type { SubtitleStyle } from '../../lib/preferences.ts';
import type { QualityOption } from '../../lib/quality.ts';
import type { VideoFitMode } from '../../lib/videoFit.ts';
import type { PanelAnchor, PlayerLayoutMode, PlayerPanelId } from './types.ts';
import type { HudFeedbackStore } from './usePlayerChrome.ts';
import type { AutoSkipUndoState } from './useUpNextAndMarkers.ts';

export interface PlayerUIContextValue {
  // Element / imperative refs
  readonly videoRef: RefObject<HTMLVideoElement | null>;
  readonly resetScrubRef: RefObject<() => void>;
  readonly hudFeedbackStore: HudFeedbackStore;

  // Stable chrome & transport state
  readonly itemId: number;
  readonly layoutMode: PlayerLayoutMode;
  readonly isFullscreen: boolean;
  readonly pipSupported: boolean;
  readonly effectiveDurationMs: number;
  readonly chapters: readonly PlaybackMarker[];
  readonly nightAudioActive: boolean;
  readonly ambientLightEnabled: boolean;
  readonly videoFit: VideoFitMode;
  readonly hasEpisodes: boolean;
  readonly showEpisodes: boolean;
  readonly showStats: boolean;
  readonly showShortcuts: boolean;
  readonly showResumePill: boolean;

  // Track, quality & subtitle tuning state
  readonly qualityOptions: readonly QualityOption[];
  readonly activeQualityOptionId: string;
  readonly secondarySubCandidates: readonly PlaybackSubtitleTrack[];
  readonly hasLocalSubtitle: boolean;
  readonly localSubtitleLabel?: string;
  readonly canUpdatePrefs: boolean;
  readonly subStyle: SubtitleStyle;
  readonly subFontScale: number;
  readonly subBgOpacity: number;
  readonly subBottomOffset: number;
  readonly subBrightness: number;

  // Unified mutually-exclusive panel & overlay visibility state
  readonly activePanel: PlayerPanelId;
  readonly panelAnchor: PanelAnchor | null;
  readonly subtitleTuneReturnPanel: 'subtitles' | 'more';
  readonly undoAutoSkip: AutoSkipUndoState | null;
  readonly upNextVisible: boolean;
  readonly nextEpisodeThumbUrl: string;
  readonly autoPlayNext: boolean;

  // Callbacks & actions
  readonly onHoverChange: (hovering: boolean) => void;
  readonly onFocusChange: (focused: boolean) => void;
  readonly onWakeChrome: () => void;
  readonly onScrubbingChange: (scrubbing: boolean) => void;
  readonly onSetActivePanel: (panel: PlayerPanelId) => void;
  readonly onTogglePanel: (panel: Exclude<PlayerPanelId, null>) => void;
  readonly onTogglePlayPause: () => void;
  readonly onSeekByMs: (deltaMs: number) => void;
  readonly onRestartFromBeginning: () => void;
  readonly onToggleMute: () => void;
  readonly onVolumeChange: (nextVol: number) => void;
  readonly onSelectChapter: (startMs: number) => void;
  readonly onQualityChange: (nextId: string) => void;
  readonly onAudioChange: (nextIdx: number) => void;
  readonly onSubtitleChange: (nextIdx: number) => void;
  readonly onPickLocalSubtitle: () => void;
  readonly onClearLocalSubtitle: () => void;
  readonly onSubStyleChange: (next: SubtitleStyle) => void;
  readonly onSubFontScaleChange: (next: number) => void;
  readonly onSubBgOpacityChange: (next: number) => void;
  readonly onSubBottomOffsetChange: (next: number) => void;
  readonly onSubBrightnessChange: (next: number) => void;
  readonly onPlaybackRateChange: (nextRate: number) => void;
  readonly onToggleEpisodes: () => void;
  readonly onToggleStats: () => void;
  readonly onToggleShortcuts: () => void;
  readonly onCloseShortcuts: () => void;
  readonly onToggleWatched: () => void;
  readonly onToggleFavorite: () => void;
  readonly onToggleNightAudio: () => void;
  readonly onToggleAmbientLight: () => void;
  readonly onSetVideoFit: (mode: VideoFitMode) => void;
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
 * Transient HUD state isolated from PlayerUIContext so chapter transitions,
 * marker windows, and idle chrome hides do not re-render stable control bar
 * and modal consumers. 1Hz Up Next countdown ticks and HUD flashes live in
 * their own isolated leaf components/stores so PlayerPageBody never re-renders.
 */
export interface PlayerHudContextValue {
  readonly isChromeHidden: boolean;
  readonly activeChapter: PlaybackMarker | null;
  readonly activeMarker: PlaybackMarker | undefined;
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
