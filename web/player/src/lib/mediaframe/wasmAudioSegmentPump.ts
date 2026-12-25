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
  readonly promise: Promise<Response>;
}

export async function pumpWasmAudioTrack(ctx: WasmAudioPumpContext): Promise<void> {
  let wasmFirstInEpoch = true;
  let wasmLookahead: WasmLookaheadSlot | null = null;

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
    const lookaheadPromise: Promise<Response> = (async () => {
      await ctx.waitForBufferBudget(lookaheadAc.signal);
      if (isFailed() || !ctx.isActive() || lookaheadAc.signal.aborted) {
        throw new DOMException('Aborted', 'AbortError');
      }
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
    wasmLookahead = {
      segIdx: nextIdx,
      ac: lookaheadAc,
      detach: detachLookahead,
      promise: lookaheadPromise,
    };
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
      // lookahead fetch is already ready — so unread frames in the 18s PCM ring
      // buffer are never overwritten ahead of the playhead. If waiting on budget
      // blocks (e.g. while paused), cancel any open lookahead stream immediately
      // so no unconsumed HTTP response stays parked on the server.
      if (wasmLookahead) {
        let budgetSettled = false;
        const budgetPromise = ctx.waitForBufferBudget(ctx.signal).finally(() => {
          budgetSettled = true;
        });
        await Promise.resolve();
        if (!budgetSettled) {
          cancelLookahead();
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
          !wasmLookahead &&
          (ctx.hasLookaheadBudget ? ctx.hasLookaheadBudget() : true);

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
              appendFragment(state, frag);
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
