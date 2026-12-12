import assert from 'node:assert/strict';
import test from 'node:test';
import {
  DEFAULT_USER_PREFS,
  formatFileSize,
  formatSubtitleOffsetMs,
  matchPreferredTrackIndex,
  parseUserPrefs,
  toUiPrefsPatch,
} from './preferences.ts';
import { shiftVttTimestamps } from './subtitles/vtt.ts';

test('parseUserPrefs normalizes and clamps user ui_prefs safely', () => {
  assert.deepEqual(parseUserPrefs(undefined), DEFAULT_USER_PREFS);
  const parsed = parseUserPrefs({
    preferred_audio_lang: ' JPN ',
    preferred_sub_lang: 'ZHO',
    auto_play_next: false,
    auto_skip_intro: true,
    auto_skip_credits: true,
    subtitle_font_scale: 9.5,
    subtitle_bg_opacity: -0.5,
    subtitle_bottom_offset: 99,
  });
  assert.deepEqual(parsed, {
    preferred_audio_lang: 'jpn',
    preferred_sub_lang: 'zho',
    auto_play_next: false,
    auto_skip_intro: true,
    auto_skip_credits: true,
    subtitle_font_scale: 1.75,
    subtitle_bg_opacity: 0,
    subtitle_bottom_offset: 16,
  });

  const patch = toUiPrefsPatch({
    preferred_audio_lang: 'ENG',
    subtitle_font_scale: 1.256,
    subtitle_bg_opacity: 0.5,
  });
  assert.deepEqual(patch, {
    preferred_audio_lang: 'eng',
    subtitle_font_scale: 1.26,
    subtitle_bg_opacity: 0.5,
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
