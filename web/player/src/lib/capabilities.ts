// Protocol-neutral client capability builder for POST /api/v1/playback/sessions.

import type { ClientCapability } from '@goby/shared/nativeSdk';
import {
  probeVideoHardwareDecode,
  type MediaCapabilitiesLike,
} from './hardwareDecode.ts';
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
  readonly mseTypeSupported?: (mime: string) => boolean;
  readonly smoothVideoCodecs?: Readonly<Record<string, boolean>>;
  readonly maxAudioChannels?: number;
  readonly maxWidth?: number;
  readonly maxHeight?: number;
  readonly maxBitrateBps?: number;
  readonly subtitleEnv?: SubtitleCapabilityEnv;
}

interface StaticProbeSnapshot {
  readonly supportsWebm: boolean;
  readonly supportsNativeHls: boolean;
  readonly hasMse: boolean;
  readonly videoCodecs: readonly string[];
  readonly audioCodecs: readonly string[];
  readonly supports10BitHevc: boolean;
  readonly supports10BitAv1: boolean;
  readonly supportsHdrDisplay: boolean;
  readonly mseSupportsFlac: boolean;
  readonly hasWasmAndWorker: boolean;
}

const HARDWARE_DECODE_PROBE_CODECS = ['hevc', 'av1', 'vp9'] as const;

let cachedStaticProbeMse: StaticProbeSnapshot | null = null;
let cachedStaticProbeDirect: StaticProbeSnapshot | null = null;
const smoothVideoCodecCache = new Map<string, boolean>();
let hardwareDecodeWarmPromise: Promise<ReadonlyMap<string, boolean>> | null = null;
let hardwareDecodeWarmed = false;

export function clearClientCapabilityCache(): void {
  cachedStaticProbeMse = null;
  cachedStaticProbeDirect = null;
  smoothVideoCodecCache.clear();
  hardwareDecodeWarmPromise = null;
  hardwareDecodeWarmed = false;
}

function hasDefaultMediaCapabilitiesApi(): boolean {
  const nav = (globalThis as { navigator?: { mediaCapabilities?: MediaCapabilitiesLike } })
    .navigator;
  return typeof nav?.mediaCapabilities?.decodingInfo === 'function';
}

/**
 * Returns true when `MediaCapabilities` hardware-decode probing has already
 * completed (or when the host environment does not expose `MediaCapabilities`).
 */
export function isHardwareDecodeCapabilitiesWarmed(): boolean {
  return hardwareDecodeWarmed || !hasDefaultMediaCapabilitiesApi();
}

/**
 * Probes `navigator.mediaCapabilities.decodingInfo()` once for high-cost codecs
 * (HEVC, AV1, VP9) at 4K/2160p so software-only stutter codecs (`!powerEfficient && !smooth`)
 * are excluded from advertised `video_codecs` on subsequent session negotiations.
 */
export function warmHardwareDecodeCapabilities(opts?: {
  readonly codecs?: readonly string[];
  readonly mediaCapabilities?: MediaCapabilitiesLike | null;
}): Promise<ReadonlyMap<string, boolean>> {
  const customProbe = opts?.mediaCapabilities !== undefined || opts?.codecs !== undefined;
  if (!customProbe && hardwareDecodeWarmPromise) {
    return hardwareDecodeWarmPromise;
  }
  const codecs = opts?.codecs ?? HARDWARE_DECODE_PROBE_CODECS;
  const run = (async (): Promise<ReadonlyMap<string, boolean>> => {
    const results = await Promise.all(
      codecs.map(async (codec) => {
        const report = await probeVideoHardwareDecode({
          codec,
          width: 3840,
          height: 2160,
          bitrateBps: 25_000_000,
          framerate: 30,
          deliveryType: 'media-source',
          mediaCapabilities: opts?.mediaCapabilities,
        });
        // Exclude only codecs explicitly reported as non-smooth software CPU decode.
        const isSmooth = !(report.status === 'software' && !report.smooth);
        return [codec, isSmooth] as const;
      }),
    );
    let changed = false;
    for (const [codec, isSmooth] of results) {
      if (smoothVideoCodecCache.get(codec) !== isSmooth) {
        smoothVideoCodecCache.set(codec, isSmooth);
        changed = true;
      }
    }
    if (changed) {
      cachedStaticProbeMse = null;
      cachedStaticProbeDirect = null;
    }
    if (!customProbe) {
      hardwareDecodeWarmed = true;
    }
    return new Map(smoothVideoCodecCache);
  })();

  if (!customProbe) {
    hardwareDecodeWarmPromise = run;
  }
  return run;
}

/**
 * Starts (if needed) and awaits the memoized `warmHardwareDecodeCapabilities()`
 * probe up to a bounded `timeoutMs` cap (default 50ms) so initial playback
 * negotiation reflects `MediaCapabilities` hardware smoothness without stalling startup.
 */
export async function ensureHardwareDecodeCapabilitiesWarmed(
  timeoutMs = 50,
): Promise<void> {
  if (isHardwareDecodeCapabilitiesWarmed()) {
    return;
  }
  const warmPromise = warmHardwareDecodeCapabilities();
  if (!Number.isFinite(timeoutMs) || timeoutMs <= 0) {
    await warmPromise.catch(() => undefined);
    return;
  }
  let timer: ReturnType<typeof globalThis.setTimeout> | undefined;
  try {
    await Promise.race([
      warmPromise.then(() => undefined).catch(() => undefined),
      new Promise<void>((resolve) => {
        timer = globalThis.setTimeout(resolve, timeoutMs);
      }),
    ]);
  } finally {
    if (timer !== undefined) {
      globalThis.clearTimeout(timer);
    }
  }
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

function mediaTypeProbe(): CapabilityProbeEnv['mseTypeSupported'] {
  const root = globalThis as typeof globalThis & { ManagedMediaSource?: typeof MediaSource };
  // Mirror detectNativeMseEngine precedence: ManagedMediaSource first, then MediaSource.
  const engines = [root.ManagedMediaSource, root.MediaSource].filter(
    (engine): engine is typeof MediaSource => typeof engine?.isTypeSupported === 'function',
  );
  if (!engines.length) return undefined;
  return (mime) =>
    engines.some((engine) => {
      try {
        return engine.isTypeSupported(mime);
      } catch {
        return false;
      }
    });
}

function isCodecSmooth(
  codec: string,
  override?: Readonly<Record<string, boolean>>,
): boolean {
  if (override && codec in override) {
    return override[codec] !== false;
  }
  const cached = smoothVideoCodecCache.get(codec);
  return cached !== false;
}

function runStaticProbe(
  env: CapabilityProbeEnv,
  useMseForCodecs: boolean,
): StaticProbeSnapshot {
  const probe = env.canPlayType ?? defaultCanPlayType();
  const mseProbe = env.mseTypeSupported ?? mediaTypeProbe();
  const checkCodec = (mime: string): boolean => {
    if (useMseForCodecs && mseProbe) {
      return mseProbe(mime);
    }
    return supports(probe, mime);
  };

  const supportsWebm =
    supports(probe, 'video/webm; codecs="vp9, opus"') ||
    supports(probe, 'video/webm; codecs="vp8"');
  const supportsNativeHls = supports(probe, 'application/vnd.apple.mpegurl');

  const videoCodecs: string[] = [];
  if (
    checkCodec('video/mp4; codecs="avc1.640028"') ||
    checkCodec('video/mp4; codecs="avc1.42E01E"')
  ) {
    videoCodecs.push('h264');
  }
  if (
    checkCodec('video/mp4; codecs="hvc1.1.6.L120.90"') ||
    checkCodec('video/mp4; codecs="hev1.1.6.L120.90"')
  ) {
    videoCodecs.push('hevc');
  }
  if (
    checkCodec('video/mp4; codecs="av01.0.08M.08"') ||
    checkCodec('video/webm; codecs="av01.0.08M.08"')
  ) {
    videoCodecs.push('av1');
  }
  if (checkCodec('video/webm; codecs="vp9"')) {
    videoCodecs.push('vp9');
  }
  if (videoCodecs.length === 0) {
    videoCodecs.push('h264');
  }

  const audioCodecs: string[] = [];
  if (checkCodec('audio/mp4; codecs="mp4a.40.2"')) {
    audioCodecs.push('aac');
  }
  if (
    checkCodec('audio/webm; codecs="opus"') ||
    checkCodec('audio/mp4; codecs="opus"')
  ) {
    audioCodecs.push('opus');
  }
  if (supports(probe, 'audio/mpeg')) {
    audioCodecs.push('mp3');
  }
  if (supports(probe, 'audio/flac') || checkCodec('audio/mp4; codecs="fLaC"')) {
    audioCodecs.push('flac');
  }
  if (checkCodec('audio/mp4; codecs="ac-3"')) {
    audioCodecs.push('ac3');
  }
  if (checkCodec('audio/mp4; codecs="ec-3"')) {
    audioCodecs.push('eac3');
  }
  if (audioCodecs.length === 0) {
    audioCodecs.push('aac');
  }

  const supports10BitHevc = checkCodec('video/mp4; codecs="hvc1.2.4.L120.90"');
  const supports10BitAv1 = checkCodec('video/mp4; codecs="av01.0.08M.10"');

  return {
    supportsWebm,
    supportsNativeHls,
    hasMse: Boolean(mseProbe),
    videoCodecs,
    audioCodecs,
    supports10BitHevc,
    supports10BitAv1,
    supportsHdrDisplay: detectHdrDisplay(env),
    mseSupportsFlac: Boolean(mseProbe?.('audio/mp4; codecs="fLaC"')),
    hasWasmAndWorker: typeof WebAssembly === 'object' && typeof Worker === 'function',
  };
}

function canUseMemoizedStaticProbe(env: CapabilityProbeEnv): boolean {
  return (
    env.canPlayType === undefined &&
    env.matchMedia === undefined &&
    env.mseTypeSupported === undefined &&
    env.supportsHdrDisplay === undefined &&
    env.supportsWasmAudio === undefined &&
    env.smoothVideoCodecs === undefined
  );
}

export function buildClientCapability(env: CapabilityProbeEnv = {}): ClientCapability {
  let staticProbe: StaticProbeSnapshot;
  if (canUseMemoizedStaticProbe(env)) {
    const useMse = env.supportsMseHls ?? Boolean(mediaTypeProbe());
    if (useMse) {
      if (!cachedStaticProbeMse) {
        cachedStaticProbeMse = runStaticProbe(env, true);
      }
      staticProbe = cachedStaticProbeMse;
    } else {
      if (!cachedStaticProbeDirect) {
        cachedStaticProbeDirect = runStaticProbe(env, false);
      }
      staticProbe = cachedStaticProbeDirect;
    }
  } else {
    const mseAvailable = env.supportsMseHls ?? Boolean(env.mseTypeSupported ?? mediaTypeProbe());
    staticProbe = runStaticProbe(env, mseAvailable);
  }

  const supportsMseHls = env.supportsMseHls ?? staticProbe.hasMse;
  const supportsNativeHls = env.supportsNativeHls ?? staticProbe.supportsNativeHls;

  const containers: string[] = ['mp4'];
  if (staticProbe.supportsWebm) {
    containers.push('webm');
  }
  if (supportsMseHls || supportsNativeHls) {
    containers.push('cmaf');
  }

  // Filter out codecs explicitly flagged as non-smooth software decode via MediaCapabilities.
  // Never drop h264 as the universal fallback.
  const videoCodecs = staticProbe.videoCodecs.filter(
    (codec) => codec === 'h264' || isCodecSmooth(codec, env.smoothVideoCodecs),
  );
  if (videoCodecs.length === 0) {
    videoCodecs.push('h264');
  }
  const audioCodecs = [...staticProbe.audioCodecs];

  const subCaps = detectSubtitleCapabilities(env.subtitleEnv);

  const supports10Bit =
    (staticProbe.supports10BitHevc && isCodecSmooth('hevc', env.smoothVideoCodecs)) ||
    (staticProbe.supports10BitAv1 && isCodecSmooth('av1', env.smoothVideoCodecs));
  const supportsHdr = supports10Bit && staticProbe.supportsHdrDisplay;

  // A direct FLAC decoder does not imply fLaC-in-fMP4 SourceBuffer support.
  const supportsWasmAudio =
    supportsMseHls &&
    (env.supportsWasmAudio ?? staticProbe.hasWasmAndWorker) &&
    staticProbe.mseSupportsFlac;
  const wasmAudioCodecs = supportsWasmAudio
    ? ['truehd', 'mlp', 'dts', 'ac3', 'eac3']
    : undefined;

  return {
    containers,
    video_codecs: videoCodecs,
    audio_codecs: audioCodecs,
    // Screen size, network estimates and AC-3 availability are not decode limits.
    max_width: env.maxWidth,
    max_height: env.maxHeight,
    max_bitrate_bps: env.maxBitrateBps,
    max_audio_channels: env.maxAudioChannels,
    supports_hdr: supportsHdr,
    supports_dv: false,
    supports_10bit: supports10Bit,
    client_ass: subCaps.ass,
    client_pgs: subCaps.pgs,
    client_vobsub: subCaps.vobsub,
    client_vtt: true,
    ...(wasmAudioCodecs ? { client_wasm_audio_codecs: wasmAudioCodecs } : {}),
    prefer_cmaf_hls: false,
    require_audio_selection: true,
  };
}
