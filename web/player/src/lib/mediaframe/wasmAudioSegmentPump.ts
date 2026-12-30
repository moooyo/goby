// Raw GBRA audio segment pump over the shared retry/EOS harness.
// Supports direct Float32 planar PCM decoding into AudioWorklet (bypassing FLAC +
// MSE completely), progressive chunk streaming via WasmAudioDecoder.transcodeStream,
// 1-slot lookahead pipelining, and whole-segment FLAC-in-MSE fallback.

import { buildSegmentUrl } from './seekCoordinator.ts';
import type { PcmAudioSegment } from './pcmAudioEngine.ts';
import type { WasmAudioPcmResult, WasmAudioTranscodeResult } from './wasmAudioClient.ts';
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

export interface WasmPcmAudioSink {
  readonly sampleRate: number;
  readonly maxChannels: number;
  readonly timestampOffsetSec?: number;
  appendPcmSegment(segment: PcmAudioSegment): void;
}

export interface WasmAudioPumpContext extends SegmentPumpContext {
  /** Optional direct-PCM AudioWorklet sink bypassing FLAC/MSE when supported. */
  readonly directPcmSink?: WasmPcmAudioSink;
}

interface WasmLookaheadSlot {
  readonly segIdx: number;
  readonly ac: AbortController;
  readonly detach: () => void;
  promise: Promise<Response>;
  fetchStarted: boolean;
  drained: boolean;
  bytesAlreadyCounted: boolean;
}

export async function pumpWasmAudioTrack(ctx: WasmAudioPumpContext): Promise<void> {
  let wasmFirstInEpoch = true;
  let wasmLookahead: WasmLookaheadSlot | null = null;
  let serverParallelLimit = 4;

  const cancelLookahead = (): void => {
    if (!wasmLookahead) return;
    const slot = wasmLookahead;
    wasmLookahead = null;
    slot.ac.abort();
    slot.detach();
    void slot.promise
      .then((resp) => {
        ctx.store.abortResponse(resp);
        return resp.body?.cancel().catch(() => undefined);
      })
      .catch(() => undefined);
  };

  const observeParallelLimit = (response: Response): void => {
    const raw = response.headers.get('X-Goby-Parallel-Limit');
    if (raw === null) return;
    const limit = /^[1-4]$/.test(raw) ? Number(raw) : 1;
    if (limit < serverParallelLimit) {
      serverParallelLimit = limit;
      if (serverParallelLimit <= 1) {
        cancelLookahead();
      }
    }
  };

  // Drains an already-in-flight lookahead response into an owned buffer when
  // backpressure blocks (e.g. variable-GOP MKV overshoot or pause) so the
  // server HTTP stream finishes cleanly without aborting and re-fetching later.
  const drainLookaheadInPlace = (slot: WasmLookaheadSlot): void => {
    slot.drained = true;
    const origPromise = slot.promise;
    const drainedPromise: Promise<Response> = (async () => {
      const resp = await origPromise;
      if (!ctx.isActive() || slot.ac.signal.aborted) {
        ctx.store.abortResponse(resp);
        void resp.body?.cancel().catch(() => undefined);
        throw new DOMException('Aborted', 'AbortError');
      }
      observeParallelLimit(resp);
      if (!resp.ok) {
        void resp.body?.cancel().catch(() => undefined);
        ctx.store.releaseResponse(resp);
        return new Response(null, { status: resp.status, headers: resp.headers });
      }
      const local = ctx.store.fromBrowserCache(resp);
      let buf: Uint8Array;
      try {
        buf = await readResponseBytesAbortable(
          resp,
          slot.ac.signal,
          local ? undefined : ctx.onBytes,
        );
      } catch (err) {
        ctx.store.abortResponse(resp);
        throw err;
      }
      ctx.store.releaseResponse(resp);
      slot.bytesAlreadyCounted = true;
      const body = new ReadableStream<Uint8Array>({
        start(controller) {
          if (buf.byteLength > 0) {
            controller.enqueue(buf);
          }
          controller.close();
        },
      });
      return new Response(body, { status: resp.status, headers: resp.headers });
    })();
    drainedPromise.catch(() => undefined);
    slot.promise = drainedPromise;
  };

  const appendFragment = (
    state: TrackPumpLoopState,
    decoded: WasmAudioTranscodeResult,
    pendingRange?: { readonly startSec?: number; readonly endSec?: number },
  ): void => {
    if (!ctx.isInitSent() && decoded.initSegment && decoded.initSegment.byteLength > 0) {
      ctx.markInitSent();
      ctx.enqueueAppend(decoded.initSegment, true);
    }
    if (decoded.mediaSegment?.byteLength) {
      ctx.enqueueAppend(decoded.mediaSegment, false, pendingRange);
      state.hasReceivedAnySegment = true;
    }
  };

  // Keep 1-slot lookahead as an in-flight Response (pre-fetching HTTP headers/TTFB
  // without draining the body) so segments 1..N and the final segment keep the
  // incremental streaming decode/flush path active.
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
    const slot: WasmLookaheadSlot = {
      segIdx: nextIdx,
      ac: lookaheadAc,
      detach: detachLookahead,
      promise: undefined as unknown as Promise<Response>,
      fetchStarted: false,
      drained: false,
      bytesAlreadyCounted: false,
    };
    const lookaheadPromise: Promise<Response> = (async () => {
      await ctx.waitForBufferBudget(lookaheadAc.signal);
      if (isFailed() || !ctx.isActive() || lookaheadAc.signal.aborted) {
        throw new DOMException('Aborted', 'AbortError');
      }
      slot.fetchStarted = true;
      const nextResp = await ctx.store.fetchSegment(fetchUrl, lookaheadAc.signal);
      if (isFailed() || !ctx.isActive() || lookaheadAc.signal.aborted) {
        lookaheadAc.abort();
        ctx.store.abortResponse(nextResp);
        void nextResp.body?.cancel().catch(() => undefined);
        throw new DOMException('Aborted', 'AbortError');
      }
      return nextResp;
    })();
    lookaheadPromise.catch(() => undefined);
    slot.promise = lookaheadPromise;
    wasmLookahead = slot;
  };

  await runTrackPumpHarness(ctx, {
    step: async (state: TrackPumpLoopState): Promise<SegmentStepOutcome> => {
      if (
        wasmLookahead &&
        (state.pendingSeekMs !== null || wasmLookahead.segIdx !== state.segIdx)
      ) {
        cancelLookahead();
      }

      // Always enforce buffer budget before decoding/pushing — including when a
      // lookahead fetch is already ready — so unread frames in the PCM ring
      // buffer are never overwritten ahead of the playhead. If waiting on budget
      // blocks while a lookahead fetch is already in flight (e.g. variable-GOP
      // MKV overshoot), drain it cleanly instead of aborting & re-fetching it.
      if (wasmLookahead) {
        let budgetSettled = false;
        const budgetPromise = ctx.waitForBufferBudget(ctx.signal).finally(() => {
          budgetSettled = true;
        });
        await Promise.resolve();
        if (!budgetSettled && wasmLookahead) {
          if (wasmLookahead.fetchStarted) {
            if (!wasmLookahead.drained) {
              drainLookaheadInPlace(wasmLookahead);
            }
          } else {
            cancelLookahead();
          }
        }
        await budgetPromise;
      } else {
        await ctx.waitForBufferBudget(ctx.signal);
      }
      if (!ctx.isActive() || ctx.signal.aborted) return 'stop';

      let claimedLookahead: WasmLookaheadSlot | null = null;
      if (state.pendingSeekMs === null && wasmLookahead) {
        claimedLookahead = wasmLookahead;
        wasmLookahead = null;
      }

      const { controller: segAc, detach: detachSegAbort } = claimedLookahead
        ? { controller: claimedLookahead.ac, detach: claimedLookahead.detach }
        : createLinkedAbortController(ctx.signal);
      let activeResp: Response | null = null;
      let respReleased = false;

      try {
        let resp: Response;

        if (claimedLookahead) {
          resp = await claimedLookahead.promise;
          activeResp = resp;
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

        observeParallelLimit(resp);
        const local = ctx.store.fromBrowserCache(resp);
        const countBytes =
          local || claimedLookahead?.bytesAlreadyCounted ? undefined : ctx.onBytes;
        const meta = parseSegmentResponseHeaders(resp.headers);
        if (meta.segCount !== null && meta.segCount > 0) {
          state.authoritativeTotalSegs = meta.segCount;
          state.knownTotalSegs = meta.segCount;
        }

        const resolvedIdx = meta.segIdx !== null ? meta.segIdx : state.segIdx;
        const isLastSeg =
          Number.isFinite(state.knownTotalSegs) && resolvedIdx + 1 >= state.knownTotalSegs;
        const gridMs = ctx.manifest.grid_duration_ms;
        const pendingStartSec =
          state.lastSegEndMs !== null
            ? state.lastSegEndMs / 1000
            : state.pendingSeekMs !== null
              ? state.pendingSeekMs / 1000
              : ctx.fromMs > 0 && !state.hasReceivedAnySegment
                ? ctx.fromMs / 1000
                : gridMs > 0
                  ? (resolvedIdx * gridMs) / 1000
                  : undefined;
        const pendingEndSec =
          meta.segEndMs !== null
            ? meta.segEndMs / 1000
            : gridMs > 0
              ? ((resolvedIdx + 1) * gridMs) / 1000
              : undefined;
        const pendingRange =
          pendingEndSec !== undefined
            ? { startSec: pendingStartSec, endSec: pendingEndSec }
            : undefined;
        const curSegDurSec =
          meta.segEndMs !== null &&
          state.lastSegEndMs !== null &&
          meta.segEndMs > state.lastSegEndMs
            ? (meta.segEndMs - state.lastSegEndMs) / 1000
            : undefined;

        const nextIdx = resolvedIdx + 1;
        const canLookahead =
          !isLastSeg &&
          serverParallelLimit > 1 &&
          state.parallelCooldownSegs === 0 &&
          (state.pendingSeekMs === null || meta.segIdx !== null) &&
          Number.isFinite(state.knownTotalSegs) &&
          nextIdx < state.knownTotalSegs &&
          !wasmLookahead &&
          (ctx.hasLookaheadBudget ? ctx.hasLookaheadBudget(curSegDurSec) : true);

        const pcmSink = ctx.directPcmSink;
        const useStreaming = Boolean(!pcmSink && resp.body && ctx.streamWasmAudio?.());

        if (pcmSink) {
          const decoder = ctx.getWasmAudioDecoder();
          const targetChannels = Math.max(
            1,
            Math.min(ctx.track.channels ?? 2, pcmSink.maxChannels),
          );
          const useStreamingPcm = Boolean(
            resp.body &&
              decoder.streamingPcmSupported &&
              typeof decoder.decodePcmStream === 'function',
          );

          if (useStreamingPcm) {
            let streamFailed = false;
            const streamPromise = decoder.decodePcmStream!(resp.body!, {
              codec: ctx.track.codec,
              maxChannels: targetChannels,
              targetSampleRate: pcmSink.sampleRate,
              reset: wasmFirstInEpoch,
              flushEof: isLastSeg,
              signal: segAc.signal,
              onBytes: countBytes,
              onPcmChunk: (chunk) => {
                if (!ctx.isActive() || ctx.signal.aborted) return;
                if (!ctx.isInitSent()) {
                  ctx.markInitSent();
                }
                if (chunk.frames > 0 && chunk.channels.length > 0) {
                  const ptsSec = chunk.firstPtsMs / 1000 + (pcmSink.timestampOffsetSec ?? 0);
                  pcmSink.appendPcmSegment({
                    channels: chunk.channels,
                    frames: chunk.frames,
                    sampleRate: chunk.sampleRate || pcmSink.sampleRate,
                    ptsSec,
                  });
                  state.hasReceivedAnySegment = true;
                }
              },
            });
            streamPromise.catch(() => {
              streamFailed = true;
            });

            if (canLookahead) {
              scheduleLookahead(nextIdx, () => streamFailed);
            }

            let streamResult: { readonly totalBytes: number; readonly emittedChunks: number };
            try {
              streamResult = await streamPromise;
            } catch (werr) {
              cancelLookahead();
              if (!ctx.isActive() || ctx.signal.aborted) return 'stop';
              if (werr instanceof Error && werr.name === 'AbortError') return 'stop';
              const msg = werr instanceof Error ? werr.message : 'WASM audio PCM decode failed';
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
            if (!ctx.isInitSent()) {
              ctx.markInitSent();
            }
            if (isLastSeg && !state.hasReceivedAnySegment) {
              ctx.onFatalError('WASM audio decoder produced no frames', {
                code: 'wasm_decode_failed',
                deterministic: true,
              });
              return 'stop';
            }
          } else {
            const rawBuf = await readResponseBytesAbortable(resp, segAc.signal, countBytes);
            if (!respReleased) {
              ctx.store.releaseResponse(resp);
              respReleased = true;
            }
            if (!ctx.isActive() || ctx.signal.aborted) return 'stop';
            if (rawBuf.byteLength === 0) {
              throw new RetryableSegmentError('CMAF segment empty response body');
            }

            if (decoder.directPcmSupported && typeof decoder.decodePcm === 'function') {
              let decodeFailed = false;
              const decodePromise = decoder.decodePcm(
                rawBuf,
                ctx.track.codec,
                targetChannels,
                pcmSink.sampleRate,
                segAc.signal,
                { reset: wasmFirstInEpoch, transferInput: true },
              );
              decodePromise.catch(() => {
                decodeFailed = true;
              });

              if (canLookahead) {
                scheduleLookahead(nextIdx, () => decodeFailed);
              }

              let decodedPcm: WasmAudioPcmResult;
              try {
                decodedPcm = await decodePromise;
              } catch (werr) {
                cancelLookahead();
                if (!ctx.isActive() || ctx.signal.aborted) return 'stop';
                if (werr instanceof Error && werr.name === 'AbortError') return 'stop';
                const msg = werr instanceof Error ? werr.message : 'WASM audio PCM decode failed';
                ctx.onFatalError(msg, { code: 'wasm_decode_failed', deterministic: true });
                return 'stop';
              }
              wasmFirstInEpoch = false;
              if (!ctx.isActive() || ctx.signal.aborted) return 'stop';

              if (!ctx.isInitSent()) {
                ctx.markInitSent();
              }
              if (decodedPcm.frames > 0 && decodedPcm.channels.length > 0) {
                const ptsSec =
                  decodedPcm.firstPtsMs / 1000 + (pcmSink.timestampOffsetSec ?? 0);
                pcmSink.appendPcmSegment({
                  channels: decodedPcm.channels,
                  frames: decodedPcm.frames,
                  sampleRate: decodedPcm.sampleRate || pcmSink.sampleRate,
                  ptsSec,
                });
                state.hasReceivedAnySegment = true;
              }
              if (isLastSeg && !state.hasReceivedAnySegment) {
                ctx.onFatalError('WASM audio decoder produced no frames', {
                  code: 'wasm_decode_failed',
                  deterministic: true,
                });
                return 'stop';
              }
            } else {
              ctx.onFatalError('WASM audio decoder does not support direct PCM decode', {
                code: 'wasm_decode_failed',
                deterministic: true,
              });
              return 'stop';
            }
          }
        } else if (useStreaming) {
          const decoder = ctx.getWasmAudioDecoder();
          if (typeof decoder.transcodeStream !== 'function') {
            throw new Error('WASM audio decoder does not implement transcodeStream');
          }
          let streamFailed = false;
          const streamPromise = decoder.transcodeStream(resp.body!, {
            sequenceNumber: resolvedIdx + 1,
            targetChannels: ctx.track.channels ?? 2,
            reset: wasmFirstInEpoch,
            flushEof: isLastSeg,
            needInit: !ctx.isInitSent(),
            signal: segAc.signal,
            onBytes: countBytes,
            onFragment: (frag) => {
              if (!ctx.isActive() || ctx.signal.aborted) return;
              appendFragment(state, frag, pendingRange);
            },
          });
          streamPromise.catch(() => {
            streamFailed = true;
          });

          if (canLookahead) {
            scheduleLookahead(nextIdx, () => streamFailed);
          }

          let streamResult: { readonly totalBytes: number; readonly emittedFragments: number };
          try {
            streamResult = await streamPromise;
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
        } else {
          const rawBuf = await readResponseBytesAbortable(resp, segAc.signal, countBytes);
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
          appendFragment(state, decoded, pendingRange);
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
          void activeResp.body?.cancel().catch(() => undefined);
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
