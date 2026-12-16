import { memo, useRef } from 'react';
import { useModalFocusTrap } from '@goby/shared/modalFocusTrap';
import { PLAYER_SHORTCUT_LEGEND } from '../../../lib/playerShortcuts.ts';
import { Icon } from '../../../components/Icons';
import { usePlayerUI } from '../playerUIContext.tsx';

export const ShortcutsModal = memo(function ShortcutsModal() {
  const { showShortcuts, onCloseShortcuts } = usePlayerUI();
  const dialogRef = useRef<HTMLDivElement>(null);

  useModalFocusTrap({ active: showShortcuts, containerRef: dialogRef });

  if (!showShortcuts) return null;

  return (
    <div
      className="player-modal-backdrop"
      role="presentation"
      onClick={(e) => {
        if (e.target === e.currentTarget) {
          onCloseShortcuts();
        }
      }}
    >
      <div
        ref={dialogRef}
        tabIndex={-1}
        className="shortcuts-modal"
        role="dialog"
        aria-modal="true"
        aria-label="Keyboard shortcuts"
      >
        <div className="shortcuts-modal__header">
          <strong>Keyboard Shortcuts</strong>
          <button
            type="button"
            className="btn btn--ghost btn--icon"
            aria-label="Close keyboard shortcuts"
            onClick={onCloseShortcuts}
          >
            <Icon name="close" size={16} />
          </button>
        </div>
        <ul className="shortcuts-modal__list">
          {PLAYER_SHORTCUT_LEGEND.map((entry) => (
            <li key={entry.description} className="shortcuts-modal__row">
              <span>{entry.description}</span>
              <span className="shortcuts-modal__keys">
                {entry.keys.map((k) => (
                  <kbd key={k}>{k}</kbd>
                ))}
              </span>
            </li>
          ))}
        </ul>
      </div>
    </div>
  );
});
