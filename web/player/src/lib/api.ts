// Consumer Player Native API v1 client wrapper around web/shared/nativeSdk.ts.
// 100% protocol-neutral: uses ONLY /api/v1/* and /media/v1/* with millisecond timestamps.

import {
  GobyNativeClientBase,
  type MeResponse,
  type NativeUser,
} from '../../../shared/nativeSdk.ts';

export * from '../../../shared/nativeSdk.ts';

const SESSION_STORAGE_KEY = 'goby.player.native.session.v1';
const DEVICE_STORAGE_KEY = 'goby.player.device.v1';
const CLIENT_NAME = 'goby-web-player';

export interface PlayerAuthSession {
  token: string;
  sessionId: number;
  user: NativeUser;
}

interface StorageLike {
  getItem(key: string): string | null;
  setItem(key: string, value: string): void;
  removeItem(key: string): void;
}

function getLocalStorage(): StorageLike | null {
  try {
    const ls = (globalThis as { localStorage?: StorageLike }).localStorage;
    if (ls && typeof ls.getItem === 'function' && typeof ls.setItem === 'function') {
      return ls;
    }
  } catch {
    return null;
  }
  return null;
}

function emitSessionChanged(): void {
  const win = (globalThis as { window?: { dispatchEvent?: (ev: Event) => boolean } }).window;
  if (win && typeof win.dispatchEvent === 'function' && typeof Event === 'function') {
    win.dispatchEvent(new Event('goby:session'));
  }
}

function getOrCreateDeviceId(storage: StorageLike | null): string {
  const existing = storage?.getItem(DEVICE_STORAGE_KEY);
  if (existing && existing.trim().length > 0) {
    return existing;
  }
  const randomPart =
    typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function'
      ? crypto.randomUUID()
      : `web-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 10)}`;
  storage?.setItem(DEVICE_STORAGE_KEY, randomPart);
  return randomPart;
}

function loadStoredSession(storage: StorageLike | null): PlayerAuthSession | null {
  const raw = storage?.getItem(SESSION_STORAGE_KEY);
  if (!raw) return null;
  try {
    const parsed = JSON.parse(raw) as Partial<PlayerAuthSession>;
    if (
      typeof parsed.token === 'string' &&
      parsed.token.length > 0 &&
      typeof parsed.sessionId === 'number' &&
      parsed.user &&
      typeof parsed.user.id === 'number' &&
      typeof parsed.user.username === 'string'
    ) {
      return {
        token: parsed.token,
        sessionId: parsed.sessionId,
        user: parsed.user,
      };
    }
  } catch {
    // Discard malformed local session data.
  }
  storage?.removeItem(SESSION_STORAGE_KEY);
  return null;
}

export class PlayerApiClient extends GobyNativeClientBase {
  private readonly storage: StorageLike | null;
  private session: PlayerAuthSession | null;

  constructor(baseUrl = '', storage: StorageLike | null = getLocalStorage()) {
    super(baseUrl);
    this.storage = storage;
    this.session = loadStoredSession(storage);
    if (this.session) {
      this.setToken(this.session.token);
    }
    this.setUnauthorizedHandler(() => {
      this.clearSession();
    });
  }

  getSession(): PlayerAuthSession | null {
    return this.session;
  }

  setSession(next: PlayerAuthSession | null): void {
    this.session = next;
    this.setToken(next?.token ?? null);
    if (next) {
      this.storage?.setItem(SESSION_STORAGE_KEY, JSON.stringify(next));
    } else {
      this.storage?.removeItem(SESSION_STORAGE_KEY);
    }
    emitSessionChanged();
  }

  clearSession(): void {
    if (this.session === null && this.getToken() === null) {
      return;
    }
    this.setSession(null);
  }

  async login(username: string, password: string, signal?: AbortSignal): Promise<PlayerAuthSession> {
    const deviceId = getOrCreateDeviceId(this.storage);
    const res = await this.authenticate(username.trim(), password, CLIENT_NAME, deviceId, signal);
    const next: PlayerAuthSession = {
      token: res.access_token,
      sessionId: res.session_id,
      user: res.user,
    };
    this.setSession(next);
    return next;
  }

  override async logout(signal?: AbortSignal): Promise<void> {
    try {
      await super.logout(signal);
    } finally {
      this.setSession(null);
    }
  }

  override async getMe(signal?: AbortSignal): Promise<MeResponse> {
    const me = await super.getMe(signal);
    if (this.session) {
      const updated: PlayerAuthSession = {
        ...this.session,
        sessionId: me.session_id,
        user: me.user,
      };
      this.session = updated;
      this.storage?.setItem(SESSION_STORAGE_KEY, JSON.stringify(updated));
    }
    return me;
  }

  async changePassword(
    currentPassword: string,
    newPassword: string,
    signal?: AbortSignal,
  ): Promise<PlayerAuthSession> {
    const res = await this.changeOwnPassword(currentPassword, newPassword, signal);
    const next: PlayerAuthSession = {
      token: res.access_token,
      sessionId: res.session_id,
      user: res.user,
    };
    this.setSession(next);
    return next;
  }

  async updatePreferences(
    uiPrefs: Record<string, unknown>,
    signal?: AbortSignal,
  ): Promise<MeResponse> {
    const res = await this.updateOwnPreferences(uiPrefs, signal);
    if (this.session) {
      const updated: PlayerAuthSession = {
        ...this.session,
        sessionId: res.session_id,
        user: res.user,
      };
      this.setSession(updated);
    }
    return res;
  }
}

export const api = new PlayerApiClient();
