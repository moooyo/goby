// Raw GBRA audio segment pump over the shared retry/EOS harness.
// Supports progressive chunk streaming via WasmAudioDecoder.transcodeStream when
// available, 1-slot lookahead pipelining, and whole-segment fallback.

import { buildSegmentUrl } from './seekCoordinator.ts';
import type { WasmAudioTranscodeResult } from './wasmAudioClient.ts';
import {
  createLinkedAbortController,
  handleHttpErrorStatus,
  parseSegmentResponseHeaders,
  readResponseBytesAbortable,
  RetryableSegmentError,
  runTrackPumpHarness,
  type SegmentPumpContext,
  type SegmentStepOutcome,
  type TrackPumpLoopState,
} from './segmentPump.ts';

interface WasmLookaheadResult {
  readonly resp: Response;
  readonly rawBuf: Uint8Array | null;
  readonly released: boolean;
}

interface WasmLookaheadSlot {
  readonly segIdx: number;
  readonly ac: AbortController;
  readonly detach: () => void;
  readonly promise: Promise<WasmLookaheadResult>;
}

export async function pumpWasmAudioTrack(ctx: SegmentPumpContext): Promise<void> {
  let wasmFirstInEpoch = true;
  let wasmLookahead: WasmLookaheadSlot | null = null;

  const cancelLookahead = (): void => {
    if (!wasmLookahead) return;
    const slot = wasmLookahead;
    wasmLookahead = null;
    slot.ac.abort();
    slot.detach();
    void slot.promise
      .then((res) => {
        if (!res.released) {
          ctx.store.abortResponse(res.resp);
          return res.resp.body?.cancel().catch(() => undefined);
        }
        return undefined;
      })
      .catch(() => undefined);
  };

  const appendFragment = (
    state: TrackPumpLoopState,
    decoded: WasmAudioTranscodeResult,
  ): void => {
    if (!ctx.isInitSent() && decoded.initSegment && decoded.initSegment.byteLength > 0) {
      ctx.markInitSent();
      ctx.enqueueAppend(decoded.initSegment, true);
    }
    if (decoded.mediaSegment?.byteLength) {
      ctx.enqueueAppend(decoded.mediaSegment);
      state.hasReceivedAnySegment = true;
    }
  };

  const scheduleLookahead = (
    nextIdx: number,
    isFailed: () => boolean,
  ): void => {
    let nextUrl: string | null = null;
    try {
      nextUrl = buildSegmentUrl(ctx.track, nextIdx, null, ctx.resolveUrl);
    } catch {
      return;
    }
    const { controller: lookaheadAc, detach: detachLookahead } = createLinkedAbortController(
      ctx.signal,
    );
    const fetchUrl = nextUrl;
    const lookaheadPromise: Promise<WasmLookaheadResult> = (async () => {
      await ctx.waitForBufferBudget(lookaheadAc.signal);
      if (isFailed() || !ctx.isActive() || lookaheadAc.signal.aborted) {
        throw new DOMException('Aborted', 'AbortError');
      }
      let nextResp: Response | null = null;
      let nextReleased = false;
      try {
        nextResp = await ctx.store.fetchSegment(fetchUrl, lookaheadAc.signal);
        if (isFailed() || !ctx.isActive() || lookaheadAc.signal.aborted) {
          lookaheadAc.abort();
          ctx.store.abortResponse(nextResp);
          nextReleased = true;
          void nextResp.body?.cancel().catch(() => undefined);
          throw new DOMException('Aborted', 'AbortError');
        }
        if (!nextResp.ok) {
          const r = nextResp;
          nextResp = null;
          return { resp: r, rawBuf: null, released: false };
        }
        const nextLocal = ctx.store.fromBrowserCache(nextResp);
        const nextBuf = await readResponseBytesAbortable(
          nextResp,
          lookaheadAc.signal,
          nextLocal ? undefined : ctx.onBytes,
        );
        ctx.store.releaseResponse(nextResp);
        nextReleased = true;
        return { resp: nextResp, rawBuf: nextBuf, released: true };
      } finally {
        if (nextResp && !nextReleased) {
          lookaheadAc.abort();
          ctx.store.abortResponse(nextResp);
          void nextResp.body?.cancel().catch(() => undefined);
        }
      }
    })();
    lookaheadPromise.catch(() => undefined);
    wasmLookahead = {
      segIdx: nextIdx,
      ac: lookaheadAc,
      detach: detachLookahead,
      promise: lookaheadPromise,
    };
  };

  await runTrackPumpHarness(ctx, {
    step: async (state: TrackPumpLoopState): Promise<SegmentStepOutcome> => {
      let claimedLookahead: WasmLookaheadSlot | null = null;
      if (state.pendingSeekMs === null && wasmLookahead) {
        if (wasmLookahead.segIdx === state.segIdx) {
          claimedLookahead = wasmLookahead;
          wasmLookahead = null;
        } else {
          cancelLookahead();
        }
      }

      if (!claimedLookahead) {
        await ctx.waitForBufferBudget(ctx.signal);
        if (!ctx.isActive() || ctx.signal.aborted) return 'stop';
      }

      const { controller: segAc, detach: detachSegAbort } = claimedLookahead
        ? { controller: claimedLookahead.ac, detach: claimedLookahead.detach }
        : createLinkedAbortController(ctx.signal);
      let activeResp: Response | null = null;
      let respReleased = false;

      try {
        let resp: Response;
        let preReadRawBuf: Uint8Array | null = null;

        if (claimedLookahead) {
          const lookaheadRes = await claimedLookahead.promise;
          resp = lookaheadRes.resp;
          activeResp = resp;
          respReleased = lookaheadRes.released;
          preReadRawBuf = lookaheadRes.rawBuf;
        } else {
          let url: string;
          try {
            url = buildSegmentUrl(ctx.track, state.segIdx, state.pendingSeekMs, ctx.resolveUrl);
          } catch (err) {
            ctx.onFatalError(err instanceof Error ? err.message : 'Invalid CMAF segment URL');
            return 'stop';
          }
          resp = await ctx.store.fetchSegment(url, segAc.signal);
          activeResp = resp;
        }

        if (!ctx.isActive() || ctx.signal.aborted) {
          segAc.abort();
          if (!respReleased) {
            ctx.store.abortResponse(resp);
            respReleased = true;
            void resp.body?.cancel().catch(() => undefined);
          }
          return 'stop';
        }

        if (!resp.ok) {
          void resp.body?.cancel().catch(() => undefined);
          if (!respReleased) {
            ctx.store.releaseResponse(resp);
            respReleased = true;
          }
          return handleHttpErrorStatus(ctx, state, resp.status);
        }

        const local = ctx.store.fromBrowserCache(resp);
        const countBytes = local ? undefined : ctx.onBytes;
        const meta = parseSegmentResponseHeaders(resp.headers);
        if (meta.segCount !== null && meta.segCount > 0) {
          state.authoritativeTotalSegs = meta.segCount;
          state.knownTotalSegs = meta.segCount;
        }

        const resolvedIdx = meta.segIdx !== null ? meta.segIdx : state.segIdx;
        const isLastSeg =
          Number.isFinite(state.knownTotalSegs) && resolvedIdx + 1 >= state.knownTotalSegs;

        const nextIdx = resolvedIdx + 1;
        const canLookahead =
          !isLastSeg &&
          state.parallelCooldownSegs === 0 &&
          (state.pendingSeekMs === null || meta.segIdx !== null) &&
          Number.isFinite(state.knownTotalSegs) &&
          nextIdx < state.knownTotalSegs &&
          !wasmLookahead;

        const useStreaming = Boolean(!preReadRawBuf && resp.body && ctx.streamWasmAudio?.());
        if (useStreaming) {
          const decoder = ctx.getWasmAudioDecoder();
          if (typeof decoder.transcodeStream !== 'function') {
            throw new Error('WASM audio decoder does not implement transcodeStream');
          }
          let streamResult: { readonly totalBytes: number; readonly emittedFragments: number };
          try {
            streamResult = await decoder.transcodeStream(resp.body!, {
              sequenceNumber: resolvedIdx + 1,
              targetChannels: ctx.track.channels ?? 2,
              reset: wasmFirstInEpoch,
              flushEof: isLastSeg,
              needInit: !ctx.isInitSent(),
              signal: segAc.signal,
              onBytes: countBytes,
              onFragment: (frag) => {
                if (!ctx.isActive() || ctx.signal.aborted) return;
                appendFragment(state, frag);
              },
            });
          } catch (werr) {
            cancelLookahead();
            if (!ctx.isActive() || ctx.signal.aborted) return 'stop';
            if (werr instanceof Error && werr.name === 'AbortError') return 'stop';
            const msg = werr instanceof Error ? werr.message : 'WASM audio decode failed';
            ctx.onFatalError(msg, { code: 'wasm_decode_failed', deterministic: true });
            return 'stop';
          }
          if (!respReleased) {
            ctx.store.releaseResponse(resp);
            respReleased = true;
          }
          if (!ctx.isActive() || ctx.signal.aborted) return 'stop';
          if (streamResult.totalBytes === 0) {
            throw new RetryableSegmentError('CMAF segment empty response body');
          }
          wasmFirstInEpoch = false;
          if (isLastSeg && !state.hasReceivedAnySegment) {
            ctx.onFatalError('WASM audio decoder produced no frames', {
              code: 'wasm_decode_failed',
              deterministic: true,
            });
            return 'stop';
          }
          if (canLookahead) {
            scheduleLookahead(nextIdx, () => false);
          }
        } else {
          const rawBuf =
            preReadRawBuf ??
            (await readResponseBytesAbortable(resp, segAc.signal, countBytes));
          if (!respReleased) {
            ctx.store.releaseResponse(resp);
            respReleased = true;
          }
          if (!ctx.isActive() || ctx.signal.aborted) return 'stop';
          if (rawBuf.byteLength === 0) {
            throw new RetryableSegmentError('CMAF segment empty response body');
          }

          let transcodeFailed = false;
          const transcodePromise = ctx.getWasmAudioDecoder().transcode(rawBuf, {
            sequenceNumber: resolvedIdx + 1,
            targetChannels: ctx.track.channels ?? 2,
            reset: wasmFirstInEpoch,
            flushEof: isLastSeg,
            needInit: !ctx.isInitSent(),
            transferInput: true,
          });
          transcodePromise.catch(() => {
            transcodeFailed = true;
          });

          if (canLookahead) {
            scheduleLookahead(nextIdx, () => transcodeFailed);
          }

          let decoded: WasmAudioTranscodeResult;
          try {
            decoded = await transcodePromise;
          } catch (werr) {
            cancelLookahead();
            if (!ctx.isActive() || ctx.signal.aborted) return 'stop';
            if (werr instanceof Error && werr.name === 'AbortError') return 'stop';
            const msg = werr instanceof Error ? werr.message : 'WASM audio decode failed';
            ctx.onFatalError(msg, { code: 'wasm_decode_failed', deterministic: true });
            return 'stop';
          }
          wasmFirstInEpoch = false;
          if (!ctx.isActive() || ctx.signal.aborted) return 'stop';
          appendFragment(state, decoded);
          if (isLastSeg && !state.hasReceivedAnySegment) {
            ctx.onFatalError('WASM audio decoder produced no frames', {
              code: 'wasm_decode_failed',
              deterministic: true,
            });
            return 'stop';
          }
        }

        if (meta.segEndMs !== null) {
          state.lastSegEndMs = meta.segEndMs;
        }
        ctx.onSegmentCompleted?.({
          segIdx: resolvedIdx,
          segCount: state.authoritativeTotalSegs,
          segEndMs: meta.segEndMs,
        });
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
      cancelLookahead();
    },
    onCleanup: () => {
      cancelLookahead();
    },
  });
}
