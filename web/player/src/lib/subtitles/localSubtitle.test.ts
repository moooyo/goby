import assert from 'node:assert/strict';
import test from 'node:test';
import {
  decodeSubtitleBytes,
  detectLocalSubtitleExtension,
  MAX_LOCAL_PGS_BYTES,
  MAX_LOCAL_SUBTITLE_BYTES,
  parseLocalSubtitleBytes,
  parseLocalSubtitleText,
  validateLocalSubtitleFile,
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

test('validateLocalSubtitleFile supports .sup PGS and enforces size caps before reading', () => {
  assert.equal(detectLocalSubtitleExtension('Movie.SUP'), '.sup');
  assert.equal(validateLocalSubtitleFile('Movie.sup', 32 * 1024 * 1024), '.sup');
  assert.throws(() => validateLocalSubtitleFile('Huge.sup', MAX_LOCAL_PGS_BYTES + 1), /64 MiB/);
  assert.throws(() => validateLocalSubtitleFile('video.mp4', 100), /Unsupported subtitle format/);
});

test('decodeSubtitleBytes and parseLocalSubtitleBytes auto-detect UTF-16LE BOM and GB18030 Chinese SRT', () => {
  // UTF-16LE with BOM: "1\n0:00:01,00 --> 0:00:02,500\nHi\n"
  const utf16Text = '1\n0:00:01,00 --> 0:00:02,500\nHi\n';
  const utf16Buf = new Uint8Array(2 + utf16Text.length * 2);
  utf16Buf[0] = 0xff;
  utf16Buf[1] = 0xfe;
  for (let i = 0; i < utf16Text.length; i += 1) {
    const code = utf16Text.charCodeAt(i);
    utf16Buf[2 + i * 2] = code & 0xff;
    utf16Buf[2 + i * 2 + 1] = (code >>> 8) & 0xff;
  }
  const parsedUtf16 = parseLocalSubtitleBytes('utf16.srt', utf16Buf);
  assert.equal(parsedUtf16.encoding, 'utf-16le');
  assert.ok(parsedUtf16.content.includes('00:00:01.000 --> 00:00:02.500'));
  assert.ok(parsedUtf16.content.includes('Hi'));

  // GB18030 bytes for "你好": 0xC4 0xE3 0xBA 0xC3 (invalid UTF-8)
  const gbBytes = new Uint8Array([0xc4, 0xe3, 0xba, 0xc3]);
  const decodedGb = decodeSubtitleBytes(gbBytes);
  assert.equal(decodedGb.encoding, 'gb18030');
  assert.equal(decodedGb.text, '你好');
});
