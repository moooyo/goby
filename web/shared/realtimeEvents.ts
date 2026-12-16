// Shared Server-Sent Events (text/event-stream) lifecycle manager for GET /api/v1/events.
// Provides exponential-backoff reconnect with jitter, tab-visibility wake-up,
// clean shutdown, and permanent reconnect halt upon session revocation.

import type { RealtimeEvent } from './generated/v1Types.ts';

export interface SharedEventSourceLike {
  readonly readyState: number;
  onopen: ((ev: unknown) => void) | null;
  onmessage: ((ev: { data: unknown }) => void) | null;
  onerror: ((ev: unknown) => void) | null;
  close(): void;
}

export type SharedEventSourceConstructor = new (url: string) => SharedEventSourceLike;

export type SharedRealtimeStatus = 'disconnected' | 'connecting' | 'connected';

export interface RealtimeEventEnvelope {
  type: string;
  reason?: string;
}

export type RealtimeEventListener<TEvent extends RealtimeEventEnvelope> = (event: TEvent) => void;

export interface SharedRealtimeClientOptions<TEvent extends RealtimeEventEnvelope> {
  getUrl: () => string | null;
  onEvent?: (event: TEvent) => void;
  onReconnect?: () => void;
  onSessionRevoked?: (reason: string) => void;
  onStatusChange?: (status: SharedRealtimeStatus) => void;
  EventSourceImpl?: SharedEventSourceConstructor;
  baseReconnectMs?: number;
  maxReconnectMs?: number;
  random?: () => number;
}

export class SharedRealtimeClient<TEvent extends RealtimeEventEnvelope> {
  private readonly getUrl: () => string | null;
  private readonly onEvent?: (event: TEvent) => void;
  private readonly onReconnect?: () => void;
  private readonly listeners = new Set<RealtimeEventListener<TEvent>>();
  private readonly onSessionRevoked?: (reason: string) => void;
  private readonly onStatusChange?: (status: SharedRealtimeStatus) => void;
  private readonly esCtor: SharedEventSourceConstructor | null;
  private readonly baseReconnectMs: number;
  private readonly maxReconnectMs: number;
  private readonly random: () => number;

  private es: SharedEventSourceLike | null = null;
  private reconnectTimer: ReturnType<typeof setTimeout> | null = null;
  private reconnectAttempts = 0;
  private hasConnectedOnce = false;
  private pendingReconnect = false;
  private started = false;
  private disposed = false;
  private revoked = false;
  private status: SharedRealtimeStatus = 'disconnected';
  private visibilityListener: (() => void) | null = null;

  constructor(opts: SharedRealtimeClientOptions<TEvent>) {
    this.getUrl = opts.getUrl;
    this.onEvent = opts.onEvent;
    this.onReconnect = opts.onReconnect;
    this.onSessionRevoked = opts.onSessionRevoked;
    this.onStatusChange = opts.onStatusChange;
    this.esCtor =
      opts.EventSourceImpl ??
      (typeof globalThis.EventSource === 'function'
        ? (globalThis.EventSource as unknown as SharedEventSourceConstructor)
        : null);
    this.baseReconnectMs = Math.max(100, opts.baseReconnectMs ?? 1000);
    this.maxReconnectMs = Math.max(this.baseReconnectMs, opts.maxReconnectMs ?? 30_000);
    this.random = opts.random ?? Math.random;
  }

  addListener(listener: RealtimeEventListener<TEvent>): () => void {
    this.listeners.add(listener);
    return () => {
      this.listeners.delete(listener);
    };
  }

  private emitEvent(event: TEvent): void {
    this.onEvent?.(event);
    for (const listener of this.listeners) {
      listener(event);
    }
  }

  start(): void {
    if (this.disposed || this.started || !this.esCtor) {
      return;
    }
    this.started = true;
    this.revoked = false;
    this.attachVisibilityListener();
    this.connect();
  }

  stop(): void {
    this.disposed = true;
    this.started = false;
    this.hasConnectedOnce = false;
    this.pendingReconnect = false;
    this.clearReconnectTimer();
    this.detachVisibilityListener();
    this.teardownSource();
    this.setStatus('disconnected');
  }

  private markConnected(): void {
    this.reconnectAttempts = 0;
    const isReconnect = this.pendingReconnect;
    this.hasConnectedOnce = true;
    this.pendingReconnect = false;
    this.setStatus('connected');
    if (isReconnect) {
      this.onReconnect?.();
    }
  }

  getStatus(): SharedRealtimeStatus {
    return this.status;
  }

  private setStatus(next: SharedRealtimeStatus): void {
    if (this.status === next) return;
    this.status = next;
    this.onStatusChange?.(next);
  }

  private attachVisibilityListener(): void {
    if (typeof document === 'undefined' || typeof document.addEventListener !== 'function') {
      return;
    }
    this.visibilityListener = () => {
      if (this.disposed || this.revoked) return;
      if (document.visibilityState === 'visible' && !this.es) {
        this.clearReconnectTimer();
        this.reconnectAttempts = 0;
        this.connect();
      }
    };
    document.addEventListener('visibilitychange', this.visibilityListener);
  }

  private detachVisibilityListener(): void {
    if (
      this.visibilityListener &&
      typeof document !== 'undefined' &&
      typeof document.removeEventListener === 'function'
    ) {
      document.removeEventListener('visibilitychange', this.visibilityListener);
    }
    this.visibilityListener = null;
  }

  private clearReconnectTimer(): void {
    if (this.reconnectTimer !== null) {
      clearTimeout(this.reconnectTimer);
      this.reconnectTimer = null;
    }
  }

  private teardownSource(): void {
    const src = this.es;
    this.es = null;
    if (!src) return;
    src.onopen = null;
    src.onmessage = null;
    src.onerror = null;
    try {
      src.close();
    } catch {
      // Ignore close errors on already-closed streams.
    }
  }

  private connect(): void {
    if (this.disposed || this.revoked || !this.esCtor) {
      return;
    }
    const url = this.getUrl();
    if (!url) {
      this.setStatus('disconnected');
      return;
    }

    this.teardownSource();
    this.setStatus('connecting');

    let src: SharedEventSourceLike;
    try {
      src = new this.esCtor(url);
    } catch {
      this.setStatus('disconnected');
      this.scheduleReconnect();
      return;
    }

    this.es = src;

    src.onopen = () => {
      if (this.es !== src || this.disposed) return;
      this.markConnected();
    };

    src.onmessage = (msg) => {
      if (this.es !== src || this.disposed) return;
      if (typeof msg.data !== 'string' || msg.data.length === 0) return;
      let parsed: unknown;
      try {
        parsed = JSON.parse(msg.data);
      } catch {
        return;
      }
      if (!parsed || typeof parsed !== 'object' || typeof (parsed as { type?: unknown }).type !== 'string') {
        return;
      }
      const event = parsed as TEvent;
      if (event.type === 'connected') {
        this.markConnected();
      }
      if (event.type === 'session_revoked') {
        this.revoked = true;
        this.clearReconnectTimer();
        this.teardownSource();
        this.setStatus('disconnected');
        this.emitEvent(event);
        this.onSessionRevoked?.(event.reason ?? 'session_revoked');
        return;
      }
      this.emitEvent(event);
    };

    src.onerror = () => {
      if (this.es !== src) return;
      if (this.hasConnectedOnce) {
        this.pendingReconnect = true;
      }
      this.teardownSource();
      this.setStatus('disconnected');
      if (this.disposed || this.revoked) {
        return;
      }
      this.scheduleReconnect();
    };
  }

  private scheduleReconnect(): void {
    if (this.disposed || this.revoked || this.reconnectTimer !== null) {
      return;
    }
    const exp = Math.min(this.maxReconnectMs, this.baseReconnectMs * 2 ** this.reconnectAttempts);
    this.reconnectAttempts = Math.min(this.reconnectAttempts + 1, 10);
    const jitter = Math.round(exp * 0.25 * this.random());
    const delayMs = Math.min(this.maxReconnectMs, exp + jitter);
    this.reconnectTimer = setTimeout(() => {
      this.reconnectTimer = null;
      this.connect();
    }, delayMs);
  }
}

export type EventSourceLike = SharedEventSourceLike;
export type EventSourceConstructor = SharedEventSourceConstructor;
export type RealtimeStatus = SharedRealtimeStatus;
export type RealtimeEventClientOptions = SharedRealtimeClientOptions<RealtimeEvent>;

/**
 * Typed SSE client for Goby's `/api/v1/events` stream shared by web/player and web/admin.
 */
export class RealtimeEventClient extends SharedRealtimeClient<RealtimeEvent> {}

