// Progressive CMAF (fMP4) track segment pump over the shared retry/EOS harness.
// Handles init.mp4 wire overlapping, MediaTransport lookahead windowing,
// incremental CmafFragmentFramer box parsing, and X-Goby-Cache ABR sampling.

import { CmafFrameError, CmafFragmentFramer } from './cmafFramer.ts';
import { buildSegmentUrl } from './seekCoordinator.ts';
import {
  createLinkedAbortController,
  handleHttpErrorStatus,
  isNonRetryableHttpStatus,
  parseSegmentResponseHeaders,
  readResponseBytesAbortable,
  RetryableSegmentError,
  runTrackPumpHarness,
  type SegmentPumpContext,
  type SegmentStepOutcome,
  type TrackPumpLoopState,
} from './segmentPump.ts';

/**
 * Decodes an inlined base64 CMAF `init.mp4` payload into a `Uint8Array`.
 * Returns `null` when absent, empty, or malformed so callers can fall back to HTTP fetch.
 */
export function decodeBase64InitMp4(b64: string | undefined): Uint8Array | null {
  if (!b64) return null;
  const trimmed = b64.trim();
  if (!trimmed) return null;
  try {
    if (typeof atob === 'function') {
      const bin = atob(trimmed);
      if (bin.length === 0) return null;
      const out = new Uint8Array(bin.length);
      for (let i = 0; i < bin.length; i += 1) {
        out[i] = bin.charCodeAt(i);
      }
      return out;
    }
  } catch {
    return null;
  }
  return null;
}

async function ensureTrackInit(ctx: SegmentPumpContext): Promise<boolean> {
  if (ctx.isInitSent()) return true;
  const hasInitUrl = Boolean(ctx.track.init_url);
  const initUrl = hasInitUrl ? ctx.resolveUrl(ctx.track.init_url) : '';
  if (initUrl) {
    const cached = ctx.store.getCachedInit(initUrl);
    if (cached) {
      ctx.markInitSent();
      ctx.enqueueAppend(cached, true);
      return true;
    }
  }

  const inlined = decodeBase64InitMp4(ctx.track.init_mp4_b64);
  if (inlined) {
    if (initUrl) {
      ctx.store.setCachedInit(initUrl, inlined);
    }
    ctx.markInitSent();
    ctx.enqueueAppend(inlined, true);
    return true;
  }

  if (!initUrl) {
    ctx.onFatalError('Missing CMAF init URL and init_mp4_b64', { deterministic: true });
    return false;
  }

  const { controller: initAc, detach } = createLinkedAbortController(ctx.signal);
  let resp: Response | null = null;
  let consumed = false;
  try {
    resp = await ctx.store.fetchInit(initUrl, initAc.signal);
    if (!ctx.isActive() || ctx.signal.aborted) {
      initAc.abort();
      void resp.body?.cancel().catch(() => undefined);
      ctx.store.abortResponse(resp);
      return false;
    }
    if (!resp.ok) {
      void resp.body?.cancel().catch(() => undefined);
      ctx.store.releaseResponse(resp);
      consumed = true;
      if (isNonRetryableHttpStatus(resp.status)) {
        ctx.onFatalError(`CMAF init HTTP ${resp.status}`, { httpStatus: resp.status });
        return false;
      }
      throw new RetryableSegmentError(`CMAF init HTTP ${resp.status}`);
    }
    const buf = await readResponseBytesAbortable(
      resp,
      initAc.signal,
      ctx.store.fromBrowserCache(resp) ? undefined : ctx.onBytes,
    );
    ctx.store.releaseResponse(resp);
    consumed = true;
    if (!ctx.isActive() || ctx.signal.aborted) return false;
    if (buf.byteLength === 0) {
      throw new RetryableSegmentError('CMAF init empty response body');
    }
    ctx.store.setCachedInit(initUrl, buf);
    ctx.markInitSent();
    ctx.enqueueAppend(buf, true);
    return true;
  } finally {
    detach();
    if (resp && !consumed) {
      initAc.abort();
      ctx.store.abortResponse(resp);
    }
  }
}

export async function pumpCmafTrack(ctx: SegmentPumpContext): Promise<void> {
  const ahead = ctx.downloadWidth
    ? ctx.store.createLookahead(ctx.signal, ctx.onBytes)
    : undefined;
  const framer = new CmafFragmentFramer();

  await runTrackPumpHarness(ctx, {
    step: async (state: TrackPumpLoopState): Promise<SegmentStepOutcome> => {
      await ctx.waitForBufferBudget(ctx.signal);
      if (!ctx.isActive() || ctx.signal.aborted) return 'stop';

      const { controller: segAc, detach: detachSegAbort } = createLinkedAbortController(ctx.signal);
      let activeResp: Response | null = null;
      let respReleased = false;

      try {
        let url: string;
        try {
          url = buildSegmentUrl(ctx.track, state.segIdx, state.pendingSeekMs, ctx.resolveUrl);
        } catch (err) {
          ctx.onFatalError(err instanceof Error ? err.message : 'Invalid CMAF segment URL');
          return 'stop';
        }

        // Launch init.mp4 and the first media segment in parallel on the wire,
        // while keeping SourceBuffer.appendBuffer strictly ordered (init first).
        const fetchStartedAt = performance.now();
        const initPromise = ensureTrackInit(ctx);
        const queued =
          state.pendingSeekMs === null ? ahead?.take(state.segIdx, segAc.signal) : undefined;
        const segPromise = queued ?? ctx.store.fetchSegment(url, segAc.signal);
        segPromise.catch(() => undefined);

        const initReady = await initPromise;
        if (!initReady || !ctx.isActive() || ctx.signal.aborted) {
          segAc.abort();
          void segPromise
            .then((r) => {
              ctx.store.abortResponse(r);
              return r.body?.cancel().catch(() => undefined);
            })
            .catch(() => undefined);
          return 'stop';
        }

        framer.reset();
        const resp = await segPromise;
        activeResp = resp;

        if (!ctx.isActive() || ctx.signal.aborted) {
          segAc.abort();
          ctx.store.abortResponse(resp);
          respReleased = true;
          void resp.body?.cancel().catch(() => undefined);
          return 'stop';
        }

        if (!resp.ok) {
          void resp.body?.cancel().catch(() => undefined);
          ctx.store.releaseResponse(resp);
          respReleased = true;
          return handleHttpErrorStatus(ctx, state, resp.status);
        }

        const local = ctx.store.fromBrowserCache(resp);
        const countBytes = queued || local ? undefined : ctx.onBytes;
        ahead?.observePolicy(resp);
        const meta = parseSegmentResponseHeaders(resp.headers);
        if (meta.segCount !== null && meta.segCount > 0) {
          state.authoritativeTotalSegs = meta.segCount;
          state.knownTotalSegs = meta.segCount;
        }

        if (
          ahead &&
          ctx.downloadWidth &&
          state.authoritativeTotalSegs !== null &&
          meta.segIdx !== null
        ) {
          if (
            (state.pendingSeekMs === null && meta.segIdx !== state.segIdx) ||
            meta.segIdx >= state.authoritativeTotalSegs
          ) {
            ctx.onFatalError('Unexpected CMAF segment index', { deterministic: true });
            return 'stop';
          }
          const width =
            state.parallelCooldownSegs > 0
              ? 1
              : Math.min(4, Math.max(1, Math.floor(ctx.downloadWidth())));
          ahead.fill(meta.segIdx, state.authoritativeTotalSegs, width, (index) =>
            buildSegmentUrl(ctx.track, index, null, ctx.resolveUrl),
          );
        }

        if (!resp.body) {
          ctx.store.releaseResponse(resp);
          respReleased = true;
          throw new RetryableSegmentError('CMAF segment empty response body');
        }

        const reader = resp.body.getReader();
        const onSegAbort = () => {
          void reader.cancel().catch(() => undefined);
        };
        segAc.signal.addEventListener('abort', onSegAbort, { once: true });

        const respReceivedAt = performance.now();
        let firstChunkAt: number | null = null;
        let lastChunkAt = respReceivedAt;
        let segBytes = 0;
        let bodyCompleted = false;
        const resolvedIdxForRange = meta.segIdx !== null ? meta.segIdx : state.segIdx;
        const gridMs = ctx.manifest.grid_duration_ms;
        const pendingStartSec =
          state.lastSegEndMs !== null
            ? state.lastSegEndMs / 1000
            : state.pendingSeekMs !== null
              ? state.pendingSeekMs / 1000
              : ctx.fromMs > 0 && !state.hasReceivedAnySegment
                ? ctx.fromMs / 1000
                : gridMs > 0
                  ? (resolvedIdxForRange * gridMs) / 1000
                  : undefined;
        const pendingEndSec =
          meta.segEndMs !== null
            ? meta.segEndMs / 1000
            : gridMs > 0
              ? ((resolvedIdxForRange + 1) * gridMs) / 1000
              : undefined;
        const pendingRange =
          pendingEndSec !== undefined
            ? { startSec: pendingStartSec, endSec: pendingEndSec }
            : undefined;

        try {
          while (ctx.isActive() && !segAc.signal.aborted) {
            const { done, value } = await reader.read();
            const readEnd = performance.now();
            if (done) {
              bodyCompleted = ctx.isActive() && !segAc.signal.aborted;
              break;
            }
            if (!value || value.byteLength === 0) continue;

            if (firstChunkAt === null) firstChunkAt = readEnd;
            lastChunkAt = readEnd;
            countBytes?.(value.byteLength);
            segBytes += value.byteLength;

            let fragments: Uint8Array[];
            try {
              fragments = framer.push(value);
            } catch (ferr) {
              if (ferr instanceof CmafFrameError) {
                if (!ferr.retryable) {
                  segAc.abort();
                  await reader.cancel().catch(() => undefined);
                  ctx.store.abortResponse(resp);
                  respReleased = true;
                  ctx.onFatalError(ferr.message, { code: ferr.code, deterministic: true });
                  return 'stop';
                }
                throw new RetryableSegmentError(ferr.message);
              }
              throw ferr;
            }

            for (const frag of fragments) {
              if (ctx.waitForQueueHeadroom) {
                await ctx.waitForQueueHeadroom(segAc.signal);
              }
              if (!ctx.isActive() || segAc.signal.aborted) return 'stop';
              ctx.enqueueAppend(frag, false, pendingRange);
            }
          }
        } finally {
          segAc.signal.removeEventListener('abort', onSegAbort);
          if (!bodyCompleted) {
            segAc.abort();
            await reader.cancel().catch(() => undefined);
            if (!respReleased) {
              ctx.store.abortResponse(resp);
              respReleased = true;
            }
          } else if (!respReleased) {
            ctx.store.releaseResponse(resp);
            respReleased = true;
          }
          try {
            reader.releaseLock();
          } catch {
            // Ignore if lock was already released.
          }
        }

        if (!ctx.isActive() || ctx.signal.aborted) return 'stop';
        if (segBytes === 0) {
          throw new RetryableSegmentError('CMAF segment empty response body');
        }

        let trailing: Uint8Array[];
        try {
          trailing = framer.finish();
        } catch (ferr) {
          if (ferr instanceof CmafFrameError) {
            if (!ferr.retryable) {
              ctx.onFatalError(ferr.message, { code: ferr.code, deterministic: true });
              return 'stop';
            }
            throw new RetryableSegmentError(ferr.message);
          }
          throw ferr;
        }
        for (const frag of trailing) {
          if (!ctx.isActive()) return 'stop';
          ctx.enqueueAppend(frag, false, pendingRange);
        }

        const prevSegEndMs = state.lastSegEndMs;
        state.hasReceivedAnySegment = true;
        if (meta.segEndMs !== null) {
          state.lastSegEndMs = meta.segEndMs;
        }
        const resolvedIdx = meta.segIdx !== null ? meta.segIdx : state.segIdx;
        ctx.onSegmentCompleted?.({
          segIdx: resolvedIdx,
          segCount: state.authoritativeTotalSegs,
          segEndMs: meta.segEndMs,
        });

        const transferMs = meta.cached
          ? lastChunkAt - respReceivedAt
          : firstChunkAt !== null
            ? lastChunkAt - firstChunkAt
            : 0;
        const totalMs = Math.max(0, lastChunkAt - fetchStartedAt);
        const segmentDurationMs =
          meta.segEndMs !== null && prevSegEndMs !== null && meta.segEndMs > prevSegEndMs
            ? meta.segEndMs - prevSegEndMs
            : ctx.manifest.grid_duration_ms > 0
              ? ctx.manifest.grid_duration_ms
              : undefined;
        const switched =
          !local &&
          !queued &&
          ctx.onSegmentSample?.({
            bytes: segBytes,
            transferMs,
            cached: meta.cached,
            nowMs: lastChunkAt,
            totalMs,
            segmentDurationMs,
            segEndMs: meta.segEndMs,
          });
        if (switched) return 'stop';

        state.pendingSeekMs = null;
        state.segIdx = resolvedIdx + 1;
        return 'continue';
      } finally {
        detachSegAbort();
        if (!respReleased) segAc.abort();
        if (activeResp && !respReleased) {
          ctx.store.abortResponse(activeResp);
        }
      }
    },
    onTransientError: () => {
      ahead?.cancel();
    },
    onCleanup: () => {
      ahead?.close();
    },
  });
}
