export const NATIVE_HLS_STARTUP_RETRY_MS = 1_000;
const recoveryBudgetMs = 6_000;

// The same-element behavior is qualified on desktop Safari. A desktop-style
// iPad user agent alone does not distinguish it from a Mac.
export function supportsNativeHLSStartupRecovery(): boolean {
  const { userAgent, maxTouchPoints } = navigator;
  return maxTouchPoints <= 1 && /\bMacintosh;/.test(userAgent) && /\bVersion\/\d+.*\bSafari\//.test(userAgent);
}

type StartupOptions = {
  current: () => boolean;
  claim: (signal: AbortSignal) => Promise<boolean>;
  onPending: () => void;
  onFailure: (reattached: boolean) => void;
};

// Owns only the automatic reselection. The caller still owns playback, the
// original URL and the readiness check (including a requested resume seek).
export function nativeHLSStartupRecovery(video: HTMLVideoElement, master: string, options: StartupOptions) {
  let phase: 'initial' | 'claiming' | 'reattached' | 'finished' = 'initial';
  let deadline = 0;
  let claim: AbortController | undefined;
  let expiry: ReturnType<typeof setTimeout> | undefined;
  let retry: ReturnType<typeof setTimeout> | undefined;
  const ownsResource = () => video.src === master && (!video.currentSrc || video.currentSrc === master);
  const current = () => options.current() && ownsResource();
  const dispose = () => {
    phase = 'finished';
    clearTimeout(expiry);
    clearTimeout(retry);
    claim?.abort();
  };
  const fail = () => {
    if (phase !== 'claiming' && phase !== 'reattached') return;
    const reattached = phase === 'reattached';
    dispose();
    if (options.current()) options.onFailure(reattached);
  };
  const handleError = () => {
    if (!current() || !video.error) return false;
    if (phase === 'claiming') return true; // Parallel initial requests may report the same failure.
    if (phase === 'reattached') { fail(); return true; }
    if (phase !== 'initial' || video.error.code !== MediaError.MEDIA_ERR_SRC_NOT_SUPPORTED ||
        video.readyState >= HTMLMediaElement.HAVE_METADATA) return false;

    phase = 'claiming';
    deadline = performance.now() + recoveryBudgetMs;
    claim = new AbortController();
    expiry = setTimeout(fail, recoveryBudgetMs);
    options.onPending();
    void options.claim(claim.signal).then(granted => {
      if (phase !== 'claiming') return;
      if (!current()) { fail(); return; }
      if (!granted || performance.now() + NATIVE_HLS_STARTUP_RETRY_MS >= deadline) { fail(); return; }
      retry = setTimeout(() => {
        if (phase !== 'claiming') return;
        if (!current()) { fail(); return; }
        if (performance.now() >= deadline) { fail(); return; }
        phase = 'reattached';
        // WebKit reselects the resource on the existing element. Keep removal,
        // reassignment and load together, without changing the signed URL.
        try {
          const rate = video.playbackRate;
          video.removeAttribute('src');
          video.src = master;
          video.load();
          if (video.playbackRate !== rate) video.playbackRate = rate;
        } catch { fail(); }
      }, NATIVE_HLS_STARTUP_RETRY_MS);
    }, fail);
    return true;
  };
  return {
    get claiming() { return phase === 'claiming'; },
    get pending() { return phase === 'claiming' || phase === 'reattached'; },
    complete() {
      // A readiness event can run before an overdue deadline timer.
      if (phase === 'reattached' && performance.now() >= deadline) {
        fail();
        return false;
      }
      dispose();
      return true;
    },
    dispose, handleError,
  };
}
