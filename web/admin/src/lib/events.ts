// Admin console real-time Server-Sent Events (SSE) client subscribing to GET /api/v1/events.
// Keeps credentials strictly in memory (obtained on demand from AdminClient).

import {
  SharedRealtimeClient,
  type SharedEventSourceConstructor,
  type SharedEventSourceLike,
  type SharedRealtimeClientOptions,
  type SharedRealtimeStatus,
} from '../../../shared/realtimeEvents.ts';

export type AdminRealtimeEventType =
  | 'connected'
  | 'catalog_changed'
  | 'playstate_changed'
  | 'session_revoked'
  | 'live_sessions_changed'
  | 'jobs_changed';

export interface AdminRealtimeEvent {
  type: AdminRealtimeEventType;
  timestamp_ms: number;
  session_id?: number;
  library_id?: number;
  library_deleted?: boolean;
  item_id?: number;
  reason?: string;
}

export type AdminEventSourceLike = SharedEventSourceLike;
export type AdminEventSourceConstructor = SharedEventSourceConstructor;
export type AdminRealtimeStatus = SharedRealtimeStatus;

export type AdminRealtimeClientOptions = SharedRealtimeClientOptions<AdminRealtimeEvent>;

export class AdminRealtimeClient extends SharedRealtimeClient<AdminRealtimeEvent> {
  constructor(opts: AdminRealtimeClientOptions) {
    super(opts);
  }
}
