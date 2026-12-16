import assert from 'node:assert/strict';
import test from 'node:test';
import type { PlaybackSessionResponse, PlaybackSubtitleTrack } from '@goby/shared/nativeSdk';
import {
  computeRetryResumeTargetMs,
  formatVideoMediaError,
  resolveInitialSubtitlePreference,
  resolveNativeFallbackAction,
  resolveRequestedSubIdx,
  shouldRefreshExpiredPlaybackSession,
} from './playbackHelpers.ts';

function makeSession(overrides: Partial<PlaybackSessionResponse> = {}): PlaybackSessionResponse {
  return {
    playback_id: '1200000000000', intent_revision: 1, plan_revision: 1,
    session_id: 1,
    item_id: 10,
    asset_id: 100,
    media_revision: 1,
    tier: 'cmaf_remux',
    profile_hash: 'remux',
    stream_url: '/media/v1/assets/100/master.m3u8?ticket=abc',
    ticket: 'abc',
    expires_at_unix_ms: Date.now() + 3600_000,
    duration_ms: 120_000,
    position_ms: 30_000,
    grid_duration_ms: 4_000,
    selected_audio_idx: 1,
    selected_sub_idx: -1,
    subtitle_delivery: 'none',
    audio_tracks: [],
    subtitle_tracks: [],
    markers: [],
    ...overrides,
  };
}

test('formatVideoMediaError maps standard MediaError codes cleanly', () => {
  assert.equal(formatVideoMediaError({ code: 1 }), 'Playback was aborted.');
  assert.equal(
    formatVideoMediaError({ code: 2 }),
    'A network error interrupted video playback.',
  );
  assert.equal(
    formatVideoMediaError({ code: 3, message: 'PIPELINE_ERROR_DECODE' }),
    'The browser could not decode this video stream. (PIPELINE_ERROR_DECODE)',
  );
  assert.equal(
    formatVideoMediaError({ code: 4 }),
    'This media format or stream URL is not supported.',
  );
  assert.equal(formatVideoMediaError(null), 'Video playback failed.');
});

test('resolveNativeFallbackAction routes 422 remux to force_transcode, Safari to native HLS, and non-Safari to truthful error', () => {
  assert.deepEqual(
    resolveNativeFallbackAction({
      reason: 'CMAF init HTTP 422',
      httpStatus: 422,
      tier: 'cmaf_remux',
      forceTranscode: false,
      supportsNativeHls: false,
    }),
    { kind: 'force_transcode' },
  );

  assert.deepEqual(
    resolveNativeFallbackAction({
      reason: 'CMAF init HTTP 422',
      httpStatus: 422,
      tier: 'demuxed_hybrid',
      forceTranscode: false,
      supportsNativeHls: true,
    }),
    { kind: 'force_transcode' },
  );

  // Already on force_transcode: must NOT loop; non-Safari surfaces the real reason.
  assert.deepEqual(
    resolveNativeFallbackAction({
      reason: 'CMAF init HTTP 422',
      httpStatus: 422,
      tier: 'cmaf_remux',
      forceTranscode: true,
      supportsNativeHls: false,
    }),
    { kind: 'error', message: 'Playback error (CMAF init HTTP 422).' },
  );

  // Non-Safari pre-first-frame HTTP 500 surfaces real reason instead of fake browser unsupported error.
  assert.deepEqual(
    resolveNativeFallbackAction({
      reason: 'CMAF init HTTP 500',
      httpStatus: 500,
      tier: 'window_transcode',
      forceTranscode: false,
      supportsNativeHls: false,
    }),
    { kind: 'error', message: 'Playback error (CMAF init HTTP 500).' },
  );

  // Safari with native HLS support falls back to Safari HLS.
  assert.deepEqual(
    resolveNativeFallbackAction({
      reason: 'SourceBuffer append failed',
      tier: 'window_transcode',
      forceTranscode: false,
      supportsNativeHls: true,
    }),
    { kind: 'safari_hls' },
  );
});

test('computeRetryResumeTargetMs preserves undefined on failed initial start and resumes after playback starts', () => {
  // Retrying a failed initial session start must keep undefined so server resume position is preserved.
  assert.equal(
    computeRetryResumeTargetMs({
      hasSession: false,
      latestPosMs: 0,
      currentResumeTargetMs: undefined,
    }),
    undefined,
  );

  // Retrying a failed initial Start Over keeps 0.
  assert.equal(
    computeRetryResumeTargetMs({
      hasSession: false,
      latestPosMs: 0,
      currentResumeTargetMs: 0,
    }),
    0,
  );

  // Once a session exists, retry resumes from latest position.
  assert.equal(
    computeRetryResumeTargetMs({
      hasSession: true,
      latestPosMs: 48_500,
      currentResumeTargetMs: undefined,
    }),
    48_500,
  );

  // Even without session reference, non-zero latestPosMs is preserved.
  assert.equal(
    computeRetryResumeTargetMs({
      hasSession: false,
      latestPosMs: 12_000,
      currentResumeTargetMs: undefined,
    }),
    12_000,
  );
});

test('resolveRequestedSubIdx sends -1 immediately when preferred_sub_lang is off', () => {
  assert.equal(
    resolveRequestedSubIdx({
      selectedSubIdx: -1,
      subPreferenceTouched: false,
      preferredSubLang: 'off',
    }),
    -1,
  );
  assert.equal(
    resolveRequestedSubIdx({
      selectedSubIdx: -1,
      subPreferenceTouched: false,
      preferredSubLang: ' OFF ',
    }),
    -1,
  );
  assert.equal(
    resolveRequestedSubIdx({
      selectedSubIdx: -1,
      subPreferenceTouched: false,
      preferredSubLang: 'zho',
    }),
    undefined,
  );
  assert.equal(
    resolveRequestedSubIdx({
      selectedSubIdx: 4,
      subPreferenceTouched: true,
      preferredSubLang: 'off',
    }),
    4,
  );
  assert.equal(
    resolveRequestedSubIdx({
      selectedSubIdx: -1,
      subPreferenceTouched: true,
      preferredSubLang: '',
    }),
    -1,
  );
});

test('resolveInitialSubtitlePreference handles Always Off burn-in override and preferred language renegotiation', () => {
  const vttEng: PlaybackSubtitleTrack = {
    index: 2,
    codec: 'webvtt',
    language: 'eng',
    is_default: false,
    is_forced: false,
    is_external: true,
    url: '/media/v1/blobs/eng.vtt?ticket=t',
  };
  const pgsZhoNoUrl: PlaybackSubtitleTrack = {
    index: 3,
    codec: 'hdmv_pgs_subtitle',
    language: 'zho',
    is_default: false,
    is_forced: false,
    is_external: false,
  };
  const pgsJpnWithUrl: PlaybackSubtitleTrack = {
    index: 4,
    codec: 'pgs',
    language: 'jpn',
    is_default: false,
    is_forced: false,
    is_external: false,
    url: '/media/v1/blobs/jpn.sup?ticket=t',
  };

  // Always Off: clean server response -> no renegotiation.
  assert.deepEqual(
    resolveInitialSubtitlePreference({
      session: makeSession({ subtitle_delivery: 'none', subtitle_tracks: [vttEng, pgsZhoNoUrl] }),
      preferredSubLang: 'off',
      currentSelectedSubIdx: -1,
      clientAssEnabled: true,
      clientPgsEnabled: true,
      clientVobSubEnabled: true,
    }),
    { nextSubIdx: -1, markTouched: true, shouldRenegotiate: false },
  );

  // Always Off: if server still returned burn_in, trigger renegotiation with -1.
  assert.deepEqual(
    resolveInitialSubtitlePreference({
      session: makeSession({
        subtitle_delivery: 'burn_in',
        selected_sub_idx: 3,
        subtitle_tracks: [vttEng, pgsZhoNoUrl],
      }),
      preferredSubLang: 'off',
      currentSelectedSubIdx: -1,
      clientAssEnabled: true,
      clientPgsEnabled: true,
      clientVobSubEnabled: true,
    }),
    { nextSubIdx: -1, markTouched: true, shouldRenegotiate: true },
  );

  // Preferred language matching a track without client URL triggers server renegotiation.
  assert.deepEqual(
    resolveInitialSubtitlePreference({
      session: makeSession({
        subtitle_delivery: 'none',
        selected_sub_idx: -1,
        subtitle_tracks: [vttEng, pgsZhoNoUrl],
      }),
      preferredSubLang: 'zho',
      currentSelectedSubIdx: -1,
      clientAssEnabled: true,
      clientPgsEnabled: true,
      clientVobSubEnabled: true,
    }),
    { nextSubIdx: 3, markTouched: true, shouldRenegotiate: true },
  );

  // Preferred language matching a PGS track when client PGS is disabled triggers renegotiation.
  assert.deepEqual(
    resolveInitialSubtitlePreference({
      session: makeSession({
        subtitle_delivery: 'none',
        selected_sub_idx: -1,
        subtitle_tracks: [pgsJpnWithUrl],
      }),
      preferredSubLang: 'jpn',
      currentSelectedSubIdx: -1,
      clientAssEnabled: true,
      clientPgsEnabled: false,
      clientVobSubEnabled: true,
    }),
    { nextSubIdx: 4, markTouched: true, shouldRenegotiate: true },
  );

  // Preferred language already burned in by server does NOT renegotiate redundantly.
  assert.deepEqual(
    resolveInitialSubtitlePreference({
      session: makeSession({
        subtitle_delivery: 'burn_in',
        selected_sub_idx: 3,
        subtitle_tracks: [vttEng, pgsZhoNoUrl],
      }),
      preferredSubLang: 'zho',
      currentSelectedSubIdx: -1,
      clientAssEnabled: true,
      clientPgsEnabled: true,
      clientVobSubEnabled: true,
    }),
    { nextSubIdx: 3, markTouched: true, shouldRenegotiate: false },
  );

  // Preferred language matching a client-renderable VTT track renders client-side with zero renegotiation.
  assert.deepEqual(
    resolveInitialSubtitlePreference({
      session: makeSession({
        subtitle_delivery: 'external',
        selected_sub_idx: -1,
        subtitle_tracks: [vttEng, pgsZhoNoUrl],
      }),
      preferredSubLang: 'eng',
      currentSelectedSubIdx: -1,
      clientAssEnabled: true,
      clientPgsEnabled: true,
      clientVobSubEnabled: true,
    }),
    { nextSubIdx: 2, markTouched: true, shouldRenegotiate: false },
  );

  // Preferred client-renderable track when server auto-picked another track as burn_in must renegotiate off burn_in.
  assert.deepEqual(
    resolveInitialSubtitlePreference({
      session: makeSession({
        subtitle_delivery: 'burn_in',
        selected_sub_idx: 3,
        subtitle_tracks: [vttEng, pgsZhoNoUrl],
      }),
      preferredSubLang: 'eng',
      currentSelectedSubIdx: -1,
      clientAssEnabled: true,
      clientPgsEnabled: true,
      clientVobSubEnabled: true,
    }),
    { nextSubIdx: 2, markTouched: true, shouldRenegotiate: true },
  );
});

test('shouldRefreshExpiredPlaybackSession detects expired 401/403 tickets once and ignores non-expired or non-auth errors', () => {
  const now = 1_700_000_100_000;
  assert.equal(
    shouldRefreshExpiredPlaybackSession({
      httpStatus: 403,
      expiresAtUnixMs: now - 1000,
      alreadyRefreshed: false,
      nowMs: now,
    }),
    true,
  );
  assert.equal(
    shouldRefreshExpiredPlaybackSession({
      httpStatus: 401,
      expiresAtUnixMs: now + 3_000,
      alreadyRefreshed: false,
      nowMs: now,
    }),
    true,
  );
  assert.equal(
    shouldRefreshExpiredPlaybackSession({
      httpStatus: 403,
      expiresAtUnixMs: now - 1000,
      alreadyRefreshed: true,
      nowMs: now,
    }),
    false,
  );
  assert.equal(
    shouldRefreshExpiredPlaybackSession({
      httpStatus: 403,
      expiresAtUnixMs: now + 60_000,
      alreadyRefreshed: false,
      nowMs: now,
    }),
    false,
  );
  assert.equal(
    shouldRefreshExpiredPlaybackSession({
      httpStatus: 500,
      expiresAtUnixMs: now - 1000,
      alreadyRefreshed: false,
      nowMs: now,
    }),
    false,
  );
});
