import type { MouseEvent as ReactMouseEvent } from 'react';
import type { PlaybackSessionResponse, RenditionInfo } from '../../lib/api.ts';
import type { QualityCap } from '../../lib/quality.ts';
import type { DetailPlaybackSelection } from '../../lib/detailPlaybackSelection.ts';
import type { UserPlaybackPrefs } from '../../lib/preferences.ts';
import type { IconName } from '../../components/Icons';

export const HEARTBEAT_INTERVAL_MS = 8_000;
export const CHROME_AUTO_HIDE_MS = 3_000;
export const INLINE_PREFS_DEBOUNCE_MS = 300;
export const HUD_FEEDBACK_MS = 850;
export const BUFFERING_DEBOUNCE_MS = 250;
export const DOUBLE_CLICK_DELAY_MS = 210;
export const DOUBLE_TAP_WINDOW_MS = 270;

export interface PlayerPageProps {
  itemId: number;
  assetId?: number;
  versionId?: number;
  initialPlayback?: DetailPlaybackSelection;
  restart?: boolean;
  prefs?: UserPlaybackPrefs;
  onUpdatePrefs?: (patch: Partial<UserPlaybackPrefs>) => Promise<void>;
  onExit: () => void;
  onPlayItem?: (itemId: number, restart?: boolean, assetId?: number) => void;
  onStateChanged: () => void;
  onNotify: (message: string) => void;
}

export type PlayerLayoutMode = 'desktop' | 'landscape' | 'portrait';

export type PlayerPanelId =
  | null
  | 'subtitles'
  | 'danmaku'
  | 'audio'
  | 'speed'
  | 'quality'
  | 'more'
  | 'subtitle-tune'
  | 'chapters';

export type PanelTriggerKey =
  | 'subtitles'
  | 'danmaku'
  | 'audio'
  | 'more'
  | 'quality'
  | 'speed';

export interface PanelAnchor {
  readonly edge: 'top' | 'bottom';
  readonly left: number;
  readonly top?: number;
  readonly bottom?: number;
  readonly maxHeight: number;
  readonly width: number;
}

export interface HudFeedback {
  id: number;
  label: string;
  icon?: IconName;
  position?: 'center' | 'left' | 'right';
}

export interface ScrubPreviewState {
  ms: number;
  ratio: number;
  trackWidth: number;
  thumbUrl: string | null;
  chapterTitle?: string;
}

export function isHlsStream(session: PlaybackSessionResponse, resolvedUrl: string): boolean {
  return session.tier !== 'direct_play' || /\.m3u8(?:\?|$)/i.test(resolvedUrl);
}

export function resolveStoredQualityCap(
  storedId: string,
  ladder: readonly RenditionInfo[],
): QualityCap | null {
  if (!storedId || storedId === 'auto') return null;
  if (storedId.startsWith('rung:')) {
    const rungName = storedId.slice('rung:'.length);
    const rung = ladder.find((r) => r.name === rungName);
    if (rung) {
      return {
        id: storedId,
        width: rung.width,
        height: rung.height,
        bitrateBps: rung.bitrate_bps,
      };
    }
  }
  return null;
}

export function blurOnPointerClick(event: ReactMouseEvent<HTMLButtonElement>): void {
  if (event.detail > 0) {
    event.currentTarget.blur();
  }
}
