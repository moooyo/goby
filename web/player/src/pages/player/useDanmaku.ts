import { useEffect, useMemo, useRef, useState } from 'react';
import {
  fetchDanmakuComments,
  searchDanmaku,
  type DanmakuCandidate,
  type DanmakuComment,
  type DanmakuSearchQuery,
  type DanmakuTarget,
} from '../../lib/danmaku/source.ts';

type Status = 'idle' | 'searching' | 'matching' | 'loading' | 'ready' | 'empty' | 'error';

interface DanmakuState {
  readonly status: Status;
  readonly candidates: readonly DanmakuCandidate[];
  readonly selected: DanmakuCandidate | null;
  readonly comments: readonly DanmakuComment[];
}

export interface DanmakuCounts {
  readonly total: number;
  readonly scroll: number;
  readonly top: number;
  readonly bottom: number;
}

interface DanmakuStateAndActions extends DanmakuState {
  readonly counts: DanmakuCounts;
  readonly enabled: boolean;
  readonly setEnabled: (enabled: boolean) => void;
  readonly search: (title: string, episodeNumber?: number) => void;
  readonly retry: () => void;
  readonly select: (episodeId: number) => void;
}

type Request =
  | { readonly kind: 'search'; readonly manual?: DanmakuSearchQuery }
  | { readonly kind: 'comments'; readonly selected: DanmakuCandidate; readonly candidates: readonly DanmakuCandidate[] };

interface ScopedRequest {
  readonly target: DanmakuTarget;
  readonly request: Request;
}

type CachedDanmakuEntry = ScopedRequest & { readonly state: DanmakuState };

const IDLE: DanmakuState = { status: 'idle', candidates: [], selected: null, comments: [] };
const SEARCH: Request = { kind: 'search' };

function pendingState(request: Request): DanmakuState {
  return request.kind === 'search'
    ? { ...IDLE, status: 'searching' }
    : { ...IDLE, status: 'loading', candidates: request.candidates, selected: request.selected };
}

function isCompletedDanmakuStatus(status: Status): boolean {
  return status === 'ready' || status === 'empty' || status === 'matching';
}

export function useDanmaku(
  target: DanmakuTarget | null,
  autoEnable = false,
): DanmakuStateAndActions {
  // Default off unless the user explicitly enabled local auto-enable consent in Settings.
  const [enabled, setEnabled] = useState(autoEnable);
  const [command, setCommand] = useState<ScopedRequest | null>(null);
  const [snapshot, setSnapshot] = useState<CachedDanmakuEntry | null>(null);
  const cacheRef = useRef<CachedDanmakuEntry | null>(null);
  const kind = target?.kind;
  const key = target?.key;
  const title = target?.title;
  const tmdbId = target?.tmdbId;
  const seasonNumber = target?.kind === 'episode' ? target.seasonNumber : undefined;
  const episodeNumber = target?.kind === 'episode' ? target.episodeNumber : undefined;
  // Keep target identity independent of `enabled` so toggling danmaku off/on
  // preserves fetched candidates, manual selections, and comments without re-fetching.
  const resolvedTarget = useMemo<DanmakuTarget | null>(() => {
    if (!kind || key === undefined || !title?.trim()) return null;
    return kind === 'episode'
      ? { key, kind, title, tmdbId, seasonNumber, episodeNumber }
      : { key, kind, title, tmdbId };
  }, [kind, key, title, tmdbId, seasonNumber, episodeNumber]);
  const request = command && command.target === resolvedTarget ? command.request : SEARCH;
  const matchesSnapshot = snapshot?.target === resolvedTarget && snapshot.request === request;
  // Immediately hide data when disabled or switching targets, while restoring cached state on re-enable.
  const state = !enabled || !resolvedTarget
    ? IDLE
    : matchesSnapshot
      ? snapshot.state
      : pendingState(request);

  useEffect(() => {
    if (!enabled || !resolvedTarget) return;
    const cached = cacheRef.current;
    if (
      cached &&
      cached.target === resolvedTarget &&
      cached.request === request &&
      isCompletedDanmakuStatus(cached.state.status)
    ) {
      return;
    }

    const controller = new AbortController();
    const { signal } = controller;
    let next = pendingState(request);
    if (cached && cached.target === resolvedTarget && cached.request === request) {
      // Transition out of a previous error snapshot when retrying via toggle.
      setSnapshot({ target: resolvedTarget, request, state: next });
    }
    cacheRef.current = null;
    function update(updateState: Partial<DanmakuState>) {
      next = { ...next, ...updateState };
      if (!signal.aborted && resolvedTarget) {
        const entry: CachedDanmakuEntry = { target: resolvedTarget, request, state: next };
        cacheRef.current = entry;
        setSnapshot(entry);
      }
    }

    void (async () => {
      if (request.kind === 'search') {
        const { candidates, automatic } = await searchDanmaku(resolvedTarget, signal, request.manual);
        if (signal.aborted) return;
        if (!automatic) {
          update({ status: candidates.length ? 'matching' : 'empty', candidates });
          return;
        }
        update({ status: 'loading', candidates, selected: automatic });
      }
      if (next.selected) {
        const comments = await fetchDanmakuComments(next.selected.episodeId, signal);
        update({ status: comments.length ? 'ready' : 'empty', comments });
      }
    })().catch(() => update({ status: 'error' }));
    return () => controller.abort();
  }, [enabled, resolvedTarget, request]);

  function load(candidate: DanmakuCandidate) {
    if (resolvedTarget) {
      setCommand({
        target: resolvedTarget,
        request: { kind: 'comments', selected: candidate, candidates: state.candidates },
      });
    }
  }

  const counts = useMemo<DanmakuCounts>(() => {
    let scroll = 0;
    let top = 0;
    let bottom = 0;
    for (const comment of state.comments) {
      if (comment.mode === 'scroll') scroll += 1;
      else if (comment.mode === 'top') top += 1;
      else if (comment.mode === 'bottom') bottom += 1;
    }
    return { total: state.comments.length, scroll, top, bottom };
  }, [state.comments]);

  return {
    ...state,
    counts,
    enabled,
    setEnabled,
    search(nextTitle, nextEpisodeNumber) {
      if (resolvedTarget && nextTitle.trim()) {
        setCommand({
          target: resolvedTarget,
          request: { kind: 'search', manual: { title: nextTitle, episodeNumber: nextEpisodeNumber } },
        });
      }
    },
    retry() {
      if (state.selected) load(state.selected);
      else if (resolvedTarget) setCommand({ target: resolvedTarget, request: { ...request } });
    },
    select(episodeId) {
      const candidate = state.candidates.find((entry) => entry.episodeId === episodeId);
      if (candidate) load(candidate);
    },
  };
}
