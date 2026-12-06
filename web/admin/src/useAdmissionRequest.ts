import { useEffect, useRef, useState } from 'react';
import { ApiError, isAbortError } from './api';

const receipts = new Map<string, unknown>();

function remember(key: string, value?: unknown) {
  if (value !== undefined) receipts.set(key, value); else receipts.delete(key);
  try {
    if (value !== undefined) sessionStorage.setItem(key, JSON.stringify(value));
    else sessionStorage.removeItem(key);
  } catch { /* Keep the receipt in memory when session storage is unavailable. */ }
}

function loadPrevious<TInput>(key: string, isValid: (value: unknown) => value is TInput): TInput | undefined {
  try {
    const value: unknown = receipts.get(key) ?? JSON.parse(sessionStorage.getItem(key) ?? 'null');
    if (isValid(value)) return value;
  } catch { /* Invalid browser state is not a server result. */ }
  return undefined;
}

const isUnknownResult = (cause: unknown) =>
  !(cause instanceof ApiError) || cause.status === 0 || cause.status === 409 || cause.status >= 500
  || ['network_error', 'invalid_response', 'session_changed'].includes(cause.code);

export interface AdmissionRequestConfig<TInput, TReceipt> {
  storageKey: string;
  isValidStored: (value: unknown) => value is TInput;
  send: (input: TInput, options: { signal: AbortSignal }) => Promise<TReceipt>;
  formatNotice: (receipt: TReceipt) => string;
}

export function useAdmissionRequest<TInput, TReceipt>({
  storageKey,
  isValidStored,
  send,
  formatNotice,
}: AdmissionRequestConfig<TInput, TReceipt>) {
  const [pending, setPending] = useState<TInput | undefined>(() => loadPrevious(storageKey, isValidStored));
  const [receipt, setReceipt] = useState<TReceipt>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>();
  const [notice, setNotice] = useState('');
  const mutation = useRef<AbortController | undefined>(undefined);
  useEffect(() => () => mutation.current?.abort(), []);

  async function submit(input: TInput): Promise<boolean> {
    if (mutation.current) return false;
    const controller = new AbortController();
    mutation.current = controller;
    remember(storageKey, input);
    setPending(input);
    setBusy(true);
    setError(undefined);
    setNotice('');
    try {
      const value = await send(input, { signal: controller.signal });
      if (controller.signal.aborted) return false;
      remember(storageKey);
      setPending(undefined);
      setReceipt(value);
      setNotice(formatNotice(value));
      return true;
    } catch (cause) {
      if (!controller.signal.aborted && !isAbortError(cause)) {
        setError(cause);
        if (!isUnknownResult(cause)) {
          remember(storageKey);
          setPending(undefined);
        }
      }
      return false;
    } finally {
      if (mutation.current === controller) mutation.current = undefined;
      if (!controller.signal.aborted) setBusy(false);
    }
  }

  return { pending, receipt, busy, error, notice, submit };
}
