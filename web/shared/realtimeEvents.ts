// Shared RFC 6455 WebSocket lifecycle manager for GET /api/v1/events.
// Provides exponential-backoff reconnect with jitter, tab-visibility wake-up,
// optional application-level ping heartbeats, clean shutdown, and permanent
// reconnect halt upon session revocation.

export interface SharedWebSocketLike {
  readonly readyState: number;
  onopen: ((ev: unknown) => void) | null;
  onmessage: ((ev: { data: unknown }) => void) | null;
  onerror: ((ev: unknown) => void) | null;
  onclose: ((ev: { code?: number; reason?: string }) => void) | null;
  send(data: string): void;
  close(code?: number, reason?: string): void;
}

export type SharedWebSocketConstructor = new (url: string) => SharedWebSocketLike;

export type SharedRealtimeStatus = 'disconnected' | 'connecting' | 'connected';

export interface RealtimeEventEnvelope {
  type: string;
  reason?: string;
}

export interface SharedRealtimeClientOptions<TEvent extends RealtimeEventEnvelope> {
  getUrl: () => string | null;
  onEvent: (event: TEvent) => void;
  onSessionRevoked?: (reason: string) => void;
  onStatusChange?: (status: SharedRealtimeStatus) => void;
  WebSocketImpl?: SharedWebSocketConstructor;
  baseReconnectMs?: number;
  maxReconnectMs?: number;
  pingIntervalMs?: number;
  closeReason?: string;
  random?: () => number;
}

const WS_CONNECTING = 0;
const WS_OPEN = 1;
const WS_CLOSE_NORMAL = 1000;
const WS_CLOSE_POLICY_VIOLATION = 1008;

export class SharedRealtimeClient<TEvent extends RealtimeEventEnvelope> {
  private readonly getUrl: () => string | null;
  private readonly onEvent: (event: TEvent) => void;
  private readonly onSessionRevoked?: (reason: string) => void;
  private readonly onStatusChange?: (status: SharedRealtimeStatus) => void;
  private readonly wsCtor: SharedWebSocketConstructor | null;
  private readonly baseReconnectMs: number;
  private readonly maxReconnectMs: number;
  private readonly pingIntervalMs: number;
  private readonly closeReason: string;
  private readonly random: () => number;

  private ws: SharedWebSocketLike | null = null;
  private reconnectTimer: ReturnType<typeof setTimeout> | null = null;
  private pingTimer: ReturnType<typeof setTimeout> | null = null;
  private reconnectAttempts = 0;
  private started = false;
  private disposed = false;
  private revoked = false;
  private status: SharedRealtimeStatus = 'disconnected';
  private visibilityListener: (() => void) | null = null;

  constructor(opts: SharedRealtimeClientOptions<TEvent>) {
    this.getUrl = opts.getUrl;
    this.onEvent = opts.onEvent;
    this.onSessionRevoked = opts.onSessionRevoked;
    this.onStatusChange = opts.onStatusChange;
    this.wsCtor =
      opts.WebSocketImpl ??
      (typeof globalThis.WebSocket === 'function'
        ? (globalThis.WebSocket as unknown as SharedWebSocketConstructor)
        : null);
    this.baseReconnectMs = Math.max(100, opts.baseReconnectMs ?? 1000);
    this.maxReconnectMs = Math.max(this.baseReconnectMs, opts.maxReconnectMs ?? 30_000);
    this.pingIntervalMs = opts.pingIntervalMs && opts.pingIntervalMs > 0 ? opts.pingIntervalMs : 0;
    this.closeReason = opts.closeReason ?? 'client stop';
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
    this.clearPingTimer();
    this.detachVisibilityListener();
    this.teardownSocket(WS_CLOSE_NORMAL, this.closeReason);
    this.setStatus('disconnected');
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

  private clearPingTimer(): void {
    if (this.pingTimer !== null) {
      clearTimeout(this.pingTimer);
      this.pingTimer = null;
    }
  }

  private schedulePing(sock: SharedWebSocketLike): void {
    this.clearPingTimer();
    if (this.pingIntervalMs <= 0 || this.disposed || this.revoked || this.ws !== sock) {
      return;
    }
    this.pingTimer = setTimeout(() => {
      this.pingTimer = null;
      if (this.disposed || this.revoked || this.ws !== sock) {
        return;
      }
      if (sock.readyState === WS_OPEN) {
        try {
          sock.send(JSON.stringify({ type: 'ping' }));
        } catch {
          // Ignore send failures; onclose handles recovery.
          return;
        }
        this.schedulePing(sock);
      }
    }, this.pingIntervalMs);
  }

  private teardownSocket(code?: number, reason?: string): void {
    this.clearPingTimer();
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

    let sock: SharedWebSocketLike;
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
      this.schedulePing(sock);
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
      const event = parsed as TEvent;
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
      this.clearPingTimer();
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
