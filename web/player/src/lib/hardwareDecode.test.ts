import assert from 'node:assert/strict';
import test from 'node:test';
import {
  buildVideoContentType,
  classifyDecodingInfo,
  clearHardwareDecodeProbeCache,
  probeVideoHardwareDecode,
  type MediaCapabilitiesLike,
} from './hardwareDecode.ts';

test('buildVideoContentType maps short codec names and RFC6381 strings cleanly', () => {
  assert.equal(buildVideoContentType('hvc1.2.4.L150.B0'), 'video/mp4; codecs="hvc1.2.4.L150.B0"');
  assert.equal(buildVideoContentType('hevc'), 'video/mp4; codecs="hvc1.1.6.L120.90"');
  assert.equal(buildVideoContentType('av1'), 'video/mp4; codecs="av01.0.08M.08"');
  assert.equal(buildVideoContentType('vp9'), 'video/webm; codecs="vp9"');
  assert.equal(buildVideoContentType(''), '');
});

test('classifyDecodingInfo distinguishes Hardware GPU, Software CPU, and Unsupported', () => {
  assert.equal(
    classifyDecodingInfo({ supported: true, smooth: true, powerEfficient: true }).status,
    'hardware',
  );
  assert.equal(
    classifyDecodingInfo({ supported: true, smooth: false, powerEfficient: true }).status,
    'hardware_heavy',
  );
  assert.equal(
    classifyDecodingInfo({ supported: true, smooth: true, powerEfficient: false }).status,
    'software',
  );
  assert.equal(
    classifyDecodingInfo({ supported: false, smooth: false, powerEfficient: false }).status,
    'unknown',
  );
});

test('probeVideoHardwareDecode queries MediaCapabilities and handles missing/throwing API safely', async () => {
  clearHardwareDecodeProbeCache();
  let lastConfig: unknown;
  const mc: MediaCapabilitiesLike = {
    async decodingInfo(cfg) {
      lastConfig = cfg;
      return { supported: true, smooth: true, powerEfficient: true };
    },
  };

  const res = await probeVideoHardwareDecode({
    codec: 'hvc1.2.4.L150.B0',
    width: 3840,
    height: 2160,
    bitrateBps: 30_000_000,
    mediaCapabilities: mc,
  });
  assert.equal(res.status, 'hardware');
  assert.equal(res.label, 'Hardware GPU (Smooth)');
  assert.deepEqual(lastConfig, {
    type: 'media-source',
    video: {
      contentType: 'video/mp4; codecs="hvc1.2.4.L150.B0"',
      width: 3840,
      height: 2160,
      bitrate: 30_000_000,
      framerate: 30,
    },
  });

  const unavailable = await probeVideoHardwareDecode({
    codec: 'avc1.640028',
    width: 1920,
    height: 1080,
    mediaCapabilities: null,
  });
  assert.equal(unavailable.status, 'unknown');

  const failing: MediaCapabilitiesLike = {
    async decodingInfo() {
      throw new TypeError('not supported');
    },
  };
  const failed = await probeVideoHardwareDecode({
    codec: 'avc1.640028',
    width: 1920,
    height: 1080,
    mediaCapabilities: failing,
  });
  assert.equal(failed.status, 'unknown');
});
