// W3C MediaCapabilities API probe for true GPU hardware video decoding status
// (powerEfficient + smooth) used by Playback Technical Info (Stats for Nerds).

export type HardwareDecodeStatus = 'hardware' | 'hardware_heavy' | 'software' | 'unknown';

export interface HardwareDecodeReport {
  readonly status: HardwareDecodeStatus;
  readonly label: string;
  readonly smooth: boolean;
  readonly powerEfficient: boolean;
}

export interface MediaCapabilitiesLike {
  decodingInfo(config: {
    type: 'media-source' | 'file';
    video: {
      contentType: string;
      width: number;
      height: number;
      bitrate: number;
      framerate: number;
    };
  }): Promise<{
    readonly supported: boolean;
    readonly smooth: boolean;
    readonly powerEfficient: boolean;
  }>;
}

const UNKNOWN_REPORT: HardwareDecodeReport = {
  status: 'unknown',
  label: 'Unknown',
  smooth: false,
  powerEfficient: false,
};

export function buildVideoContentType(codec: string): string {
  const c = codec.trim();
  if (!c || c === '—') return '';
  if (c.includes('/')) return c;
  const low = c.toLowerCase();
  if (low === 'vp9' || low === 'vp8' || low.startsWith('vp09')) {
    return `video/webm; codecs="${c}"`;
  }
  const rfc =
    low === 'h264' || low === 'avc'
      ? 'avc1.640028'
      : low === 'hevc' || low === 'h265'
        ? 'hvc1.1.6.L120.90'
        : low === 'av1'
          ? 'av01.0.08M.08'
          : c;
  return `video/mp4; codecs="${rfc}"`;
}

export function classifyDecodingInfo(info: {
  readonly supported: boolean;
  readonly smooth: boolean;
  readonly powerEfficient: boolean;
}): HardwareDecodeReport {
  if (!info.supported) {
    return UNKNOWN_REPORT;
  }
  if (info.powerEfficient) {
    return info.smooth
      ? {
          status: 'hardware',
          label: 'Hardware GPU (Smooth)',
          smooth: true,
          powerEfficient: true,
        }
      : {
          status: 'hardware_heavy',
          label: 'Hardware GPU (High Load)',
          smooth: false,
          powerEfficient: true,
        };
  }
  return {
    status: 'software',
    label: info.smooth ? 'Software CPU' : 'Software CPU (Heavy)',
    smooth: info.smooth,
    powerEfficient: false,
  };
}

const probeCache = new Map<string, HardwareDecodeReport>();

export function clearHardwareDecodeProbeCache(): void {
  probeCache.clear();
}

export async function probeVideoHardwareDecode(params: {
  readonly codec: string;
  readonly width: number;
  readonly height: number;
  readonly bitrateBps?: number;
  readonly framerate?: number;
  readonly deliveryType?: 'media-source' | 'file';
  readonly mediaCapabilities?: MediaCapabilitiesLike | null;
}): Promise<HardwareDecodeReport> {
  const contentType = buildVideoContentType(params.codec);
  if (!contentType) {
    return UNKNOWN_REPORT;
  }
  const width = params.width > 0 ? Math.round(params.width) : 1920;
  const height = params.height > 0 ? Math.round(params.height) : 1080;
  const bitrate =
    params.bitrateBps && params.bitrateBps > 0
      ? Math.round(params.bitrateBps)
      : height >= 2160
        ? 25_000_000
        : 8_000_000;
  const framerate = params.framerate && params.framerate > 0 ? params.framerate : 30;
  const deliveryType = params.deliveryType ?? 'media-source';

  const cacheKey = `${deliveryType}|${contentType}|${width}x${height}|${bitrate}|${framerate}`;
  const cached = probeCache.get(cacheKey);
  if (cached && params.mediaCapabilities === undefined) {
    return cached;
  }

  const mc =
    params.mediaCapabilities !== undefined
      ? params.mediaCapabilities
      : typeof navigator !== 'undefined'
        ? (navigator as unknown as { mediaCapabilities?: MediaCapabilitiesLike }).mediaCapabilities ??
          null
        : null;

  if (!mc || typeof mc.decodingInfo !== 'function') {
    return UNKNOWN_REPORT;
  }

  try {
    const info = await mc.decodingInfo({
      type: deliveryType,
      video: {
        contentType,
        width,
        height,
        bitrate,
        framerate,
      },
    });
    const report = classifyDecodingInfo(info);
    if (params.mediaCapabilities === undefined) {
      probeCache.set(cacheKey, report);
    }
    return report;
  } catch {
    return UNKNOWN_REPORT;
  }
}
