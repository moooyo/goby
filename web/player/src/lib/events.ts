import type { RealtimeEvent } from './api.ts';

export interface WebSocketLike {
  readonly readyState: number;
  onopen: ((ev: unknown) => void) | null;
  onmessage: ((ev: { data: unknown }) => void) | null;
  onerror: ((ev: unknown) => void) | null;
  onclose: ((ev: { code?: number; reason?: string }) => void) | null;
  send(data: string): void;
  close(code?: number, reason?: string): void;
}

export type WebSocketConstructor = new (url: string) => WebSocketLike;

export type RealtimeConnectionStatus = 'disconnected' | 'connecting' | 'connected';

export interface RealtimeEventClientOptions {
  getUrl: () => string | null;
  onEvent: (event: RealtimeEvent) => void;
  onSessionRevoked?: (reason: string) => void;
  onStatusChange?: (status: RealtimeConnectionStatus) => void;
  WebSocketImpl?: WebSocketConstructor;
  baseReconnectMs?: number;
  maxReconnectMs?: number;
  random?: () => number;
}

const WS_OPEN = 1;
const WS_CONNECTING = 0;
const WS_CLOSE_NORMAL = 1000;
const WS_CLOSE_POLICY_VIOLATION = 1008;

/**
 * Manages a resilient RFC 6455 WebSocket subscription to GET /api/v1/events
 * with exponential backoff, tab-visibility wake-up, and instant revocation stop.
 */
export class RealtimeEventClient {
  private readonly getUrl: () => string | null;
  private readonly onEvent: (event: RealtimeEvent) => void;
  private readonly onSessionRevoked?: (reason: string) => void;
  private readonly onStatusChange?: (status: RealtimeConnectionStatus) => void;
  private readonly wsCtor: WebSocketConstructor | null;
  private readonly baseReconnectMs: number;
  private readonly maxReconnectMs: number;
  private readonly random: () => number;

  private ws: WebSocketLike | null = null;
  private reconnectTimer: ReturnType<typeof setTimeout> | null = null;
  private reconnectAttempts = 0;
  private started = false;
  private disposed = false;
  private revoked = false;
  private status: RealtimeConnectionStatus = 'disconnected';
  private visibilityListener: (() => void) | null = null;

  constructor(opts: RealtimeEventClientOptions) {
    this.getUrl = opts.getUrl;
    this.onEvent = opts.onEvent;
    this.onSessionRevoked = opts.onSessionRevoked;
    this.onStatusChange = opts.onStatusChange;
    this.wsCtor =
      opts.WebSocketImpl ??
      (typeof globalThis.WebSocket === 'function'
        ? (globalThis.WebSocket as unknown as WebSocketConstructor)
        : null);
    this.baseReconnectMs = Math.max(100, opts.baseReconnectMs ?? 1000);
    this.maxReconnectMs = Math.max(this.baseReconnectMs, opts.maxReconnectMs ?? 30_000);
    this.random = opts.random ?? Math.random;
  }

  start(): void {
    if (this.disposed || this.started || !this.wsCtor) {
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
    this.clearReconnectTimer();
    this.detachVisibilityListener();
    this.teardownSocket(WS_CLOSE_NORMAL, 'client stop');
    this.setStatus('disconnected');
  }

  getStatus(): RealtimeConnectionStatus {
    return this.status;
  }

  private setStatus(next: RealtimeConnectionStatus): void {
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
      if (document.visibilityState === 'visible' && !this.ws) {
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

  private teardownSocket(code?: number, reason?: string): void {
    const sock = this.ws;
    this.ws = null;
    if (!sock) return;
    sock.onopen = null;
    sock.onmessage = null;
    sock.onerror = null;
    sock.onclose = null;
    if (sock.readyState === WS_OPEN || sock.readyState === WS_CONNECTING) {
      try {
        sock.close(code, reason);
      } catch {
        // Ignore close errors on already-closing sockets.
      }
    }
  }

  private connect(): void {
    if (this.disposed || this.revoked || !this.wsCtor) {
      return;
    }
    const url = this.getUrl();
    if (!url) {
      this.setStatus('disconnected');
      return;
    }

    this.teardownSocket();
    this.setStatus('connecting');

    let sock: WebSocketLike;
    try {
      sock = new this.wsCtor(url);
    } catch {
      this.setStatus('disconnected');
      this.scheduleReconnect();
      return;
    }

    this.ws = sock;

    sock.onopen = () => {
      if (this.ws !== sock || this.disposed) return;
      this.reconnectAttempts = 0;
      this.setStatus('connected');
    };

    sock.onmessage = (msg) => {
      if (this.ws !== sock || this.disposed) return;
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
      const event = parsed as RealtimeEvent;
      if (event.type === 'connected') {
        this.reconnectAttempts = 0;
        this.setStatus('connected');
      }
      if (event.type === 'session_revoked') {
        this.revoked = true;
        this.clearReconnectTimer();
        this.teardownSocket(WS_CLOSE_NORMAL, 'session revoked');
        this.setStatus('disconnected');
        this.onEvent(event);
        this.onSessionRevoked?.(event.reason ?? 'session_revoked');
        return;
      }
      this.onEvent(event);
    };

    sock.onerror = () => {
      // Browser WebSockets always fire onclose right after onerror; handle recovery there.
    };

    sock.onclose = (ev) => {
      if (this.ws !== sock) return;
      this.ws = null;
      this.setStatus('disconnected');
      if (this.disposed || this.revoked) {
        return;
      }
      if (ev.code === WS_CLOSE_POLICY_VIOLATION) {
        this.revoked = true;
        this.clearReconnectTimer();
        this.onSessionRevoked?.(ev.reason || 'session_revoked');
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
