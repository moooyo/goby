// Pure subtitle source resolution and lazy SubtitleAdapter factory.
// ASS, PGS, and VobSub adapters are loaded via dynamic import() so Direct Play
// and WebVTT sessions never pull JASSUB, PGS, or VobSub chunks into PlayerPage.

import type { JassubRuntimeBundle } from '../ass/jassubRuntime.ts';
import {
  canRenderClientPGS,
  canRenderClientVobSub,
} from '../subtitleCapabilities.ts';
import {
  isAssCodec,
  isPgsCodec,
  isVobSubCodec,
  isVttOrSrtCodec,
  resolveAssFontUrls,
} from '../vtt.ts';
import type { AssSubtitleAdapterDeps } from './assAdapter.ts';
import type { PgsRendererLike, PgsSubtitleAdapterDeps } from './pgsAdapter.ts';
import {
  isTransientSubtitleFetchError,
  type AssSubtitleSource,
  type PgsSubtitleSource,
  type ResolvedSubtitleSource,
  type SubtitleAdapter,
  type SubtitleAdapterKind,
  type SubtitleAdapterMountContext,
  type SubtitleAdapterUpdateState,
  type SubtitleSelectionInput,
  type SubtitleSessionLike,
  type SubtitleTrackLike,
  type VobSubSubtitleSource,
  type VttSubtitleSource,
} from './types.ts';
import type { VobSubRendererLike, VobSubSubtitleAdapterDeps } from './vobsubAdapter.ts';
import { VttSubtitleAdapter, type VttSubtitleAdapterDeps } from './vttAdapter.ts';

export { VttSubtitleAdapter, isTransientSubtitleFetchError };

export type {
  AssSubtitleAdapterDeps,
  AssSubtitleSource,
  PgsRendererLike,
  PgsSubtitleAdapterDeps,
  PgsSubtitleSource,
  ResolvedSubtitleSource,
  SubtitleAdapter,
  SubtitleAdapterKind,
  SubtitleAdapterMountContext,
  SubtitleAdapterUpdateState,
  SubtitleSelectionInput,
  SubtitleSessionLike,
  SubtitleTrackLike,
  VobSubRendererLike,
  VobSubSubtitleAdapterDeps,
  VobSubSubtitleSource,
  VttSubtitleAdapterDeps,
  VttSubtitleSource,
};

export interface CreateSubtitleAdapterDeps {
  readonly loadAssRuntime?: () => Promise<JassubRuntimeBundle>;
  readonly resolveMediaUrl?: (rawUrl: string) => string;
  readonly vtt?: VttSubtitleAdapterDeps;
  readonly ass?: Omit<AssSubtitleAdapterDeps, 'loadRuntime'>;
  readonly pgs?: PgsSubtitleAdapterDeps;
  readonly vobsub?: VobSubSubtitleAdapterDeps;
}

/**
 * Purely resolves the active subtitle track (local dropped file or server session track)
 * into a concrete ResolvedSubtitleSource, respecting burn-in delivery, URL validation,
 * and client rendering capability checks.
 */
export function resolveSubtitleSource(
  input: SubtitleSelectionInput,
): ResolvedSubtitleSource | null {
  const {
    session,
    selectedSubIdx,
    localSubtitle,
    resolveMediaUrl,
    canRenderPgs = canRenderClientPGS,
    canRenderVobSub = canRenderClientVobSub,
  } = input;

  if (localSubtitle) {
    if (localSubtitle.codec === 'pgs') {
      if (!localSubtitle.objectUrl) return null;
      return {
        kind: 'pgs',
        origin: 'local',
        url: localSubtitle.objectUrl,
      };
    }
    if (localSubtitle.codec === 'ass') {
      return {
        kind: 'ass',
        origin: 'local',
        content: localSubtitle.content,
        fontUrls: resolveAssFontUrls(session?.font_urls, resolveMediaUrl),
      };
    }
    return {
      kind: 'vtt',
      origin: 'local',
      rawVtt: localSubtitle.content,
    };
  }

  if (!session || selectedSubIdx < 0) {
    return null;
  }

  const track = session.subtitle_tracks.find((t) => t.index === selectedSubIdx);
  if (!track || (!track.url && !track.manifest_url) || session.subtitle_delivery === 'burn_in') {
    return null;
  }

  let resolvedSubUrl = '';
  if (track.url) {
    try {
      resolvedSubUrl = resolveMediaUrl(track.url);
    } catch {
      resolvedSubUrl = '';
    }
  }

  let resolvedManifestUrl: string | undefined;
  if (track.manifest_url) {
    try {
      resolvedManifestUrl = resolveMediaUrl(track.manifest_url);
    } catch {
      resolvedManifestUrl = undefined;
    }
  }

  if (!resolvedSubUrl && !resolvedManifestUrl) {
    return null;
  }

  if (isAssCodec(track.codec)) {
    const rawFontUrls =
      track.font_urls && track.font_urls.length > 0 ? track.font_urls : session.font_urls;
    return {
      kind: 'ass',
      origin: 'server',
      url: resolvedSubUrl,
      fontUrls: resolveAssFontUrls(rawFontUrls, resolveMediaUrl),
    };
  }

  if (isPgsCodec(track.codec)) {
    if (!canRenderPgs()) return null;
    return {
      kind: 'pgs',
      origin: 'server',
      url: resolvedSubUrl,
      manifestUrl: resolvedManifestUrl,
    };
  }

  if (isVobSubCodec(track.codec)) {
    if (!resolvedSubUrl || !canRenderVobSub()) return null;
    return {
      kind: 'vobsub',
      origin: 'server',
      url: resolvedSubUrl,
    };
  }

  if (isVttOrSrtCodec(track.codec)) {
    return {
      kind: 'vtt',
      origin: 'server',
      url: resolvedSubUrl,
    };
  }

  return null;
}

export function normalizeStableSubtitleUrl(rawUrl: string): string {
  if (!rawUrl || rawUrl.startsWith('blob:')) return rawUrl;
  try {
    const parsed = new URL(rawUrl, 'http://goby.local');
    parsed.searchParams.delete('ticket');
    parsed.searchParams.delete('token');
    parsed.searchParams.sort();
    return `${parsed.origin}${parsed.pathname}${parsed.search}`;
  } catch {
    return rawUrl;
  }
}

/**
 * Computes a stable identity key for a resolved subtitle source that ignores
 * ephemeral signed-ticket query params and unrelated playback session fields
 * (such as audio track or video quality renegotiations). Used by
 * `useSubtitleRenderer` so renegotiations never tear down and recompile the
 * 2.1 MB JASSUB WASM runtime when the selected subtitle source is unchanged.
 */
export function getSubtitleSourceIdentityKey(source: ResolvedSubtitleSource | null): string {
  if (!source) return 'none';
  switch (source.kind) {
    case 'vtt':
      return source.origin === 'local'
        ? `vtt:local:${source.rawVtt}`
        : `vtt:server:${normalizeStableSubtitleUrl(source.url)}`;
    case 'ass': {
      const fontsKey = source.fontUrls.map(normalizeStableSubtitleUrl).join('\0');
      return source.origin === 'local'
        ? `ass:local:${source.content}\0${fontsKey}`
        : `ass:server:${normalizeStableSubtitleUrl(source.url)}\0${fontsKey}`;
    }
    case 'pgs':
      return source.origin === 'local'
        ? `pgs:local:${source.url}`
        : `pgs:server:${normalizeStableSubtitleUrl(source.url)}\0${normalizeStableSubtitleUrl(source.manifestUrl ?? '')}`;
    case 'vobsub':
      return `vobsub:server:${normalizeStableSubtitleUrl(source.url)}`;
  }
}

/**
 * Lazily loads and instantiates the concrete SubtitleAdapter for a resolved source.
 */
export async function createSubtitleAdapter(
  source: ResolvedSubtitleSource,
  deps: CreateSubtitleAdapterDeps = {},
): Promise<SubtitleAdapter> {
  switch (source.kind) {
    case 'vtt':
      return new VttSubtitleAdapter(source, deps.vtt);
    case 'ass': {
      const [{ AssSubtitleAdapter }, loadRuntime] = await Promise.all([
        import('./assAdapter.ts'),
        deps.loadAssRuntime
          ? Promise.resolve(deps.loadAssRuntime)
          : import('../ass/jassubRuntime.ts').then((m) => m.loadJassubRuntime),
      ]);
      return new AssSubtitleAdapter(source, {
        loadRuntime,
        ...deps.ass,
      });
    }
    case 'pgs': {
      const { PgsSubtitleAdapter } = await import('./pgsAdapter.ts');
      return new PgsSubtitleAdapter(source, {
        resolveWindowUrl: deps.resolveMediaUrl,
        ...deps.pgs,
      });
    }
    case 'vobsub': {
      const { VobSubSubtitleAdapter } = await import('./vobsubAdapter.ts');
      return new VobSubSubtitleAdapter(source, deps.vobsub);
    }
  }
}
