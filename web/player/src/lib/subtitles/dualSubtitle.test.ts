import assert from 'node:assert/strict';
import test from 'node:test';
import type { PlaybackSubtitleTrack } from '../api.ts';
import {
  findActiveVttCues,
  listSecondarySubtitleCandidates,
  parseWebVttCues,
} from './dualSubtitle.ts';

test('parseWebVttCues parses SRT and VTT cues, strips markup safely, and finds active cues with offset', () => {
  const srt = `1
00:00:01,000 --> 00:00:03,500
<i>Hello</i> &amp; world

2
00:00:02,000 --> 00:00:04,000
Second line
`;
  const cues = parseWebVttCues(srt);
  assert.equal(cues.length, 2);
  assert.deepEqual(cues[0], { startMs: 1000, endMs: 3500, text: 'Hello & world' });
  assert.deepEqual(cues[1], { startMs: 2000, endMs: 4000, text: 'Second line' });

  assert.deepEqual(findActiveVttCues(cues, 1500, 0), ['Hello & world']);
  assert.deepEqual(findActiveVttCues(cues, 2500, 0), ['Hello & world', 'Second line']);
  assert.deepEqual(findActiveVttCues(cues, 5000, 0), []);
  // +500ms offset shifts cues later by 500ms -> at 1200ms (1200 - 500 = 700ms) cue 1 hasn't started yet.
  assert.deepEqual(findActiveVttCues(cues, 1200, 500), []);
  assert.deepEqual(findActiveVttCues(cues, 1600, 500), ['Hello & world']);
});

test('listSecondarySubtitleCandidates returns only text tracks with URLs excluding the primary track', () => {
  const tracks: PlaybackSubtitleTrack[] = [
    { index: 1, codec: 'ass', language: 'zh', title: 'ZH ASS', is_default: true, is_forced: false, is_external: false, url: '/sub/1' },
    { index: 2, codec: 'srt', language: 'en', title: 'EN SRT', is_default: false, is_forced: false, is_external: true, url: '/sub/2' },
    { index: 3, codec: 'vtt', language: 'ja', title: 'JA VTT', is_default: false, is_forced: false, is_external: true, url: '/sub/3' },
    { index: 4, codec: 'pgs', language: 'en', title: 'EN PGS', is_default: false, is_forced: false, is_external: false, url: '/sub/4' },
  ];
  const cands = listSecondarySubtitleCandidates(tracks, 2);
  assert.deepEqual(
    cands.map((t) => t.index),
    [3],
  );
});

test('parseWebVttCues drops ruby furigana annotations cleanly and binary-searches overlapping cues', () => {
  const vtt = `WEBVTT

00:00:01.000 --> 00:00:10.000
<ruby>漢字<rp>(</rp><rt>かんじ</rt><rp>)</rp></ruby>テスト

00:00:02.000 --> 00:00:04.000
Nested short cue

00:00:05.000 --> 00:00:07.000
Second nested cue
`;
  const cues = parseWebVttCues(vtt);
  assert.equal(cues[0]!.text, '漢字テスト');
  // At 4.5s, nested cue [2s..4s] has ended, but enclosing cue [1s..10s] must still be active!
  assert.deepEqual(findActiveVttCues(cues, 4500), ['漢字テスト']);
  assert.deepEqual(findActiveVttCues(cues, 6000), ['漢字テスト', 'Second nested cue']);
});
