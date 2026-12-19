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
  const hwSmooth = classifyDecodingInfo({ supported: true, smooth: true, powerEfficient: true });
  assert.equal(hwSmooth.status, 'hardware');
  assert.equal(hwSmooth.label, '硬件解码（流畅）');

  const hwHeavy = classifyDecodingInfo({ supported: true, smooth: false, powerEfficient: true });
  assert.equal(hwHeavy.status, 'hardware_heavy');
  assert.equal(hwHeavy.label, '硬件解码（高负载）');

  const swSmooth = classifyDecodingInfo({ supported: true, smooth: true, powerEfficient: false });
  assert.equal(swSmooth.status, 'software');
  assert.equal(swSmooth.label, '软件解码');

  const swHeavy = classifyDecodingInfo({ supported: true, smooth: false, powerEfficient: false });
  assert.equal(swHeavy.status, 'software');
  assert.equal(swHeavy.label, '软件解码（高负载）');

  const unknown = classifyDecodingInfo({ supported: false, smooth: false, powerEfficient: false });
  assert.equal(unknown.status, 'unknown');
  assert.equal(unknown.label, '未知');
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
  assert.equal(res.label, '硬件解码（流畅）');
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
