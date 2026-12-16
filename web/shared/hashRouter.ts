// Shared hash-routing helpers for Goby web frontends.

export interface ParsedHashLocation {
  /** Normalized path without leading/trailing slashes (e.g. "metadata/42"). */
  readonly path: string;
  /** Non-empty slash-separated path segments. */
  readonly segments: readonly string[];
  /** Raw query string without leading "?". */
  readonly query: string;
  /** Parsed URLSearchParams for the hash query string. */
  readonly params: URLSearchParams;
}

/**
 * Strictly parses a positive safe integer ID from a route segment or query parameter.
 * Rejects non-digit suffixes, zero, negative numbers, and unsafe integers.
 */
export function parsePositiveId(raw: string | number | null | undefined): number | null {
  if (typeof raw === 'number') {
    return Number.isSafeInteger(raw) && raw > 0 ? raw : null;
  }
  if (typeof raw !== 'string') {
    return null;
  }
  const trimmed = raw.trim();
  if (!/^\d+$/.test(trimmed)) {
    return null;
  }
  const parsed = Number.parseInt(trimmed, 10);
  return Number.isSafeInteger(parsed) && parsed > 0 ? parsed : null;
}

/**
 * Splits a browser location hash (e.g. "#/diagnostics?category=probe_failed")
 * into normalized path segments and query parameters.
 */
export function parseHashLocation(hash: string): ParsedHashLocation {
  const withoutHash = hash.replace(/^#/, '');
  const queryIdx = withoutHash.indexOf('?');
  const rawPath = queryIdx >= 0 ? withoutHash.slice(0, queryIdx) : withoutHash;
  const query = queryIdx >= 0 ? withoutHash.slice(queryIdx + 1) : '';
  const path = rawPath.replace(/^\/+|\/+$/g, '');
  const segments = path ? path.split('/').filter(Boolean) : [];
  return {
    path,
    segments,
    query,
    params: new URLSearchParams(query),
  };
}

/**
 * Updates `window.location.hash` either by pushing a history entry or replacing
 * the current entry without triggering a duplicate navigation when unchanged.
 */
export function setLocationHash(targetHash: string, mode: 'push' | 'replace' = 'push'): void {
  if (typeof window === 'undefined' || window.location.hash === targetHash) {
    return;
  }
  if (mode === 'replace') {
    window.history.replaceState(window.history.state, '', targetHash);
  } else {
    window.location.hash = targetHash;
  }
}
