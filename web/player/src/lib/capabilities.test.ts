import assert from 'node:assert/strict';
import test from 'node:test';
import { GobyNativeClient } from '@goby/shared/nativeSdk';
import {
  buildClientCapability,
  clearClientCapabilityCache,
  ensureHardwareDecodeCapabilitiesWarmed,
  isHardwareDecodeCapabilitiesWarmed,
  warmHardwareDecodeCapabilities,
} from './capabilities.ts';
import { clearHardwareDecodeProbeCache } from './hardwareDecode.ts';
import {
  disableClientPGS,
  disableClientVobSub,
  resetClientSubtitleCircuitBreakers,
} from './subtitles/subtitleCapabilities.ts';
import { resolveAssFontUrls } from './subtitles/vtt.ts';

function canPlay10BitHevcAndAv1(mime: string): string {
  if (
    mime.includes('avc1') ||
    mime.includes('hvc1') ||
    mime.includes('av01') ||
    mime.includes('mp4a')
  ) {
    return 'probably';
  }
  return '';
}

function canPlay8BitOnly(mime: string): string {
  if (mime.includes('avc1') || mime.includes('mp4a')) {
    return 'probably';
  }
  return '';
}

test('SDR monitor with 10-bit HEVC/AV1 decoder reports supports_10bit=true and supports_hdr=false', () => {
  const cap = buildClientCapability({
    canPlayType: canPlay10BitHevcAndAv1,
    matchMedia: () => ({ matches: false }),
    supportsMseHls: true,
    supportsNativeHls: false,
    subtitleEnv: { hasWebAssembly: true, hasWorker: true, hasCanvas: true, deviceMemory: 8 },
  });

  assert.equal(cap.supports_10bit, true);
  assert.equal(cap.supports_hdr, false);
  assert.equal(cap.supports_dv, false);
});

test('HDR display matching (dynamic-range: high) with 10-bit decoder reports supports_hdr=true', () => {
  const cap = buildClientCapability({
    canPlayType: canPlay10BitHevcAndAv1,
    matchMedia: (query) => ({ matches: query === '(dynamic-range: high)' }),
    supportsMseHls: true,
    supportsNativeHls: false,
    subtitleEnv: { hasWebAssembly: true, hasWorker: true, hasCanvas: true, deviceMemory: 8 },
  });

  assert.equal(cap.supports_10bit, true);
  assert.equal(cap.supports_hdr, true);
});

test('HDR display matching (video-dynamic-range: high) with 10-bit decoder reports supports_hdr=true', () => {
  const cap = buildClientCapability({
    canPlayType: canPlay10BitHevcAndAv1,
    matchMedia: (query) => ({ matches: query === '(video-dynamic-range: high)' }),
    supportsMseHls: true,
    supportsNativeHls: false,
    subtitleEnv: { hasWebAssembly: true, hasWorker: true, hasCanvas: true, deviceMemory: 8 },
  });

  assert.equal(cap.supports_10bit, true);
  assert.equal(cap.supports_hdr, true);
});

test('HDR display with 8-bit-only decoder reports supports_hdr=false and supports_10bit=false', () => {
  const cap = buildClientCapability({
    canPlayType: canPlay8BitOnly,
    matchMedia: () => ({ matches: true }),
    supportsMseHls: true,
    supportsNativeHls: false,
    subtitleEnv: { hasWebAssembly: true, hasWorker: true, hasCanvas: true, deviceMemory: 8 },
  });

  assert.equal(cap.supports_10bit, false);
  assert.equal(cap.supports_hdr, false);
});

test('missing matchMedia defaults supports_hdr=false even when 10-bit decode is supported', () => {
  const cap = buildClientCapability({
    canPlayType: canPlay10BitHevcAndAv1,
    supportsMseHls: true,
    supportsNativeHls: false,
    subtitleEnv: { hasWebAssembly: true, hasWorker: true, hasCanvas: true, deviceMemory: 8 },
  });

  assert.equal(cap.supports_10bit, true);
  assert.equal(cap.supports_hdr, false);
});

test('resolveAssFontUrls resolves trusted /media/v1/ font URLs, deduplicates, and drops untrusted URLs', () => {
  const client = new GobyNativeClient('https://goby.example.com');
  const urls = resolveAssFontUrls(
    [
      '/media/v1/blobs/aaa111?ticket=t1',
      '/media/v1/blobs/aaa111?ticket=t1',
      'https://evil.example.net/media/v1/blobs/bbb222',
      '/media/v1/blobs/ccc333?ticket=t2',
      '/media/v1/assets/42/sub/2/fonts/ddd444?face=2&ticket=t3',
      '',
    ],
    (raw) => client.resolveMediaUrl(raw),
  );

  assert.deepEqual(urls, [
    'https://goby.example.com/media/v1/blobs/aaa111?ticket=t1',
    'https://goby.example.com/media/v1/blobs/ccc333?ticket=t2',
    'https://goby.example.com/media/v1/assets/42/sub/2/fonts/ddd444?face=2&ticket=t3',
  ]);
});

test('buildClientCapability reflects client_pgs from subtitle capabilities and circuit breaker', () => {
  resetClientSubtitleCircuitBreakers();
  const fullSubtitleEnv = {
    hasWebAssembly: true,
    hasWorker: true,
    hasCanvas: true,
    hasCreateImageBitmap: true,
    deviceMemory: 8,
  };

  const capEnabled = buildClientCapability({
    canPlayType: canPlay10BitHevcAndAv1,
    supportsMseHls: true,
    supportsNativeHls: false,
    subtitleEnv: fullSubtitleEnv,
  });
  assert.equal(capEnabled.client_ass, true);
  assert.equal(capEnabled.client_pgs, true);
  assert.equal(capEnabled.client_vobsub, true);

  disableClientPGS();
  disableClientVobSub();
  try {
    const capFallback = buildClientCapability({
      canPlayType: canPlay10BitHevcAndAv1,
      supportsMseHls: true,
      supportsNativeHls: false,
      subtitleEnv: fullSubtitleEnv,
    });
    assert.equal(capFallback.client_ass, true);
    assert.equal(capFallback.client_pgs, false);
    assert.equal(capFallback.client_vobsub, false);
  } finally {
    resetClientSubtitleCircuitBreakers();
  }
});

test('buildClientCapability advertises client_wasm_audio_codecs when MSE + FLAC + WASM are supported', () => {
  const cap = buildClientCapability({
    supportsWasmAudio: true,
    mseTypeSupported: (mime) => mime === 'audio/mp4; codecs="fLaC"',
    canPlayType: (mime) => (mime.includes('fLaC') || mime.includes('mp4a') ? 'probably' : ''),
    supportsMseHls: true,
    supportsNativeHls: false,
  });
  assert.deepEqual(cap.client_wasm_audio_codecs, ['truehd', 'mlp', 'dts', 'ac3', 'eac3']);

  const capDisabled = buildClientCapability({
    canPlayType: (mime) => (mime.includes('mp4a') ? 'probably' : ''),
    supportsMseHls: true,
    supportsNativeHls: false,
    supportsWasmAudio: false,
  });
  assert.equal(capDisabled.client_wasm_audio_codecs, undefined);
});


test('direct FLAC, screen size and AC3 support are not MSE or decode limits', () => {
  const cap = buildClientCapability({
    canPlayType: () => 'probably', supportsWasmAudio: true,
    mseTypeSupported: () => false,
  });
  assert.equal(cap.client_wasm_audio_codecs, undefined);
  for (const limit of [cap.max_width, cap.max_height, cap.max_bitrate_bps, cap.max_audio_channels]) {
    assert.equal(limit, undefined);
  }
});

test('buildClientCapability validates MSE codecs via mseTypeSupported and excludes non-smooth software codecs from MediaCapabilities', async () => {
  clearClientCapabilityCache();
  clearHardwareDecodeProbeCache();
  try {
    // MSE probe says H.264 + HEVC + AV1 are supported in MSE, VP9 is NOT (even if canPlayType says probably).
    const capBefore = buildClientCapability({
      canPlayType: () => 'probably',
      supportsMseHls: true,
      mseTypeSupported: (mime) => !mime.includes('vp9'),
      matchMedia: () => ({ matches: true }),
    });
    assert.deepEqual(capBefore.video_codecs, ['h264', 'hevc', 'av1']);
    assert.equal(capBefore.supports_10bit, true);
    assert.equal(capBefore.supports_hdr, true);

    // MediaCapabilities reports AV1 as unaccelerated non-smooth software decode while HEVC is smooth hardware.
    await warmHardwareDecodeCapabilities({
      codecs: ['hevc', 'av1', 'vp9'],
      mediaCapabilities: {
        decodingInfo: async (cfg) => {
          if (cfg.video.contentType.includes('av01')) {
            return { supported: true, smooth: false, powerEfficient: false };
          }
          return { supported: true, smooth: true, powerEfficient: true };
        },
      },
    });

    const capAfter = buildClientCapability({
      canPlayType: () => 'probably',
      supportsMseHls: true,
      mseTypeSupported: (mime) => !mime.includes('vp9'),
      matchMedia: () => ({ matches: true }),
    });
    assert.deepEqual(capAfter.video_codecs, ['h264', 'hevc']);
    assert.equal(capAfter.supports_10bit, true);
    assert.equal(capAfter.supports_hdr, true);
  } finally {
    clearClientCapabilityCache();
    clearHardwareDecodeProbeCache();
  }
});

test('buildClientCapability memoizes default static codec probing across repeated negotiations', () => {
  clearClientCapabilityCache();
  const prevDoc = (globalThis as { document?: unknown }).document;
  let createVideoCalls = 0;
  (globalThis as { document?: unknown }).document = {
    createElement: (tag: string) => {
      if (tag === 'video') {
        createVideoCalls += 1;
      }
      return {
        canPlayType: (mime: string) =>
          mime.includes('avc1') || mime.includes('mp4a') ? 'probably' : '',
      };
    },
  };
  try {
    const first = buildClientCapability({ supportsMseHls: false, maxHeight: 1080 });
    const second = buildClientCapability({ supportsMseHls: false, maxHeight: 720 });
    assert.equal(createVideoCalls, 1);
    assert.equal(first.max_height, 1080);
    assert.equal(second.max_height, 720);
    // Returned arrays must be fresh copies so caller mutations cannot corrupt the cache.
    first.video_codecs?.push('av1');
    const third = buildClientCapability({ supportsMseHls: false });
    assert.deepEqual(third.video_codecs, ['h264']);
  } finally {
    (globalThis as { document?: unknown }).document = prevDoc;
    clearClientCapabilityCache();
  }
});

test('ensureHardwareDecodeCapabilitiesWarmed awaits fast MediaCapabilities probe and caps stalled probes', async () => {
  clearClientCapabilityCache();
  clearHardwareDecodeProbeCache();
  const prevNavDesc = Object.getOwnPropertyDescriptor(globalThis, 'navigator');
  try {
    // 1. Fast probe completes within 50ms cap and updates buildClientCapability immediately.
    let calls = 0;
    Object.defineProperty(globalThis, 'navigator', {
      configurable: true,
      value: {
        mediaCapabilities: {
          decodingInfo: async (cfg: { video: { contentType: string } }) => {
            calls += 1;
            if (cfg.video.contentType.includes('av01')) {
              return { supported: true, smooth: false, powerEfficient: false };
            }
            return { supported: true, smooth: true, powerEfficient: true };
          },
        },
      },
    });

    assert.equal(isHardwareDecodeCapabilitiesWarmed(), false);
    await ensureHardwareDecodeCapabilitiesWarmed(50);
    assert.equal(isHardwareDecodeCapabilitiesWarmed(), true);
    assert.equal(calls, 3);

    // Calling again is a memoized no-op (zero extra decodingInfo calls).
    await ensureHardwareDecodeCapabilitiesWarmed(50);
    assert.equal(calls, 3);

    const cap = buildClientCapability({
      canPlayType: () => 'probably',
      supportsMseHls: true,
      mseTypeSupported: () => true,
    });
    assert.ok(!cap.video_codecs?.includes('av1'), 'av1 excluded on initial negotiation');
    assert.ok(cap.video_codecs?.includes('hevc'));

    // 2. Stalled probe returns within bounded timeoutMs without hanging startup.
    clearClientCapabilityCache();
    clearHardwareDecodeProbeCache();
    Object.defineProperty(globalThis, 'navigator', {
      configurable: true,
      value: {
        mediaCapabilities: {
          decodingInfo: () => new Promise(() => undefined),
        },
      },
    });

    const started = Date.now();
    await ensureHardwareDecodeCapabilitiesWarmed(15);
    const elapsed = Date.now() - started;
    assert.ok(elapsed < 200, `expected bounded wait, elapsed=${elapsed}ms`);
  } finally {
    if (prevNavDesc) {
      Object.defineProperty(globalThis, 'navigator', prevNavDesc);
    } else {
      delete (globalThis as { navigator?: unknown }).navigator;
    }
    clearClientCapabilityCache();
    clearHardwareDecodeProbeCache();
  }
});

