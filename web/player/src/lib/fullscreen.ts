// Cross-browser fullscreen helpers supporting standard Fullscreen API,
// prefixed WebKit fullscreen, and iOS/iPadOS Safari native video fullscreen.

export interface FullscreenDocumentLike {
  fullscreenElement?: Element | null;
  webkitFullscreenElement?: Element | null;
  exitFullscreen?: () => Promise<void> | void;
  webkitExitFullscreen?: () => Promise<void> | void;
}

export interface FullscreenStageLike {
  requestFullscreen?: () => Promise<void> | void;
  webkitRequestFullscreen?: () => Promise<void> | void;
}

export interface FullscreenVideoLike {
  webkitDisplayingFullscreen?: boolean;
  webkitSupportsFullscreen?: boolean;
  webkitEnterFullscreen?: () => void;
  webkitExitFullscreen?: () => void;
}

export type FullscreenToggleOutcome =
  | 'exited'
  | 'entered_stage'
  | 'entered_ios_video'
  | 'unsupported';

export function isPlayerFullscreenActive(
  doc: FullscreenDocumentLike | null | undefined,
  video?: FullscreenVideoLike | null,
): boolean {
  return Boolean(
    doc?.fullscreenElement ||
      doc?.webkitFullscreenElement ||
      video?.webkitDisplayingFullscreen,
  );
}

export function togglePlayerFullscreen(
  doc: FullscreenDocumentLike | null | undefined,
  stageEl: FullscreenStageLike | null | undefined,
  video?: FullscreenVideoLike | null,
): FullscreenToggleOutcome {
  if (isPlayerFullscreenActive(doc, video)) {
    if (typeof doc?.exitFullscreen === 'function' && doc.fullscreenElement) {
      Promise.resolve(doc.exitFullscreen()).catch(() => undefined);
      return 'exited';
    }
    if (typeof doc?.webkitExitFullscreen === 'function' && doc.webkitFullscreenElement) {
      Promise.resolve(doc.webkitExitFullscreen()).catch(() => undefined);
      return 'exited';
    }
    if (typeof video?.webkitExitFullscreen === 'function' && video.webkitDisplayingFullscreen) {
      try {
        video.webkitExitFullscreen();
      } catch {
        // Ignore Safari native fullscreen exit errors.
      }
      return 'exited';
    }
  }

  if (typeof stageEl?.requestFullscreen === 'function') {
    Promise.resolve(stageEl.requestFullscreen()).catch(() => undefined);
    return 'entered_stage';
  }
  if (typeof stageEl?.webkitRequestFullscreen === 'function') {
    Promise.resolve(stageEl.webkitRequestFullscreen()).catch(() => undefined);
    return 'entered_stage';
  }
  if (typeof video?.webkitEnterFullscreen === 'function') {
    try {
      video.webkitEnterFullscreen();
      return 'entered_ios_video';
    } catch {
      return 'unsupported';
    }
  }
  return 'unsupported';
}
