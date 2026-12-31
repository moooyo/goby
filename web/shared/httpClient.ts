// Shared protocol-neutral HTTP transport for Goby web frontends.
// Supports same-origin HttpOnly; SameSite=Lax session cookies (goby_session)
// alongside optional in-memory Bearer credentials for cross-origin or CLI callers.

export const CSRF_HEADER_NAME = 'X-Goby-CSRF';
export const CSRF_HEADER_VALUE = '1';

function isSafeMethod(method: string): boolean {
  const upper = method.trim().toUpperCase();
  return upper === 'GET' || upper === 'HEAD' || upper === 'OPTIONS';
}

export type FetchFn = (input: string, init?: RequestInit) => Promise<Response>;

export type ErrorFactory = (status: number, code: string, message: string) => ApiError;

export class ApiError extends Error {
  readonly status: number;
  readonly code: string;

  constructor(status: number, code: string, message: string, name = 'ApiError') {
    super(message);
    this.name = name;
    this.status = status;
    this.code = code;
  }
}

export interface HttpClientConfig {
  baseUrl?: string;
  fetchImpl?: FetchFn;
  onUnauthorized?: () => void;
  createError?: ErrorFactory;
  credentials?: RequestCredentials;
  cache?: RequestCache;
}

export interface HttpRequestOptions {
  signal?: AbortSignal;
  anonymous?: boolean;
  suppressUnauthorized?: boolean;
  headers?: Record<string, string>;
  keepalive?: boolean;
}

export type QueryParamValue =
  | string
  | number
  | boolean
  | readonly (string | number)[]
  | null
  | undefined;

export interface OperationSpec {
  readonly method: string;
  readonly path: string;
}

type SuccessStatus = 200 | 201 | 202 | 204;

export type OperationResponse<Op> = Op extends { responses: infer R }
  ? Extract<keyof R, SuccessStatus> extends never
    ? unknown
    : R[Extract<keyof R, SuccessStatus>]
  : unknown;

type HasRequiredKeys<T> = {
  [K in keyof T]-?: Record<never, never> extends Pick<T, K> ? never : K;
}[keyof T] extends never
  ? false
  : true;

type PathArg<Op> = Op extends { pathParams: infer P } ? { path: P } : { path?: never };

type QueryArg<Op> = Op extends { queryParams: infer Q }
  ? HasRequiredKeys<Q> extends true
    ? { query: Q }
    : { query?: Q }
  : { query?: never };

type BodyArg<Op> = 'requestBody' extends keyof Op
  ? undefined extends Op['requestBody']
    ? { body?: Exclude<Op['requestBody'], undefined> }
    : { body: Op['requestBody'] }
  : { body?: never };

export type OperationCallArgs<Op> = PathArg<Op> &
  QueryArg<Op> &
  BodyArg<Op> & {
    options?: HttpRequestOptions;
  };

export type OperationCaller<Ops> = <K extends keyof Ops>(
  opId: K,
  ...rest: Record<never, never> extends OperationCallArgs<Ops[K]>
    ? [args?: OperationCallArgs<Ops[K]>]
    : [args: OperationCallArgs<Ops[K]>]
) => Promise<OperationResponse<Ops[K]>>;

type OpPathParamKey<Op> = Op extends { pathParams: infer P } ? keyof P & string : never;
type OpBodyType<Op> = Op extends { requestBody: infer B } ? B : never;

export type OpNoArgs<Ops, K extends keyof Ops> = (
  signal?: AbortSignal,
) => Promise<OperationResponse<Ops[K]>>;

export type OpWithBody<Ops, K extends keyof Ops> = (
  body: OpBodyType<Ops[K]>,
  signal?: AbortSignal,
) => Promise<OperationResponse<Ops[K]>>;

export type OpById<Ops, K extends keyof Ops> = (
  id: number,
  signal?: AbortSignal,
) => Promise<OperationResponse<Ops[K]>>;

export type OpByIdBody<Ops, K extends keyof Ops> = (
  id: number,
  body: OpBodyType<Ops[K]>,
  signal?: AbortSignal,
) => Promise<OperationResponse<Ops[K]>>;

/** Typed 1-line operation binders eliminating repetitive SDK wrapper boilerplate. */
export interface OperationBinders<Ops> {
  noArgs<K extends keyof Ops>(
    opId: K,
    baseOptions?: Omit<HttpRequestOptions, 'signal'>,
  ): OpNoArgs<Ops, K>;
  withBody<K extends keyof Ops>(opId: K): OpWithBody<Ops, K>;
  byId<K extends keyof Ops>(
    opId: K,
    param: OpPathParamKey<Ops[K]>,
    validate?: (id: number) => number,
  ): OpById<Ops, K>;
  byIdBody<K extends keyof Ops>(
    opId: K,
    param: OpPathParamKey<Ops[K]>,
    validate?: (id: number) => number,
  ): OpByIdBody<Ops, K>;
}

export function createOperationBinders<Ops>(
  call: OperationCaller<Ops>,
): OperationBinders<Ops> {
  const invoke = call as (opId: keyof Ops, args?: Record<string, unknown>) => Promise<unknown>;
  return {
    noArgs: (opId, baseOptions) => (signal) =>
      invoke(opId, { options: baseOptions ? { ...baseOptions, signal } : { signal } }) as never,
    withBody: (opId) => (body, signal) =>
      invoke(opId, { body, options: { signal } }) as never,
    byId: (opId, param, validate) => async (id, signal) =>
      invoke(opId, {
        path: { [param]: validate ? validate(id) : id },
        options: { signal },
      }) as never,
    byIdBody: (opId, param, validate) => async (id, body, signal) =>
      invoke(opId, {
        path: { [param]: validate ? validate(id) : id },
        body,
        options: { signal },
      }) as never,
  };
}

interface ErrorEnvelopeLike {
  error?: {
    code?: string;
    message?: string;
  };
}

const defaultErrorFactory: ErrorFactory = (status, code, message) =>
  new ApiError(status, code, message);

export async function parseErrorResponse(
  resp: Response,
  createError: ErrorFactory = defaultErrorFactory,
): Promise<ApiError> {
  let raw = '';
  try {
    raw = await resp.text();
  } catch {
    // Keep HTTP status fallback when response body cannot be read.
  }
  if (raw) {
    try {
      const parsed = JSON.parse(raw) as ErrorEnvelopeLike;
      if (parsed?.error && (parsed.error.message || parsed.error.code)) {
        return createError(
          resp.status,
          parsed.error.code ?? `http_${resp.status}`,
          parsed.error.message ?? `HTTP ${resp.status}`,
        );
      }
    } catch {
      // Fall through to raw text body when error payload is non-JSON.
    }
  }
  return createError(
    resp.status,
    `http_${resp.status}`,
    raw.trim() || `Request failed with HTTP ${resp.status}`,
  );
}

export function trimNonEmpty(value?: string): string | undefined {
  if (typeof value !== 'string') return undefined;
  const trimmed = value.trim();
  return trimmed.length > 0 ? trimmed : undefined;
}

export function positiveInt(value?: number): number | undefined {
  if (typeof value !== 'number' || !Number.isFinite(value) || value <= 0) {
    return undefined;
  }
  return Math.floor(value);
}

export function nonNegativeInt(value?: number): number | undefined {
  if (typeof value !== 'number' || !Number.isFinite(value) || value < 0) {
    return undefined;
  }
  return Math.floor(value);
}

export function buildPathWithQuery(
  path: string,
  query: Record<string, QueryParamValue>,
): string {
  const params = new URLSearchParams();
  for (const [key, value] of Object.entries(query)) {
    if (value === undefined || value === null) continue;
    if (Array.isArray(value)) {
      const parts: string[] = [];
      for (const item of value) {
        if (typeof item === 'string') {
          const trimmed = item.trim();
          if (trimmed) parts.push(trimmed);
        } else if (typeof item === 'number' && Number.isFinite(item)) {
          parts.push(String(item));
        }
      }
      if (parts.length > 0) {
        params.set(key, parts.join(','));
      }
    } else if (typeof value === 'boolean') {
      params.set(key, String(value));
    } else if (typeof value === 'number') {
      if (Number.isFinite(value)) {
        params.set(key, String(value));
      }
    } else if (typeof value === 'string' && value.length > 0) {
      params.set(key, value);
    }
  }
  const qs = params.toString();
  return qs ? `${path}?${qs}` : path;
}

export function interpolatePath(
  template: string,
  params?: Record<string, string | number>,
): string {
  if (!params) {
    return template;
  }
  return template.replace(/\{([^}]+)\}/g, (_match, key: string) => {
    const value = params[key];
    if (value === undefined || value === null) {
      throw new Error(`Missing required path parameter: ${key}`);
    }
    return encodeURIComponent(String(value));
  });
}

export function buildOperationPath(
  template: string,
  path?: Record<string, string | number>,
  query?: Record<string, QueryParamValue>,
): string {
  const resolved = interpolatePath(template, path);
  return query ? buildPathWithQuery(resolved, query) : resolved;
}

export class HttpClient {
  private readonly baseUrl: string;
  private readonly fetchImpl?: FetchFn;
  private readonly createError: ErrorFactory;
  private credentials: RequestCredentials;
  private readonly cache?: RequestCache;
  private bearerToken: string | null = null;
  private cookieAuth = false;
  private authEpoch = 0;
  private onUnauthorized?: () => void;

  constructor(config: HttpClientConfig = {}) {
    this.baseUrl = (config.baseUrl ?? '').replace(/\/+$/, '');
    this.fetchImpl = config.fetchImpl;
    this.onUnauthorized = config.onUnauthorized;
    this.createError = config.createError ?? defaultErrorFactory;
    this.credentials = config.credentials ?? 'same-origin';
    this.cache = config.cache;
  }

  getBaseUrl(): string {
    return this.baseUrl;
  }

  getCredentials(): RequestCredentials {
    return this.credentials;
  }

  setCredentials(credentials: RequestCredentials): void {
    this.credentials = credentials;
  }

  getToken(): string | null {
    return this.bearerToken;
  }

  hasToken(): boolean {
    return this.bearerToken !== null && this.bearerToken.length > 0;
  }

  setToken(token: string | null): void {
    const next = token && token.trim().length > 0 ? token.trim() : null;
    if (next !== this.bearerToken) {
      this.bearerToken = next;
      this.authEpoch += 1;
    }
  }

  hasCookieAuth(): boolean {
    return this.cookieAuth;
  }

  setCookieAuth(active: boolean): void {
    if (active || active !== this.cookieAuth) {
      this.cookieAuth = active;
      this.authEpoch += 1;
    }
  }

  hasAuth(): boolean {
    return this.hasToken() || this.cookieAuth;
  }

  getAuthEpoch(): number {
    return this.authEpoch;
  }

  setUnauthorizedHandler(handler: (() => void) | undefined): void {
    this.onUnauthorized = handler;
  }

  private isSameOriginTarget(locationOrigin?: string): boolean {
    if (!this.baseUrl) {
      return true;
    }
    const locOrigin =
      locationOrigin ||
      (typeof location !== 'undefined' && location.origin ? location.origin : '');
    if (!locOrigin) {
      return false;
    }
    try {
      return new URL(this.baseUrl).origin === new URL(locOrigin).origin;
    } catch {
      return false;
    }
  }

  buildEventsUrl(locationOrigin?: string): string | null {
    if (!this.bearerToken && !this.cookieAuth) {
      return null;
    }
    const origin =
      this.baseUrl ||
      locationOrigin ||
      (typeof location !== 'undefined' && location.origin ? location.origin : '');
    if (!origin) {
      return null;
    }
    const httpOrigin = origin.replace(/\/+$/, '');
    // Same-origin EventSource sends the HttpOnly goby_session cookie automatically,
    // avoiding ?access_token= query string leakage. Fall back to ?access_token= only
    // when cross-origin or credentials are explicitly omitted.
    if (this.credentials !== 'omit' && this.isSameOriginTarget(locationOrigin)) {
      return `${httpOrigin}/api/v1/events`;
    }
    if (!this.bearerToken) {
      return null;
    }
    return `${httpOrigin}/api/v1/events?access_token=${encodeURIComponent(this.bearerToken)}`;
  }

  async requestRaw(
    method: string,
    path: string,
    body?: BodyInit,
    options: HttpRequestOptions = {},
  ): Promise<Response> {
    const headers: Record<string, string> = { ...options.headers };
    if (!isSafeMethod(method)) {
      headers[CSRF_HEADER_NAME] = CSRF_HEADER_VALUE;
    }
    if (!options.anonymous && this.bearerToken) {
      headers.Authorization = `Bearer ${this.bearerToken}`;
    }

    const init: RequestInit = {
      method,
      headers,
      body,
      credentials: this.credentials,
    };
    if (options.signal !== undefined) init.signal = options.signal;
    if (options.keepalive !== undefined) init.keepalive = options.keepalive;
    if (this.cache !== undefined) init.cache = this.cache;

    const reqAuthEpoch = this.authEpoch;
    const doFetch: FetchFn = this.fetchImpl ?? ((input, reqInit) => globalThis.fetch(input, reqInit));
    const resp = await doFetch(`${this.baseUrl}${path}`, init);
    if (!resp.ok) {
      const error = await parseErrorResponse(resp, this.createError);
      if (
        !options.anonymous &&
        !options.suppressUnauthorized &&
        this.authEpoch === reqAuthEpoch
      ) {
        const isUnauthorized =
          (resp.status === 401 && error.code !== 'invalid_password') ||
          (resp.status === 403 && error.code === 'user_disabled');
        if (isUnauthorized) {
          this.onUnauthorized?.();
        }
      }
      throw error;
    }
    return resp;
  }

  async requestJson<T>(
    method: string,
    path: string,
    body?: unknown,
    options: HttpRequestOptions = {},
  ): Promise<T> {
    const headers: Record<string, string> = {
      Accept: 'application/json',
      ...(body !== undefined ? { 'Content-Type': 'application/json' } : {}),
      ...options.headers,
    };
    const serialized = body !== undefined ? JSON.stringify(body) : undefined;
    const resp = await this.requestRaw(method, path, serialized, {
      ...options,
      headers,
    });
    if (resp.status === 204) {
      return undefined as T;
    }
    return (await resp.json()) as T;
  }

  async requestVoid(
    method: string,
    path: string,
    body?: unknown,
    options: HttpRequestOptions = {},
  ): Promise<void> {
    const headers: Record<string, string> = {
      Accept: 'application/json',
      ...(body !== undefined ? { 'Content-Type': 'application/json' } : {}),
      ...options.headers,
    };
    const serialized = body !== undefined ? JSON.stringify(body) : undefined;
    await this.requestRaw(method, path, serialized, {
      ...options,
      headers,
    });
  }

  async requestText(
    method: string,
    path: string,
    options: HttpRequestOptions = {},
  ): Promise<string> {
    const resp = await this.requestRaw(method, path, undefined, options);
    return resp.text();
  }

  async requestBlob(
    method: string,
    path: string,
    options: HttpRequestOptions = {},
  ): Promise<Blob> {
    const resp = await this.requestRaw(method, path, undefined, options);
    return resp.blob();
  }

  callOp<Ops, K extends keyof Ops>(
    specs: { readonly [P in keyof Ops]: OperationSpec },
    opId: K,
    ...rest: Record<never, never> extends OperationCallArgs<Ops[K]>
      ? [args?: OperationCallArgs<Ops[K]>]
      : [args: OperationCallArgs<Ops[K]>]
  ): Promise<OperationResponse<Ops[K]>> {
    const spec = specs[opId];
    const args = rest[0] as
      | {
          path?: Record<string, string | number>;
          query?: Record<string, QueryParamValue>;
          body?: unknown;
          options?: HttpRequestOptions;
        }
      | undefined;
    const urlPath = buildOperationPath(spec.path, args?.path, args?.query);
    return this.requestJson<OperationResponse<Ops[K]>>(
      spec.method,
      urlPath,
      args?.body,
      args?.options,
    );
  }

  op<Ops>(specs: { readonly [P in keyof Ops]: OperationSpec }): OperationCaller<Ops> {
    return (opId, ...rest) => this.callOp<Ops, typeof opId>(specs, opId, ...rest);
  }

  sendJsonKeepalive(
    path: string,
    body: unknown,
    options: Omit<HttpRequestOptions, 'keepalive'> = {},
  ): void {
    if (!options.anonymous && !this.bearerToken && !this.cookieAuth) {
      return;
    }
    const headers: Record<string, string> = {
      Accept: 'application/json',
      'Content-Type': 'application/json',
      ...options.headers,
      [CSRF_HEADER_NAME]: CSRF_HEADER_VALUE,
    };
    if (!options.anonymous && this.bearerToken) {
      headers.Authorization = `Bearer ${this.bearerToken}`;
    }
    try {
      const doFetch: FetchFn =
        this.fetchImpl ?? ((input, reqInit) => globalThis.fetch(input, reqInit));
      void doFetch(`${this.baseUrl}${path}`, {
        method: 'POST',
        headers,
        body: JSON.stringify(body),
        credentials: this.credentials,
        keepalive: true,
      }).catch(() => undefined);
    } catch {
      // Ignore best-effort unload errors.
    }
  }
}
