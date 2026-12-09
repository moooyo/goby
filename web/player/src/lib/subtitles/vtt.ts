// Subtitle codec classification and lightweight SRT -> WebVTT conversion.

export function isAssCodec(codec: string | undefined): boolean {
  const c = (codec ?? '').trim().toLowerCase();
  return c === 'ass' || c === 'ssa';
}

export function isVttOrSrtCodec(codec: string | undefined): boolean {
  const c = (codec ?? '').trim().toLowerCase();
  return c === 'vtt' || c === 'webvtt' || c === 'srt' || c === 'subrip' || c === 'text';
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
