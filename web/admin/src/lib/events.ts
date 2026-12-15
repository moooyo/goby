// Admin console real-time Server-Sent Events (SSE) client subscribing to GET /api/v1/events.
// Keeps credentials strictly in memory (obtained on demand from AdminClient).

import type { RealtimeEvent } from '../../../shared/generated/v1Types.ts';
import {
  SharedRealtimeClient,
  type SharedEventSourceConstructor,
  type SharedEventSourceLike,
  type SharedRealtimeClientOptions,
  type SharedRealtimeStatus,
} from '../../../shared/realtimeEvents.ts';

export type AdminRealtimeEventType = RealtimeEvent['type'];
export type AdminRealtimeEvent = RealtimeEvent;

export type AdminEventSourceLike = SharedEventSourceLike;
export type AdminEventSourceConstructor = SharedEventSourceConstructor;
export type AdminRealtimeStatus = SharedRealtimeStatus;

export type AdminRealtimeClientOptions = SharedRealtimeClientOptions<AdminRealtimeEvent>;

export class AdminRealtimeClient extends SharedRealtimeClient<AdminRealtimeEvent> {
  constructor(opts: AdminRealtimeClientOptions) {
    super(opts);
  }
}
