import assert from 'node:assert/strict';
import test from 'node:test';
import type { PlaybackSessionResponse } from './api.ts';
import {
  collectPlaybackStats,
  computeBufferAheadSec,
  isWasmAudioActiveForSession,
} from './playerStats.ts';

test('computeBufferAheadSec finds active range and returns 0 outside buffered ranges', () => {
  const ranges: Array<[number, number]> = [
    [0, 12.5],
    [30, 54.2],
  ];
  const buffered = {
    length: ranges.length,
    start: (i: number) => ranges[i]![0],
    end: (i: number) => ranges[i]![1],
  };

  assert.equal(computeBufferAheadSec(buffered, 4.0).toFixed(1), '8.5');
  assert.equal(computeBufferAheadSec(buffered, 30.0).toFixed(1), '24.2');
  assert.equal(computeBufferAheadSec(buffered, 20.0), 0);
  assert.equal(computeBufferAheadSec(null, 5.0), 0);
});

test('collectPlaybackStats reports WASM Lossless FLAC audio, PGS client bitmap, buffer, and dropped frames', () => {
  const session = {
    session_id: 1,
    item_id: 10,
    asset_id: 20,
    tier: 'cmaf_remux',
    stream_url: '/media/v1/assets/20/remux/master.m3u8?ticket=t',
    ticket: 't',
    expires_at_unix_ms: Date.now() + 60_000,
    selected_audio_idx: 1,
    selected_sub_idx: 3,
    subtitle_delivery: 'external',
    target_video_codec: 'hevc',
    target_audio_codec: 'flac',
    target_width: 3840,
    target_height: 2160,
    target_bit_depth: 10,
    target_channels: 2,
    audio_tracks: [
      { index: 1, codec: 'truehd', channels: 8, language: 'eng', title: 'TrueHD Atmos', is_default: true },
      { index: 2, codec: 'aac', channels: 2, language: 'eng', title: 'AAC Stereo', is_default: false },
    ],
    subtitle_tracks: [
      { index: 3, codec: 'hdmv_pgs_subtitle', language: 'eng', title: 'English PGS', is_default: false, is_forced: false, is_external: false },
    ],
    native_stream: {
      duration_ms: 7_200_000,
      grid_duration_ms: 4000,
      video: {
        codec: 'hvc1.2.4.L150.B0',
        init_url: '/init.mp4',
        segment_url_template: '/seg/{index}.m4s',
      },
      audio: {
        codec: 'fLaC',
        init_url: '',
        segment_url_template: '/remux/raw-audio-1/seg/{index}.gbra',
        wasm_raw: true,
        channels: 2,
      },
      audio_tracks: [
        {
          index: 1,
          codec: 'fLaC',
          channels: 2,
          is_default: true,
          init_url: '',
          segment_url_template: '/remux/raw-audio-1/seg/{index}.gbra',
          wasm_raw: true,
        },
        {
          index: 2,
          codec: 'mp4a.40.2',
          channels: 2,
          is_default: false,
          init_url: '/remux/audio-2/init.mp4',
          segment_url_template: '/remux/audio-2/seg/{index}.m4s',
        },
      ],
    },
  } as unknown as PlaybackSessionResponse;

  assert.equal(isWasmAudioActiveForSession(session, 1), true);
  assert.equal(isWasmAudioActiveForSession(session, 2), false);

  const stats = collectPlaybackStats({
    video: {
      videoWidth: 3840,
      videoHeight: 2160,
      currentTime: 10,
      playbackRate: 1.25,
      buffered: { length: 1, start: () => 0, end: () => 34.6 },
      getVideoPlaybackQuality: () => ({ droppedVideoFrames: 2, totalVideoFrames: 1000 }),
    },
    session,
    selectedAudioIdx: 1,
    selectedSubIdx: 3,
  });

  assert.equal(stats.tierLabel, '原画封装 (CMAF)');
  assert.equal(stats.engineLabel, '原生 MSE (CMAF)');
  assert.equal(stats.resolutionLabel, '3840 × 2160');
  assert.equal(stats.videoCodecLabel, 'hvc1.2.4.L150.B0');
  assert.equal(stats.wasmAudioActive, true);
  assert.equal(stats.audioLabel, 'TRUEHD 2.0 → WASM 无损 FLAC');
  assert.equal(stats.subtitleLabel, 'PGS（客户端位图）');
  assert.equal(stats.bitrateLabel, '源画质');
  assert.equal(stats.bufferAheadLabel, '24.6 s');
  assert.equal(stats.framesLabel, '2 / 1000 (0.20%)');
  assert.equal(stats.playbackRateLabel, '1.25×');

  const zeroTotalStats = collectPlaybackStats({
    video: {
      videoWidth: 1280,
      videoHeight: 720,
      currentTime: 0,
      playbackRate: 1,
      buffered: { length: 0, start: () => 0, end: () => 0 },
      getVideoPlaybackQuality: () => ({ droppedVideoFrames: 0, totalVideoFrames: 0 }),
    },
    session,
    selectedAudioIdx: 1,
    selectedSubIdx: -1,
  });
  assert.equal(zeroTotalStats.framesLabel, '0 帧');
});
