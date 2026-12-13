import { useEffect, useMemo, useRef, useState } from 'react';
import {
  buildAdminCommands,
  filterAdminCommands,
  type CommandAction,
} from '../commandPalette';

export interface CommandPaletteProps {
  readonly open: boolean;
  readonly theme: 'dark' | 'light';
  readonly onClose: () => void;
  readonly onExecute: (action: CommandAction) => void;
}

export function CommandPalette({ open, theme, onClose, onExecute }: CommandPaletteProps) {
  const [query, setQuery] = useState('');
  const [activeIndex, setActiveIndex] = useState(0);
  const inputRef = useRef<HTMLInputElement | null>(null);

  const allCommands = useMemo(() => buildAdminCommands(theme), [theme]);
  const filtered = useMemo(() => filterAdminCommands(allCommands, query), [allCommands, query]);

  useEffect(() => {
    if (!open) {
      setQuery('');
      setActiveIndex(0);
      return;
    }
    const raf = window.requestAnimationFrame(() => {
      inputRef.current?.focus();
    });
    return () => window.cancelAnimationFrame(raf);
  }, [open]);

  useEffect(() => {
    if (activeIndex >= filtered.length) {
      setActiveIndex(0);
    }
  }, [filtered.length, activeIndex]);

  if (!open) {
    return null;
  }

  function runSelected(index: number) {
    const item = filtered[index];
    if (!item) return;
    onClose();
    onExecute(item.action);
  }

  return (
    <div
      className="cmdk-backdrop"
      role="presentation"
      onClick={onClose}
    >
      <div
        className="cmdk-dialog"
        role="dialog"
        aria-modal="true"
        aria-label="Quick navigation and actions"
        data-testid="admin-command-palette"
        onClick={(e) => e.stopPropagation()}
      >
        <div className="cmdk-input-row">
          <input
            ref={inputRef}
            type="text"
            className="cmdk-input"
            placeholder="Jump to section, Media Health category, or action..."
            aria-label="Search commands"
            value={query}
            onChange={(e) => {
              setQuery(e.target.value);
              setActiveIndex(0);
            }}
            onKeyDown={(e) => {
              if (e.key === 'Escape') {
                e.preventDefault();
                onClose();
              } else if (e.key === 'ArrowDown') {
                e.preventDefault();
                if (filtered.length > 0) {
                  setActiveIndex((i) => (i + 1) % filtered.length);
                }
              } else if (e.key === 'ArrowUp') {
                e.preventDefault();
                if (filtered.length > 0) {
                  setActiveIndex((i) => (i - 1 + filtered.length) % filtered.length);
                }
              } else if (e.key === 'Enter') {
                e.preventDefault();
                runSelected(activeIndex);
              }
            }}
          />
          <kbd className="cmdk-kbd">Esc</kbd>
        </div>

        <div className="cmdk-list" role="listbox">
          {filtered.length === 0 ? (
            <div className="cmdk-empty">No matching admin commands.</div>
          ) : (
            filtered.map((item, idx) => (
              <button
                key={item.id}
                type="button"
                role="option"
                aria-selected={idx === activeIndex}
                className={`cmdk-item${idx === activeIndex ? ' is-active' : ''}`}
                onMouseEnter={() => setActiveIndex(idx)}
                onClick={() => runSelected(idx)}
              >
                <div className="cmdk-item-main">
                  <span className="cmdk-item-label">{item.label}</span>
                  <span className="cmdk-item-hint">{item.hint}</span>
                </div>
                <span className="cmdk-item-group">{item.group}</span>
              </button>
            ))
          )}
        </div>
      </div>
    </div>
  );
}
