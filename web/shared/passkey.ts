// Zero-dependency browser WebAuthn Passkey helpers shared by web/player and web/admin.

import { ApiError } from './httpClient.ts';

export function base64UrlToUint8Array(input: string): Uint8Array {
  const normalized = input.trim().replace(/-/g, '+').replace(/_/g, '/').replace(/=+$/, '');
  const padLen = (4 - (normalized.length % 4)) % 4;
  const padded = normalized + '='.repeat(padLen);
  const binary = atob(padded);
  const out = new Uint8Array(binary.length);
  for (let i = 0; i < binary.length; i += 1) {
    out[i] = binary.charCodeAt(i);
  }
  return out;
}

export function uint8ArrayToBase64Url(input: ArrayBuffer | ArrayBufferView): string {
  const bytes = ArrayBuffer.isView(input)
    ? new Uint8Array(input.buffer, input.byteOffset, input.byteLength)
    : new Uint8Array(input);
  let binary = '';
  for (let i = 0; i < bytes.length; i += 1) {
    binary += String.fromCharCode(bytes[i]!);
  }
  return btoa(binary).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/g, '');
}

const DOMAIN_LABEL_RE = /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/;
const NUMERIC_LABEL_RE = /^(?:\d+|0x[0-9a-f]+)$/i;

export function isWebAuthnDomainHostname(hostname: string): boolean {
  const host = hostname.trim().toLowerCase();
  if (!host || host.length > 253) {
    return false;
  }
  if (host === 'localhost') {
    return true;
  }
  if (host.startsWith('[') || host.includes(':') || host.startsWith('.') || host.endsWith('.')) {
    return false;
  }
  const labels = host.split('.');
  if (labels.length < 2) {
    return false;
  }
  for (const label of labels) {
    if (!DOMAIN_LABEL_RE.test(label)) {
      return false;
    }
  }
  // Reject dotted-decimal, octal, and hex numeric IPv4 literals (e.g. 127.0.0.1, 127.1, 127.0x1).
  if (NUMERIC_LABEL_RE.test(labels[labels.length - 1]!)) {
    return false;
  }
  return true;
}

export function isPasskeySupported(): boolean {
  if (
    typeof window === 'undefined' ||
    typeof window.PublicKeyCredential === 'undefined' ||
    typeof navigator === 'undefined' ||
    !navigator.credentials ||
    typeof navigator.credentials.create !== 'function' ||
    typeof navigator.credentials.get !== 'function'
  ) {
    return false;
  }
  if (window.isSecureContext !== true) {
    return false;
  }
  const protocol = window.location?.protocol ?? '';
  const hostname = (window.location?.hostname ?? '').trim().toLowerCase();
  if (!isWebAuthnDomainHostname(hostname)) {
    return false;
  }
  if (protocol === 'https:') {
    return true;
  }
  if (protocol === 'http:') {
    return hostname === 'localhost' || hostname.endsWith('.localhost');
  }
  return false;
}

export function assertPasskeySupported(): void {
  if (!isPasskeySupported()) {
    throw Object.assign(new Error('WebAuthn passkeys are not supported in this browser context.'), {
      name: 'PasskeyUnsupportedError',
    });
  }
}

function errorName(err: unknown): string {
  if (!err || typeof err !== 'object' || !('name' in err)) {
    return '';
  }
  return String((err as { name?: unknown }).name ?? '');
}

export function isPasskeyCancelledError(err: unknown): boolean {
  const name = errorName(err);
  return name === 'AbortError' || name === 'NotAllowedError';
}

export function isPasskeyAlreadyRegisteredError(err: unknown): boolean {
  return errorName(err) === 'InvalidStateError';
}

export function isPasskeyUnsupportedError(err: unknown): boolean {
  return errorName(err) === 'PasskeyUnsupportedError';
}

export function formatPasswordLoginError(
  err: unknown,
  passkeySupported: boolean,
  fallback = '暂时无法登录，请检查服务器连接后重试。',
): string {
  if (err instanceof ApiError) {
    if (err.status === 401) {
      return '用户名或密码不正确。';
    }
    if (err.status === 403 && err.code === 'admin_required') {
      return '此账户没有服务器管理员权限。';
    }
    if (err.status === 403 && err.code === 'passkey_required') {
      return passkeySupported
        ? '该账号已启用 Passkey 无密码登录，请点击下方「使用 Passkey 登录」。'
        : '该账号已启用 Passkey 无密码登录，请通过 HTTPS 域名（或 localhost）在支持 Passkey 的浏览器中打开页面后再登录。';
    }
    if (err.status === 403 && err.code === 'user_disabled') {
      return '该账户已被停用，无法登录。';
    }
    if (err.status === 403 && err.code === 'session_limit_reached') {
      return '已达到最大同时登录设备数上限。';
    }
    if (err.status === 403) {
      return '账号已停用，或已达到登录设备上限。';
    }
    if (err.status === 429) {
      return '登录尝试过于频繁，请稍后再试。';
    }
    if (err.status === 503) {
      return '服务器暂不可用，请稍后再试。';
    }
  }
  if (errorName(err) === 'AbortError') {
    return '登录已取消，请重试。';
  }
  return fallback;
}

export function formatPasskeyLoginError(err: unknown): string {
  if (isPasskeyCancelledError(err)) {
    return '已取消 Passkey 验证。';
  }
  if (isPasskeyUnsupportedError(err)) {
    return '当前浏览器或访问地址不支持 Passkey。';
  }
  if (err instanceof ApiError) {
    if (err.status === 400 && /WebAuthn origin/i.test(err.message)) {
      return '当前访问地址无法完成 Passkey 验证，请通过 HTTPS 域名（或 localhost）访问。';
    }
    if (err.status === 401 && err.code === 'invalid_challenge') {
      return 'Passkey 验证已超时或已失效，请重新点击登录。';
    }
    if (err.status === 401) {
      return 'Passkey 验证未通过，请确认该通行密钥已绑定到此服务器。';
    }
    if (err.status === 403 && err.code === 'admin_required') {
      return '此账户没有服务器管理员权限。';
    }
    if (err.status === 403 && err.code === 'passkey_cloned') {
      return '检测到该 Passkey 计数器异常（疑似克隆密钥），请联系管理员清除并重新绑定。';
    }
    if (err.status === 403 && err.code === 'user_disabled') {
      return '该账户已被停用，无法登录。';
    }
    if (err.status === 403 && err.code === 'session_limit_reached') {
      return '已达到最大同时登录设备数上限。';
    }
    if (err.status === 403) {
      return '账号已停用，或已达到登录设备上限。';
    }
    if (err.status === 429) {
      return '登录尝试过于频繁，请稍后再试。';
    }
    if (err.status === 503) {
      return '服务器暂不可用，请稍后再试。';
    }
  }
  return '无法完成 Passkey 登录，请稍后重试。';
}

function unwrapPublicKeyOptions(raw: Record<string, unknown>): Record<string, unknown> {
  const inner = raw.publicKey;
  if (inner && typeof inner === 'object' && !Array.isArray(inner)) {
    return inner as Record<string, unknown>;
  }
  return raw;
}

function decodeCredentialDescriptors(
  rawList: unknown,
): PublicKeyCredentialDescriptor[] | undefined {
  if (!Array.isArray(rawList)) {
    return undefined;
  }
  const out: PublicKeyCredentialDescriptor[] = [];
  for (const item of rawList) {
    if (!item || typeof item !== 'object') continue;
    const rec = item as Record<string, unknown>;
    if (typeof rec.id !== 'string' || typeof rec.type !== 'string') continue;
    const desc: PublicKeyCredentialDescriptor = {
      type: rec.type as PublicKeyCredentialType,
      id: base64UrlToUint8Array(rec.id) as BufferSource,
    };
    if (Array.isArray(rec.transports)) {
      desc.transports = rec.transports.filter(
        (t): t is AuthenticatorTransport => typeof t === 'string',
      );
    }
    out.push(desc);
  }
  return out;
}

export function prepareCreationOptions(
  raw: Record<string, unknown>,
): PublicKeyCredentialCreationOptions {
  const src = unwrapPublicKeyOptions(raw);
  const userObj = (src.user ?? {}) as Record<string, unknown>;
  if (typeof src.challenge !== 'string' || typeof userObj.id !== 'string') {
    throw new Error('Invalid Passkey registration options from server.');
  }
  const publicKey: PublicKeyCredentialCreationOptions = {
    ...(src as unknown as PublicKeyCredentialCreationOptions),
    challenge: base64UrlToUint8Array(src.challenge) as BufferSource,
    user: {
      ...(userObj as unknown as PublicKeyCredentialUserEntity),
      id: base64UrlToUint8Array(userObj.id) as BufferSource,
    },
  };
  const exclude = decodeCredentialDescriptors(src.excludeCredentials);
  if (exclude) {
    publicKey.excludeCredentials = exclude;
  } else {
    delete publicKey.excludeCredentials;
  }
  return publicKey;
}

export function prepareRequestOptions(
  raw: Record<string, unknown>,
): PublicKeyCredentialRequestOptions {
  const src = unwrapPublicKeyOptions(raw);
  if (typeof src.challenge !== 'string') {
    throw new Error('Invalid Passkey login options from server.');
  }
  const publicKey: PublicKeyCredentialRequestOptions = {
    ...(src as unknown as PublicKeyCredentialRequestOptions),
    challenge: base64UrlToUint8Array(src.challenge) as BufferSource,
  };
  const allow = decodeCredentialDescriptors(src.allowCredentials);
  if (allow) {
    publicKey.allowCredentials = allow;
  } else {
    delete publicKey.allowCredentials;
  }
  return publicKey;
}

function buildCredentialEnvelope(
  cred: PublicKeyCredential,
  response: Record<string, unknown>,
): Record<string, unknown> {
  const payload: Record<string, unknown> = {
    id: cred.id,
    rawId: uint8ArrayToBase64Url(cred.rawId),
    type: cred.type,
    response,
    clientExtensionResults:
      typeof cred.getClientExtensionResults === 'function'
        ? cred.getClientExtensionResults()
        : {},
  };
  if (cred.authenticatorAttachment) {
    payload.authenticatorAttachment = cred.authenticatorAttachment;
  }
  return payload;
}

export function serializeCreationCredential(
  cred: PublicKeyCredential,
): Record<string, unknown> {
  const response = cred.response as AuthenticatorAttestationResponse;
  const transports =
    typeof response.getTransports === 'function' ? response.getTransports() : [];
  return buildCredentialEnvelope(cred, {
    clientDataJSON: uint8ArrayToBase64Url(response.clientDataJSON),
    attestationObject: uint8ArrayToBase64Url(response.attestationObject),
    ...(transports.length > 0 ? { transports } : {}),
  });
}

export function serializeAssertionCredential(
  cred: PublicKeyCredential,
): Record<string, unknown> {
  const response = cred.response as AuthenticatorAssertionResponse;
  const responseObj: Record<string, unknown> = {
    clientDataJSON: uint8ArrayToBase64Url(response.clientDataJSON),
    authenticatorData: uint8ArrayToBase64Url(response.authenticatorData),
    signature: uint8ArrayToBase64Url(response.signature),
  };
  if (response.userHandle && response.userHandle.byteLength > 0) {
    responseObj.userHandle = uint8ArrayToBase64Url(response.userHandle);
  }
  return buildCredentialEnvelope(cred, responseObj);
}

export async function createPasskeyCredential(
  options: Record<string, unknown>,
  signal?: AbortSignal,
): Promise<Record<string, unknown>> {
  assertPasskeySupported();
  const publicKey = prepareCreationOptions(options);
  const created = await navigator.credentials.create({ publicKey, signal });
  if (!created || created.type !== 'public-key') {
    throw new Error('Failed to create passkey credential.');
  }
  return serializeCreationCredential(created as PublicKeyCredential);
}

export async function getPasskeyCredential(
  options: Record<string, unknown>,
  signal?: AbortSignal,
): Promise<Record<string, unknown>> {
  assertPasskeySupported();
  const publicKey = prepareRequestOptions(options);
  const assertion = await navigator.credentials.get({ publicKey, signal });
  if (!assertion || assertion.type !== 'public-key') {
    throw new Error('Failed to obtain passkey assertion.');
  }
  return serializeAssertionCredential(assertion as PublicKeyCredential);
}
