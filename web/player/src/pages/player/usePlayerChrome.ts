import { useCallback, useEffect, useRef, useState } from 'react';
import type { IconName } from '../../components/Icons';
import { CHROME_AUTO_HIDE_MS, HUD_FEEDBACK_MS, type HudFeedback } from './types.ts';

export function usePlayerChrome(canAutoHide: boolean, allowManualHide = true) {
  const [chromeIdle, setChromeIdle] = useState(false);
  const [manualHidden, setManualHidden] = useState(false);
  const [hudFeedback, setHudFeedback] = useState<HudFeedback | null>(null);

  const idleTimerRef = useRef<number | null>(null);
  const hudTimerRef = useRef<number | null>(null);
  const hudSeqRef = useRef<number>(0);
  const canAutoHideRef = useRef(canAutoHide);
  canAutoHideRef.current = canAutoHide;
  const allowManualHideRef = useRef(allowManualHide);
  allowManualHideRef.current = allowManualHide;
  const isChromeHiddenRef = useRef(false);

  const flashHud = useCallback(
    (label: string, icon?: IconName, position: 'center' | 'left' | 'right' = 'center') => {
      hudSeqRef.current += 1;
      setHudFeedback({ id: hudSeqRef.current, label, icon, position });
      if (hudTimerRef.current !== null) {
        window.clearTimeout(hudTimerRef.current);
      }
      hudTimerRef.current = window.setTimeout(() => {
        hudTimerRef.current = null;
        setHudFeedback(null);
      }, HUD_FEEDBACK_MS);
    },
    [],
  );

  const wakeChrome = useCallback(() => {
    setChromeIdle(false);
    setManualHidden(false);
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
    if (!allowManualHideRef.current) {
      wakeChrome();
      return;
    }
    const currentlyHidden = isChromeHiddenRef.current;
    if (idleTimerRef.current !== null) {
      window.clearTimeout(idleTimerRef.current);
      idleTimerRef.current = null;
    }
    if (currentlyHidden) {
      setChromeIdle(false);
      setManualHidden(false);
      if (canAutoHideRef.current) {
        idleTimerRef.current = window.setTimeout(() => {
          idleTimerRef.current = null;
          if (canAutoHideRef.current) {
            setChromeIdle(true);
          }
        }, CHROME_AUTO_HIDE_MS);
      }
    } else {
      // Allow hiding controls via tap even while paused so touch users can inspect a paused frame.
      setChromeIdle(true);
      setManualHidden(true);
    }
  }, [wakeChrome]);

  useEffect(() => {
    if (!allowManualHide) {
      setManualHidden(false);
    }
  }, [allowManualHide]);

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

  const isChromeHidden = (canAutoHide && chromeIdle) || (allowManualHide && manualHidden);
  isChromeHiddenRef.current = isChromeHidden;

  return {
    hudFeedback,
    flashHud,
    isChromeHidden,
    wakeChrome,
    toggleChromeIdleOnTap,
  };
}
