// Subtitle codec classification and lightweight SRT -> WebVTT conversion.

export function isAssCodec(codec: string | undefined): boolean {
  const c = (codec ?? '').trim().toLowerCase();
  return c === 'ass' || c === 'ssa';
}

export function isVttOrSrtCodec(codec: string | undefined): boolean {
  const c = (codec ?? '').trim().toLowerCase();
  return c === 'vtt' || c === 'webvtt' || c === 'srt' || c === 'subrip' || c === 'text';
}

export function isPgsCodec(codec: string | undefined): boolean {
  const c = (codec ?? '').trim().toLowerCase();
  return c === 'pgs' || c === 'pgssub' || c === 'hdmv_pgs_subtitle' || c === 'sup';
}

export function isVobSubCodec(codec: string | undefined): boolean {
  const c = (codec ?? '').trim().toLowerCase();
  return c === 'vobsub' || c === 'dvdsub' || c === 'dvd_subtitle';
}

export function srtToWebVtt(raw: string): string {
  const withoutBom = raw.charCodeAt(0) === 0xfeff ? raw.slice(1) : raw;
  const normalized = withoutBom.replace(/\r\n?/g, '\n').trim();
  if (!normalized) {
    return 'WEBVTT\n\n';
  }
  if (/^WEBVTT(?:\s|$)/i.test(normalized)) {
    return `${normalized}\n`;
  }
  const converted = normalized.replace(
    /^(\d{1,2}):(\d{2}):(\d{2}),(\d{1,3})\s*-->\s*(\d{1,2}):(\d{2}):(\d{2}),(\d{1,3})(.*)$/gm,
    (
      _full,
      h1: string,
      m1: string,
      s1: string,
      ms1: string,
      h2: string,
      m2: string,
      s2: string,
      ms2: string,
      rest: string,
    ) =>
      `${h1.padStart(2, '0')}:${m1}:${s1}.${ms1.padEnd(3, '0')} --> ${h2.padStart(2, '0')}:${m2}:${s2}.${ms2.padEnd(3, '0')}${rest}`,
  );
  return `WEBVTT\n\n${converted}\n`;
}

function parseVttTimestampMs(ts: string): number {
  const parts = ts.split(':');
  let hours = 0;
  let mins = 0;
  let secPart = '';
  if (parts.length === 3) {
    hours = Number.parseInt(parts[0]!, 10);
    mins = Number.parseInt(parts[1]!, 10);
    secPart = parts[2]!;
  } else {
    mins = Number.parseInt(parts[0]!, 10);
    secPart = parts[1]!;
  }
  const [secStr, msStr] = secPart.split('.');
  const secs = Number.parseInt(secStr ?? '0', 10);
  const ms = Number.parseInt((msStr ?? '0').padEnd(3, '0').slice(0, 3), 10);
  return ((hours * 60 + mins) * 60 + secs) * 1000 + ms;
}

function formatVttTimestampMs(totalMs: number): string {
  const clamped = Math.max(0, Math.round(totalMs));
  const hours = Math.floor(clamped / 3_600_000);
  const remAfterHours = clamped % 3_600_000;
  const mins = Math.floor(remAfterHours / 60_000);
  const remAfterMins = remAfterHours % 60_000;
  const secs = Math.floor(remAfterMins / 1000);
  const ms = remAfterMins % 1000;
  return (
    `${String(hours).padStart(2, '0')}:` +
    `${String(mins).padStart(2, '0')}:` +
    `${String(secs).padStart(2, '0')}.` +
    `${String(ms).padStart(3, '0')}`
  );
}

/**
 * Shifts all WebVTT cue start/end timestamps by offsetMs.
 * Positive offsetMs delays subtitles (they appear later); negative advances them.
 * Shifted timestamps are clamped at 00:00:00.000.
 */
export function shiftVttTimestamps(vtt: string, offsetMs: number): string {
  if (!Number.isFinite(offsetMs) || Math.round(offsetMs) === 0) {
    return vtt;
  }
  const delta = Math.round(offsetMs);
  return vtt.replace(
    /^((?:\d{1,}:)?\d{2}:\d{2}\.\d{1,3})(\s*-->\s*)((?:\d{1,}:)?\d{2}:\d{2}\.\d{1,3})(.*)$/gm,
    (_full, startTs: string, arrow: string, endTs: string, rest: string) => {
      const nextStart = Math.max(0, parseVttTimestampMs(startTs) + delta);
      const nextEnd = Math.max(nextStart + 1, parseVttTimestampMs(endTs) + delta);
      return `${formatVttTimestampMs(nextStart)}${arrow}${formatVttTimestampMs(nextEnd)}${rest}`;
    },
  );
}

/**
 * Applies a vertical bottom-lift offset (0..16%) to WebVTT cues that do not
 * already declare an explicit `line:` cue setting.
 * Offset 0 leaves cues at the browser's default bottom baseline; positive values
 * lift cues upward by setting `line:(96 - offset)%`.
 */
export function applyVttBottomOffset(vtt: string, bottomOffsetPct: number): string {
  if (!Number.isFinite(bottomOffsetPct)) {
    return vtt;
  }
  const clamped = Math.round(Math.min(16, Math.max(0, bottomOffsetPct)));
  if (clamped <= 0) {
    return vtt;
  }
  const linePct = Math.max(50, Math.min(96, 96 - clamped));
  return vtt.replace(
    /^((?:\d{2,}:)?\d{2}:\d{2}\.\d{3}\s*-->\s*(?:\d{2,}:)?\d{2}:\d{2}\.\d{3})(.*)$/gm,
    (_full, timing: string, rest: string) => {
      if (/(?:^|\s)line:/i.test(rest)) {
        return `${timing}${rest}`;
      }
      const trimmedRest = rest.trimEnd();
      return `${timing}${trimmedRest} line:${linePct}%`;
    },
  );
}

export function resolveAssFontUrls(
  fontUrls: readonly string[] | undefined,
  resolveUrl: (rawUrl: string) => string,
): string[] {
  if (!fontUrls || fontUrls.length === 0) {
    return [];
  }
  const seen = new Set<string>();
  const resolved: string[] = [];
  for (const rawUrl of fontUrls) {
    if (!rawUrl || !rawUrl.trim()) {
      continue;
    }
    try {
      const next = resolveUrl(rawUrl);
      if (next && !seen.has(next)) {
        seen.add(next);
        resolved.push(next);
      }
    } catch {
      // Ignore malformed or untrusted font URLs; fallback font remains available.
    }
  }
  return resolved;
}
