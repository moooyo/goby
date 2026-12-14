import type { RealtimeEvent } from './api.ts';
import {
  SharedRealtimeClient,
  type SharedEventSourceConstructor,
  type SharedEventSourceLike,
  type SharedRealtimeClientOptions,
  type SharedRealtimeStatus,
} from '../../../shared/realtimeEvents.ts';

export type EventSourceLike = SharedEventSourceLike;
export type EventSourceConstructor = SharedEventSourceConstructor;
export type RealtimeConnectionStatus = SharedRealtimeStatus;

export type RealtimeEventClientOptions = SharedRealtimeClientOptions<RealtimeEvent>;

/**
 * Manages a resilient SSE (EventSource) subscription to GET /api/v1/events
 * with exponential backoff, tab-visibility wake-up, and instant revocation stop.
 */
export class RealtimeEventClient extends SharedRealtimeClient<RealtimeEvent> {
  constructor(opts: RealtimeEventClientOptions) {
    super(opts);
  }
}
