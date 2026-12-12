// Admin console real-time WebSocket client subscribing to GET /api/v1/events.
// Keeps credentials strictly in memory (obtained on demand from AdminClient).

import {
  SharedRealtimeClient,
  type SharedRealtimeClientOptions,
  type SharedRealtimeStatus,
  type SharedWebSocketConstructor,
  type SharedWebSocketLike,
} from '../../../shared/realtimeEvents.ts';

export type AdminRealtimeEventType =
  | 'connected'
  | 'pong'
  | 'catalog_changed'
  | 'playstate_changed'
  | 'session_revoked'
  | 'live_sessions_changed'
  | 'workers_changed'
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

export type AdminWebSocketLike = SharedWebSocketLike;
export type AdminWebSocketConstructor = SharedWebSocketConstructor;
export type AdminRealtimeStatus = SharedRealtimeStatus;

export type AdminRealtimeClientOptions = SharedRealtimeClientOptions<AdminRealtimeEvent>;

export class AdminRealtimeClient extends SharedRealtimeClient<AdminRealtimeEvent> {
  constructor(opts: AdminRealtimeClientOptions) {
    super({
      ...opts,
      closeReason: opts.closeReason ?? 'admin client stop',
    });
  }
}
