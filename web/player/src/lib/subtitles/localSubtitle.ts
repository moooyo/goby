// Pure parser for user-dropped / file-picked temporary local subtitle files (.srt, .vtt, .ass, .ssa).

import { srtToWebVtt } from './vtt.ts';

export const MAX_LOCAL_SUBTITLE_BYTES = 16 * 1024 * 1024; // 16 MiB safety cap

export interface LocalSubtitleTrack {
  readonly id: string;
  readonly filename: string;
  readonly label: string;
  readonly codec: 'ass' | 'vtt';
  readonly content: string;
}

export function detectLocalSubtitleExtension(filename: string): '.srt' | '.vtt' | '.ass' | '.ssa' | null {
  const trimmed = filename.trim().toLowerCase();
  if (trimmed.endsWith('.srt')) return '.srt';
  if (trimmed.endsWith('.vtt')) return '.vtt';
  if (trimmed.endsWith('.ass')) return '.ass';
  if (trimmed.endsWith('.ssa')) return '.ssa';
  return null;
}

export function parseLocalSubtitleText(
  filename: string,
  rawText: string,
  byteLength?: number,
): LocalSubtitleTrack {
  const ext = detectLocalSubtitleExtension(filename);
  if (!ext) {
    throw new Error('Unsupported subtitle format. Drop a .srt, .vtt, .ass, or .ssa file.');
  }
  const actualBytes = byteLength ?? rawText.length;
  if (actualBytes <= 0) {
    throw new Error('Subtitle file is empty.');
  }
  if (actualBytes > MAX_LOCAL_SUBTITLE_BYTES) {
    throw new Error('Subtitle file exceeds the 16 MiB size limit.');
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
    };
  }

  if (ext === '.srt') {
    return {
      id,
      filename,
      label,
      codec: 'vtt',
      content: srtToWebVtt(cleaned),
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
  };
}
