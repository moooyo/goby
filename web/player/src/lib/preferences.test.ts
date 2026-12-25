import assert from 'node:assert/strict';
import test from 'node:test';
import {
  clearLegacyLocalPlaybackPrefs,
  DEFAULT_LOCAL_PLAYBACK_PREFS,
  DEFAULT_USER_PREFS,
  formatFileSize,
  formatSubtitleOffsetMs,
  loadLocalPlaybackPrefs,
  matchPreferredTrackIndex,
  parseUserPrefs,
  saveLocalPlaybackPrefs,
  setActivePreferenceUserId,
  toUiPrefsPatch,
} from './preferences.ts';
import { applyVttBottomOffset, shiftVttTimestamps } from './subtitles/vtt.ts';

test('parseUserPrefs normalizes and clamps user ui_prefs safely', () => {
  assert.deepEqual(parseUserPrefs(undefined), DEFAULT_USER_PREFS);
  assert.equal(DEFAULT_USER_PREFS.subtitle_style, 'shadow');
  assert.equal(DEFAULT_USER_PREFS.subtitle_bg_opacity, 0);
  const parsed = parseUserPrefs({
    preferred_audio_lang: ' JPN ',
    preferred_sub_lang: 'ZHO',
    auto_play_next: false,
    auto_skip_intro: true,
    auto_skip_credits: true,
    subtitle_style: 'outline',
    subtitle_font_scale: 9.5,
    subtitle_bg_opacity: -0.5,
    subtitle_bottom_offset: 99,
    subtitle_brightness: 0.2,
  });
  assert.deepEqual(parsed, {
    parallel_downloads: 1,
    preferred_audio_lang: 'jpn',
    preferred_sub_lang: 'zho',
    auto_play_next: false,
    auto_skip_intro: true,
    auto_skip_credits: true,
    subtitle_style: 'outline',
    subtitle_font_scale: 1.75,
    subtitle_bg_opacity: 0,
    subtitle_bottom_offset: 16,
    subtitle_brightness: 0.5,
  });

  assert.equal(parseUserPrefs({ subtitle_style: 'invalid' }).subtitle_style, 'shadow');

  const patch = toUiPrefsPatch({
    preferred_audio_lang: 'ENG',
    subtitle_style: 'background',
    subtitle_font_scale: 1.256,
    subtitle_bg_opacity: 0.5,
    subtitle_brightness: 0.754,
  });
  assert.deepEqual(patch, {
    preferred_audio_lang: 'eng',
    subtitle_style: 'background',
    subtitle_font_scale: 1.26,
    subtitle_bg_opacity: 0.5,
    subtitle_brightness: 0.75,
  });
});

test('matchPreferredTrackIndex handles ISO-639 aliases and prefers full tracks over forced tracks', () => {
  const tracks = [
    { index: 1, language: 'en', is_forced: true },
    { index: 2, language: 'eng', is_forced: false },
    { index: 3, language: 'zh-Hans', is_forced: false },
    { index: 4, language: 'ja', is_forced: false },
  ];
  assert.equal(matchPreferredTrackIndex(tracks, 'eng'), 2);
  assert.equal(matchPreferredTrackIndex(tracks, 'zho'), 3);
  assert.equal(matchPreferredTrackIndex(tracks, 'jpn'), 4);
  assert.equal(matchPreferredTrackIndex(tracks, 'fra'), undefined);
  assert.equal(matchPreferredTrackIndex(tracks, 'off'), undefined);
});

test('shiftVttTimestamps shifts positive/negative millisecond offsets and clamps at zero', () => {
  const sample = [
    'WEBVTT',
    '',
    '00:00:00.300 --> 00:00:02.000 align:center',
    'Opening line',
    '',
    '01:02.500 --> 01:05.750',
    'Short format cue',
    '',
  ].join('\n');

  const delayed = shiftVttTimestamps(sample, 500);
  assert.match(delayed, /00:00:00\.800 --> 00:00:02\.500 align:center/);
  assert.match(delayed, /00:01:03\.000 --> 00:01:06\.250/);

  const advanced = shiftVttTimestamps(sample, -1000);
  assert.match(advanced, /00:00:00\.000 --> 00:00:01\.000 align:center/);
  assert.match(advanced, /00:01:01\.500 --> 00:01:04\.750/);

  assert.equal(shiftVttTimestamps(sample, 0), sample);
});

test('formatSubtitleOffsetMs and formatFileSize format display labels cleanly', () => {
  assert.equal(formatSubtitleOffsetMs(0), '0ms');
  assert.equal(formatSubtitleOffsetMs(250), '+250ms');
  assert.equal(formatSubtitleOffsetMs(-500), '-500ms');
  assert.equal(formatFileSize(0), '');
  assert.equal(formatFileSize(1536), '1.5 KB');
  assert.equal(formatFileSize(2 * 1024 * 1024 * 1024), '2.0 GB');
});

test('applyVttBottomOffset lifts default cues without overwriting explicit line settings', () => {
  const sample = [
    'WEBVTT',
    '',
    '00:00:01.000 --> 00:00:03.000',
    'Default cue',
    '',
    '00:00:04.000 --> 00:00:06.000 align:center',
    'Centered cue',
    '',
    '00:00:07.000 --> 00:00:09.000 line:10% align:center',
    'Top sign cue',
    '',
  ].join('\n');

  assert.equal(applyVttBottomOffset(sample, 0), sample);

  const lifted = applyVttBottomOffset(sample, 8);
  assert.match(lifted, /00:00:01\.000 --> 00:00:03\.000 line:88%/);
  assert.match(lifted, /00:00:04\.000 --> 00:00:06\.000 align:center line:88%/);
  assert.match(lifted, /00:00:07\.000 --> 00:00:09\.000 line:10% align:center/);
  assert.doesNotMatch(lifted, /line:10%.*line:88%/);

  const maxClamped = applyVttBottomOffset(sample, 99);
  assert.match(maxClamped, /00:00:01\.000 --> 00:00:03\.000 line:80%/);

  const shiftedAndLifted = applyVttBottomOffset(shiftVttTimestamps(sample, 500), 4);
  assert.match(shiftedAndLifted, /00:00:01\.500 --> 00:00:03\.500 line:92%/);
});

test('loadLocalPlaybackPrefs and saveLocalPlaybackPrefs persist and clamp UI playback prefs', () => {
  const map = new Map<string, string>();
  const storage = {
    getItem: (k: string) => map.get(k) ?? null,
    setItem: (k: string, v: string) => {
      map.set(k, v);
    },
  };

  assert.deepEqual(loadLocalPlaybackPrefs(storage), DEFAULT_LOCAL_PLAYBACK_PREFS);

  const saved = saveLocalPlaybackPrefs(
    { volume: 0.65, muted: true, playbackRate: 1.5, qualityCap: 'rung:1080p-8m' },
    storage,
  );
  assert.deepEqual(saved, {
    volume: 0.65,
    muted: true,
    playbackRate: 1.5,
    qualityCap: 'rung:1080p-8m',
  });
  assert.deepEqual(loadLocalPlaybackPrefs(storage), saved);

  // Partial patch preserves existing fields and clamps invalid numbers.
  const patched = saveLocalPlaybackPrefs({ volume: 3.5, playbackRate: 0.1 }, storage);
  assert.deepEqual(patched, {
    volume: 1,
    muted: true,
    playbackRate: 0.5,
    qualityCap: 'rung:1080p-8m',
  });

  // Malformed JSON falls back safely to defaults.
  map.set('goby.player.local.prefs.v1', '{not-json');
  assert.deepEqual(loadLocalPlaybackPrefs(storage), DEFAULT_LOCAL_PLAYBACK_PREFS);
});


test('parallel buffering is opt-in and bounded on save and reload', () => {
  assert.equal(parseUserPrefs({}).parallel_downloads, 1);
  assert.equal(parseUserPrefs({ parallel_downloads: 99 }).parallel_downloads, 4);
  assert.equal(parseUserPrefs({ parallel_downloads: -1 }).parallel_downloads, 1);
  assert.equal(parseUserPrefs(toUiPrefsPatch({ parallel_downloads: 3 })).parallel_downloads, 3);
});

test('local playback prefs are isolated per userId and clearLegacyLocalPlaybackPrefs removes legacy unscoped key', () => {
  const map = new Map<string, string>();
  const storage = {
    getItem: (k: string) => map.get(k) ?? null,
    setItem: (k: string, v: string) => {
      map.set(k, v);
    },
    removeItem: (k: string) => {
      map.delete(k);
    },
  };
  map.set('goby.player.local.prefs.v1', JSON.stringify({ volume: 0.25 }));

  try {
    setActivePreferenceUserId(10);
    saveLocalPlaybackPrefs({ volume: 0.4, playbackRate: 1.25 }, storage);
    assert.equal(loadLocalPlaybackPrefs(storage).volume, 0.4);
    assert.equal(map.has('goby.player.local.prefs.v1:10'), true);

    setActivePreferenceUserId(20);
    assert.deepEqual(loadLocalPlaybackPrefs(storage), DEFAULT_LOCAL_PLAYBACK_PREFS);
    saveLocalPlaybackPrefs({ volume: 0.9, muted: true }, storage);

    setActivePreferenceUserId(10);
    assert.equal(loadLocalPlaybackPrefs(storage).volume, 0.4);
    assert.equal(loadLocalPlaybackPrefs(storage).muted, false);

    clearLegacyLocalPlaybackPrefs(storage);
    assert.equal(map.has('goby.player.local.prefs.v1'), false);
    assert.equal(map.has('goby.player.local.prefs.v1:10'), true);
    assert.equal(map.has('goby.player.local.prefs.v1:20'), true);
  } finally {
    setActivePreferenceUserId(null);
  }
});

