import { useCallback, useEffect, useRef, useState } from 'react';
import type { IconName } from '../../components/Icons';
import { CHROME_AUTO_HIDE_MS, HUD_FEEDBACK_MS, type HudFeedback } from './types.ts';

export function usePlayerChrome(canAutoHide: boolean) {
  const [chromeIdle, setChromeIdle] = useState(false);
  const [hudFeedback, setHudFeedback] = useState<HudFeedback | null>(null);

  const idleTimerRef = useRef<number | null>(null);
  const hudTimerRef = useRef<number | null>(null);
  const hudSeqRef = useRef<number>(0);
  const canAutoHideRef = useRef(canAutoHide);
  canAutoHideRef.current = canAutoHide;

  const flashHud = useCallback((label: string, icon?: IconName) => {
    hudSeqRef.current += 1;
    setHudFeedback({ id: hudSeqRef.current, label, icon });
    if (hudTimerRef.current !== null) {
      window.clearTimeout(hudTimerRef.current);
    }
    hudTimerRef.current = window.setTimeout(() => {
      hudTimerRef.current = null;
      setHudFeedback(null);
    }, HUD_FEEDBACK_MS);
  }, []);

  const wakeChrome = useCallback(() => {
    setChromeIdle(false);
    if (idleTimerRef.current !== null) {
      window.clearTimeout(idleTimerRef.current);
      idleTimerRef.current = null;
    }
    if (canAutoHideRef.current) {
      idleTimerRef.current = window.setTimeout(() => {
        idleTimerRef.current = null;
        if (canAutoHideRef.current) {
          setChromeIdle(true);
        }
      }, CHROME_AUTO_HIDE_MS);
    }
  }, []);

  const toggleChromeIdleOnTap = useCallback(() => {
    setChromeIdle((idle) => {
      const nextIdle = !idle;
      if (!nextIdle && canAutoHideRef.current) {
        if (idleTimerRef.current !== null) {
          window.clearTimeout(idleTimerRef.current);
        }
        idleTimerRef.current = window.setTimeout(() => {
          idleTimerRef.current = null;
          if (canAutoHideRef.current) {
            setChromeIdle(true);
          }
        }, CHROME_AUTO_HIDE_MS);
      }
      return nextIdle;
    });
  }, []);

  useEffect(() => {
    if (!canAutoHide) {
      setChromeIdle(false);
      if (idleTimerRef.current !== null) {
        window.clearTimeout(idleTimerRef.current);
        idleTimerRef.current = null;
      }
      return;
    }
    if (idleTimerRef.current !== null) {
      window.clearTimeout(idleTimerRef.current);
    }
    idleTimerRef.current = window.setTimeout(() => {
      idleTimerRef.current = null;
      if (canAutoHideRef.current) {
        setChromeIdle(true);
      }
    }, CHROME_AUTO_HIDE_MS);
    return () => {
      if (idleTimerRef.current !== null) {
        window.clearTimeout(idleTimerRef.current);
        idleTimerRef.current = null;
      }
    };
  }, [canAutoHide]);

  useEffect(() => {
    return () => {
      if (idleTimerRef.current !== null) {
        window.clearTimeout(idleTimerRef.current);
        idleTimerRef.current = null;
      }
      if (hudTimerRef.current !== null) {
        window.clearTimeout(hudTimerRef.current);
        hudTimerRef.current = null;
      }
    };
  }, []);

  const isChromeHidden = canAutoHide && chromeIdle;

  return {
    hudFeedback,
    flashHud,
    isChromeHidden,
    wakeChrome,
    toggleChromeIdleOnTap,
  };
}
