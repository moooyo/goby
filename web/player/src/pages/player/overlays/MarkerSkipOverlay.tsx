import { memo, useEffect, useState } from 'react';
import { Icon } from '../../../components/Icons';
import { usePlayerController } from '../playerContext.tsx';
import { formatMarkerNounZh } from '../playerLabels.ts';
import { usePlayerHud, usePlayerUI } from '../playerUIContext.tsx';
import { blurOnPointerClick } from '../types.ts';

export const MarkerSkipOverlay = memo(function MarkerSkipOverlay() {
  const controller = usePlayerController();
  const { activeMarker } = usePlayerHud();
  const {
    activePanel,
    upNextVisible,
    undoAutoSkip,
    onSkipActiveMarker,
    onUndoAutoSkip,
  } = usePlayerUI();
  const [fillPct, setFillPct] = useState(0);

  const showActive = Boolean(
    activePanel === null && activeMarker && !(upNextVisible && activeMarker.kind === 'credits'),
  );

  useEffect(() => {
    if (!showActive || !activeMarker) {
      setFillPct(0);
      return undefined;
    }
    const span = Math.max(1, activeMarker.end_ms - activeMarker.start_ms);
    const update = (posMs: number) => {
      const pct = Math.max(0, Math.min(100, ((posMs - activeMarker.start_ms) / span) * 100));
      setFillPct((prev) => (Math.abs(prev - pct) < 0.5 ? prev : pct));
    };
    update(controller.playbackClock.getPositionMs());
    return controller.playbackClock.subscribe(update);
  }, [showActive, activeMarker, controller.playbackClock]);

  return (
    <>
      {showActive && activeMarker && (
        <button
          type="button"
          className="player-skip player-float"
          data-testid="skip-marker-btn"
          onClick={(e) => {
            blurOnPointerClick(e);
            onSkipActiveMarker();
          }}
        >
          <span className="player-skip-fill" aria-hidden="true" style={{ width: `${fillPct}%` }} />
          <span>跳过{formatMarkerNounZh(activeMarker)}</span>
          <Icon name="skipForwardDouble" size={18} />
        </button>
      )}

      {activePanel === null && undoAutoSkip && !activeMarker && !upNextVisible && (
        <button
          type="button"
          className="player-skip player-skip--undo player-float"
          data-testid="undo-autoskip-btn"
          onClick={(e) => {
            blurOnPointerClick(e);
            onUndoAutoSkip();
          }}
        >
          <Icon name="replay" size={16} />
          <span>撤销跳过</span>
        </button>
      )}
    </>
  );
});
