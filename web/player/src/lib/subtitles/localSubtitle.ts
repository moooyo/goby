// Pure parser & encoding detector for user-dropped / file-picked temporary local
// subtitle files (.srt, .vtt, .ass, .ssa, .sup).

import { srtToWebVtt } from './vtt.ts';

export const MAX_LOCAL_SUBTITLE_BYTES = 16 * 1024 * 1024; // 16 MiB safety cap for text subtitles
export const MAX_LOCAL_PGS_BYTES = 64 * 1024 * 1024; // 64 MiB safety cap for Blu-ray .sup

export type LocalSubtitleExtension = '.srt' | '.vtt' | '.ass' | '.ssa' | '.sup';

export interface LocalSubtitleTrack {
  readonly id: string;
  readonly filename: string;
  readonly label: string;
  readonly codec: 'ass' | 'vtt' | 'pgs';
  readonly content: string;
  readonly objectUrl?: string;
  readonly encoding?: string;
}

export function detectLocalSubtitleExtension(filename: string): LocalSubtitleExtension | null {
  const trimmed = filename.trim().toLowerCase();
  if (trimmed.endsWith('.srt')) return '.srt';
  if (trimmed.endsWith('.vtt')) return '.vtt';
  if (trimmed.endsWith('.ass')) return '.ass';
  if (trimmed.endsWith('.ssa')) return '.ssa';
  if (trimmed.endsWith('.sup')) return '.sup';
  return null;
}

/**
 * Validates file extension and byte size BEFORE reading file content into RAM.
 */
export function validateLocalSubtitleFile(filename: string, byteLength: number): LocalSubtitleExtension {
  const ext = detectLocalSubtitleExtension(filename);
  if (!ext) {
    throw new Error('Unsupported subtitle format. Drop a .srt, .vtt, .ass, .ssa, or .sup file.');
  }
  if (byteLength <= 0) {
    throw new Error('Subtitle file is empty.');
  }
  const cap = ext === '.sup' ? MAX_LOCAL_PGS_BYTES : MAX_LOCAL_SUBTITLE_BYTES;
  if (byteLength > cap) {
    const capMiB = Math.round(cap / (1024 * 1024));
    throw new Error(`Subtitle file exceeds the ${capMiB} MiB size limit.`);
  }
  return ext;
}

function countReplacementChars(text: string): number {
  let count = 0;
  for (let i = 0; i < text.length; i += 1) {
    if (text.charCodeAt(i) === 0xfffd) count += 1;
  }
  return count;
}

/**
 * Decodes raw subtitle bytes with BOM sniffing and multi-encoding fallback
 * (UTF-8 -> UTF-16LE/BE -> GB18030 -> Big5 -> Shift-JIS -> Windows-1252) so
 * non-UTF-8 CJK and legacy European subtitle files do not render as mojibake.
 */
export function decodeSubtitleBytes(bytes: Uint8Array): { text: string; encoding: string } {
  if (bytes.byteLength >= 3 && bytes[0] === 0xef && bytes[1] === 0xbb && bytes[2] === 0xbf) {
    return {
      text: new TextDecoder('utf-8').decode(bytes.subarray(3)),
      encoding: 'utf-8',
    };
  }
  if (bytes.byteLength >= 2 && bytes[0] === 0xff && bytes[1] === 0xfe) {
    return {
      text: new TextDecoder('utf-16le').decode(bytes.subarray(2)),
      encoding: 'utf-16le',
    };
  }
  if (bytes.byteLength >= 2 && bytes[0] === 0xfe && bytes[1] === 0xff) {
    return {
      text: new TextDecoder('utf-16be').decode(bytes.subarray(2)),
      encoding: 'utf-16be',
    };
  }

  try {
    const strictUtf8 = new TextDecoder('utf-8', { fatal: true }).decode(bytes);
    return { text: strictUtf8, encoding: 'utf-8' };
  } catch {
    // Fall through to legacy single-/multi-byte encodings.
  }

  const fallbacks = ['gb18030', 'big5', 'shift_jis', 'windows-1252'] as const;
  let bestText = '';
  let bestEncoding = 'utf-8';
  let bestReplacements = Number.POSITIVE_INFINITY;

  for (const enc of fallbacks) {
    try {
      const decoded = new TextDecoder(enc, { fatal: true }).decode(bytes);
      return { text: decoded, encoding: enc };
    } catch {
      try {
        const lossy = new TextDecoder(enc).decode(bytes);
        const bad = countReplacementChars(lossy);
        if (bad < bestReplacements) {
          bestReplacements = bad;
          bestText = lossy;
          bestEncoding = enc;
        }
      } catch {
        // Decoder label unsupported in this runtime.
      }
    }
  }

  if (bestReplacements < Number.POSITIVE_INFINITY) {
    return { text: bestText, encoding: bestEncoding };
  }
  return { text: new TextDecoder('utf-8').decode(bytes), encoding: 'utf-8' };
}

export function parseLocalSubtitleText(
  filename: string,
  rawText: string,
  byteLength?: number,
  encoding?: string,
): LocalSubtitleTrack {
  const actualBytes = byteLength ?? rawText.length;
  const ext = validateLocalSubtitleFile(filename, actualBytes);
  if (ext === '.sup') {
    throw new Error('PGS .sup subtitles are binary; use object URL loading.');
  }

  // Strip UTF-8 BOM and normalize line endings.
  const cleaned = rawText.replace(/^﻿/, '').replace(/\r\n?/g, '\n');
  const label = filename.replace(/\.[^.]+$/, '') || filename;
  const id = `local:${filename}:${Date.now()}`;

  if (ext === '.ass' || ext === '.ssa') {
    return {
      id,
      filename,
      label,
      codec: 'ass',
      content: cleaned,
      encoding,
    };
  }

  if (ext === '.srt') {
    return {
      id,
      filename,
      label,
      codec: 'vtt',
      content: srtToWebVtt(cleaned),
      encoding,
    };
  }

  // .vtt
  const vttContent = cleaned.trimStart().startsWith('WEBVTT')
    ? cleaned
    : `WEBVTT\n\n${cleaned}`;
  return {
    id,
    filename,
    label,
    codec: 'vtt',
    content: vttContent,
    encoding,
  };
}

export function parseLocalSubtitleBytes(filename: string, bytes: Uint8Array): LocalSubtitleTrack {
  validateLocalSubtitleFile(filename, bytes.byteLength);
  const { text, encoding } = decodeSubtitleBytes(bytes);
  return parseLocalSubtitleText(filename, text, bytes.byteLength, encoding);
}
