import type { NativeStreamManifestDTO } from '@goby/shared/nativeSdk';

export interface ManagedMediaSourceCtor {
  new (): ManagedMediaSourceInstance;
  isTypeSupported(mimeType: string): boolean;
}

export interface ManagedMediaSourceInstance extends MediaSource {
  readonly streaming?: boolean;
}

declare global {
  interface Window {
    ManagedMediaSource?: ManagedMediaSourceCtor;
  }
}

export interface DetectedMseEngine {
  kind: 'managed' | 'standard';
  ctor: typeof MediaSource | ManagedMediaSourceCtor;
}

function trackMimeType(kind: 'video' | 'audio', codec: string): string {
  return `${kind}/mp4; codecs="${codec}"`;
}

/**
 * Checks whether the current browser can play every primary track in the
 * native_stream manifest via Safari ManagedMediaSource (iOS 17.1+ / Safari 17+)
 * or standard MediaSource Extensions. Returns null when HLS fallback should run.
 */
export function detectNativeMseEngine(
  manifest: NativeStreamManifestDTO | undefined,
): DetectedMseEngine | null {
  if (!manifest || (!manifest.video && !manifest.audio)) {
    return null;
  }
  if (typeof window === 'undefined') {
    return null;
  }

  const candidates: DetectedMseEngine[] = [];
  if (typeof window.ManagedMediaSource === 'function') {
    candidates.push({ kind: 'managed', ctor: window.ManagedMediaSource });
  }
  if (typeof window.MediaSource === 'function') {
    candidates.push({ kind: 'standard', ctor: window.MediaSource });
  }

  for (const candidate of candidates) {
    const videoOk =
      !manifest.video ||
      candidate.ctor.isTypeSupported(trackMimeType('video', manifest.video.codec));
    const audioOk =
      !manifest.audio ||
      candidate.ctor.isTypeSupported(trackMimeType('audio', manifest.audio.codec));
    if (videoOk && audioOk) {
      return candidate;
    }
  }
  return null;
}
