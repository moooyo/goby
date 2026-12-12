import type { RealtimeEvent } from './api.ts';
import {
  SharedRealtimeClient,
  type SharedRealtimeClientOptions,
  type SharedRealtimeStatus,
  type SharedWebSocketConstructor,
  type SharedWebSocketLike,
} from '../../../shared/realtimeEvents.ts';

export type WebSocketLike = SharedWebSocketLike;
export type WebSocketConstructor = SharedWebSocketConstructor;
export type RealtimeConnectionStatus = SharedRealtimeStatus;

export type RealtimeEventClientOptions = SharedRealtimeClientOptions<RealtimeEvent>;

/**
 * Manages a resilient RFC 6455 WebSocket subscription to GET /api/v1/events
 * with exponential backoff, tab-visibility wake-up, and instant revocation stop.
 */
export class RealtimeEventClient extends SharedRealtimeClient<RealtimeEvent> {
  constructor(opts: RealtimeEventClientOptions) {
    super({
      ...opts,
      closeReason: opts.closeReason ?? 'client stop',
    });
  }
}
