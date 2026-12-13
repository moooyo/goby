// Protocol-neutral client capability builder for POST /api/v1/playback/sessions.

import type { ClientCapability } from '../../../shared/nativeSdk.ts';
import {
  detectSubtitleCapabilities,
  type SubtitleCapabilityEnv,
} from './subtitles/subtitleCapabilities.ts';

export interface CapabilityProbeEnv {
  readonly canPlayType?: (mime: string) => string;
  readonly matchMedia?: (query: string) => { readonly matches: boolean };
  readonly supportsHdrDisplay?: boolean;
  readonly supportsMseHls?: boolean;
  readonly supportsNativeHls?: boolean;
  readonly supportsWasmAudio?: boolean;
  readonly maxWidth?: number;
  readonly maxHeight?: number;
  readonly maxBitrateBps?: number;
  readonly subtitleEnv?: SubtitleCapabilityEnv;
}

function defaultCanPlayType(): ((mime: string) => string) | undefined {
  const doc = (globalThis as { document?: { createElement?: (tag: string) => unknown } }).document;
  if (!doc || typeof doc.createElement !== 'function') {
    return undefined;
  }
  try {
    const video = doc.createElement('video') as { canPlayType?: (mime: string) => string } | null;
    if (video && typeof video.canPlayType === 'function') {
      return (mime: string) => video.canPlayType!(mime);
    }
  } catch {
    return undefined;
  }
  return undefined;
}

function supports(probe: ((mime: string) => string) | undefined, mime: string): boolean {
  if (!probe) return false;
  try {
    const result = probe(mime);
    return result === 'probably' || result === 'maybe';
  } catch {
    return false;
  }
}

function defaultMatchMedia(): ((query: string) => { readonly matches: boolean }) | undefined {
  const win = globalThis as {
    matchMedia?: (query: string) => { readonly matches: boolean };
  };
  if (typeof win.matchMedia === 'function') {
    return (query: string) => win.matchMedia!(query);
  }
  return undefined;
}

function detectHdrDisplay(env: CapabilityProbeEnv): boolean {
  if (env.supportsHdrDisplay !== undefined) {
    return env.supportsHdrDisplay;
  }
  const mm = env.matchMedia ?? defaultMatchMedia();
  if (!mm) {
    return false;
  }
  try {
    return Boolean(
      mm('(dynamic-range: high)')?.matches || mm('(video-dynamic-range: high)')?.matches,
    );
  } catch {
    return false;
  }
}

function defaultScreenDimension(axis: 'width' | 'height'): number | undefined {
  const scr = (globalThis as { screen?: { width?: unknown; height?: unknown }; devicePixelRatio?: unknown }).screen;
  const dprRaw = (globalThis as { devicePixelRatio?: unknown }).devicePixelRatio;
  const dpr = typeof dprRaw === 'number' && Number.isFinite(dprRaw) && dprRaw > 0 ? Math.min(dprRaw, 2) : 1;
  const raw = axis === 'width' ? scr?.width : scr?.height;
  if (typeof raw === 'number' && Number.isFinite(raw) && raw > 0) {
    return Math.round(raw * dpr);
  }
  return undefined;
}

export function buildClientCapability(env: CapabilityProbeEnv = {}): ClientCapability {
  const probe = env.canPlayType ?? defaultCanPlayType();
  const containers: string[] = ['mp4'];
  const videoCodecs: string[] = [];
  const audioCodecs: string[] = [];

  if (supports(probe, 'video/webm; codecs="vp9, opus"') || supports(probe, 'video/webm; codecs="vp8"')) {
    containers.push('webm');
  }

  const supportsMseHls =
    env.supportsMseHls ??
    typeof (globalThis as { MediaSource?: { isTypeSupported?: unknown } }).MediaSource?.isTypeSupported === 'function';
  const supportsNativeHls = env.supportsNativeHls ?? supports(probe, 'application/vnd.apple.mpegurl');

  if (supportsMseHls || supportsNativeHls) {
    containers.push('cmaf');
  }

  if (
    supports(probe, 'video/mp4; codecs="avc1.640028"') ||
    supports(probe, 'video/mp4; codecs="avc1.42E01E"')
  ) {
    videoCodecs.push('h264');
  }
  if (
    supports(probe, 'video/mp4; codecs="hvc1.1.6.L120.90"') ||
    supports(probe, 'video/mp4; codecs="hev1.1.6.L120.90"')
  ) {
    videoCodecs.push('hevc');
  }
  if (supports(probe, 'video/mp4; codecs="av01.0.08M.08"') || supports(probe, 'video/webm; codecs="av01.0.08M.08"')) {
    videoCodecs.push('av1');
  }
  if (supports(probe, 'video/webm; codecs="vp9"')) {
    videoCodecs.push('vp9');
  }
  if (videoCodecs.length === 0) {
    videoCodecs.push('h264');
  }

  if (supports(probe, 'audio/mp4; codecs="mp4a.40.2"')) {
    audioCodecs.push('aac');
  }
  if (supports(probe, 'audio/webm; codecs="opus"') || supports(probe, 'audio/mp4; codecs="opus"')) {
    audioCodecs.push('opus');
  }
  if (supports(probe, 'audio/mpeg')) {
    audioCodecs.push('mp3');
  }
  if (supports(probe, 'audio/flac') || supports(probe, 'audio/mp4; codecs="fLaC"')) {
    audioCodecs.push('flac');
  }
  if (supports(probe, 'audio/mp4; codecs="ac-3"')) {
    audioCodecs.push('ac3');
  }
  if (supports(probe, 'audio/mp4; codecs="ec-3"')) {
    audioCodecs.push('eac3');
  }
  if (audioCodecs.length === 0) {
    audioCodecs.push('aac');
  }

  const subCaps = detectSubtitleCapabilities(env.subtitleEnv);

  const supports10Bit =
    supports(probe, 'video/mp4; codecs="hvc1.2.4.L120.90"') ||
    supports(probe, 'video/mp4; codecs="av01.0.08M.10"');
  const supportsHdr = supports10Bit && detectHdrDisplay(env);

  const maxWidth = env.maxWidth ?? Math.max(1920, defaultScreenDimension('width') ?? 1920);
  const maxHeight = env.maxHeight ?? Math.max(1080, defaultScreenDimension('height') ?? 1080);

  const supportsWasmAudio =
    env.supportsWasmAudio ??
    (typeof WebAssembly === 'object' &&
      supportsMseHls &&
      audioCodecs.includes('flac'));
  const wasmAudioCodecs = supportsWasmAudio
    ? ['truehd', 'mlp', 'dts', 'ac3', 'eac3']
    : undefined;

  return {
    containers,
    video_codecs: videoCodecs,
    audio_codecs: audioCodecs,
    max_width: maxWidth,
    max_height: maxHeight,
    max_bitrate_bps: env.maxBitrateBps ?? 40_000_000,
    max_audio_channels: audioCodecs.includes('ac3') || audioCodecs.includes('eac3') ? 6 : 2,
    supports_hdr: supportsHdr,
    supports_dv: false,
    supports_10bit: supports10Bit,
    client_ass: subCaps.ass,
    client_pgs: subCaps.pgs,
    client_vobsub: subCaps.vobsub,
    client_vtt: true,
    ...(wasmAudioCodecs ? { client_wasm_audio_codecs: wasmAudioCodecs } : {}),
    prefer_cmaf_hls: supportsMseHls || supportsNativeHls,
  };
}
