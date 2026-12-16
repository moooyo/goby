import { memo } from 'react';
import { Icon } from '../../../components/Icons';
import { usePlayerHud, usePlayerUI } from '../playerUIContext.tsx';
import { blurOnPointerClick } from '../types.ts';

export const MarkerSkipOverlay = memo(function MarkerSkipOverlay() {
  const { activeMarker } = usePlayerHud();
  const {
    upNextVisible,
    undoAutoSkip,
    onSkipActiveMarker,
    onUndoAutoSkip,
  } = usePlayerUI();

  return (
    <>
      {activeMarker && !(upNextVisible && activeMarker.kind === 'credits') && (
        <button
          type="button"
          className="skip-marker-btn"
          onClick={(e) => {
            blurOnPointerClick(e);
            onSkipActiveMarker();
          }}
        >
          <Icon name="skipForward" size={16} />
          <span>
            Skip{' '}
            {activeMarker.title ||
              (activeMarker.kind === 'credits'
                ? 'Credits'
                : activeMarker.kind === 'recap'
                  ? 'Recap'
                  : 'Intro')}
          </span>
        </button>
      )}

      {undoAutoSkip && !activeMarker && !upNextVisible && (
        <button
          type="button"
          className="skip-marker-btn skip-marker-btn--undo"
          data-testid="undo-autoskip-btn"
          onClick={(e) => {
            blurOnPointerClick(e);
            onUndoAutoSkip();
          }}
        >
          <Icon name="restart" size={16} />
          <span>Undo Skip {undoAutoSkip.label}</span>
        </button>
      )}
    </>
  );
});
