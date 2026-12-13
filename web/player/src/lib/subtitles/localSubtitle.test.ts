import assert from 'node:assert/strict';
import test from 'node:test';
import {
  detectLocalSubtitleExtension,
  MAX_LOCAL_SUBTITLE_BYTES,
  parseLocalSubtitleText,
} from './localSubtitle.ts';

test('parseLocalSubtitleText converts .srt with BOM to WebVTT and keeps .ass/.vtt intact', () => {
  assert.equal(detectLocalSubtitleExtension('Movie.zh.SRT'), '.srt');
  assert.equal(detectLocalSubtitleExtension('Anime.ASS'), '.ass');
  assert.equal(detectLocalSubtitleExtension('notes.txt'), null);

  const srt = parseLocalSubtitleText(
    'Movie.zh.srt',
    '﻿1\r\n00:00:01,000 --> 00:00:03,500\r\n你好世界\r\n',
  );
  assert.equal(srt.codec, 'vtt');
  assert.equal(srt.label, 'Movie.zh');
  assert.ok(srt.content.startsWith('WEBVTT'));
  assert.ok(srt.content.includes('00:00:01.000 --> 00:00:03.500'));
  assert.ok(srt.content.includes('你好世界'));

  const ass = parseLocalSubtitleText('Ep01.ass', '[Script Info]\nTitle: Anime\n');
  assert.equal(ass.codec, 'ass');
  assert.ok(ass.content.includes('[Script Info]'));

  const vtt = parseLocalSubtitleText('Ep01.vtt', '00:00:01.000 --> 00:00:02.000\nHi\n');
  assert.equal(vtt.codec, 'vtt');
  assert.ok(vtt.content.startsWith('WEBVTT'));
});

test('parseLocalSubtitleText rejects unsupported extensions, empty files, and oversized files', () => {
  assert.throws(() => parseLocalSubtitleText('video.mkv', 'abc'), /Unsupported subtitle format/);
  assert.throws(() => parseLocalSubtitleText('empty.srt', '', 0), /empty/);
  assert.throws(
    () => parseLocalSubtitleText('huge.ass', 'a', MAX_LOCAL_SUBTITLE_BYTES + 1),
    /16 MiB/,
  );
});
