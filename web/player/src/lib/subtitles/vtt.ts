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
    /^(\d{2}:\d{2}:\d{2}),(\d{3})\s*-->\s*(\d{2}:\d{2}:\d{2}),(\d{3})(.*)$/gm,
    '$1.$2 --> $3.$4$5',
  );
  return `WEBVTT\n\n${converted}\n`;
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
