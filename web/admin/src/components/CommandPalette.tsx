import { useEffect, useMemo, useRef, useState } from 'react';
import { useModalFocusTrap } from '@goby/shared/modalFocusTrap';
import type { AdminClient, ItemSummary, LibrarySummary } from '../api/adminClient';
import {
  buildAdminCommands,
  buildCatalogSearchCommands,
  filterAdminCommands,
  type CommandAction,
} from '../commandPalette';
import { AdminIcon } from './AdminIcons';

export interface CommandPaletteProps {
  readonly open: boolean;
  readonly theme: 'dark' | 'light';
  readonly client?: AdminClient;
  readonly libraries?: readonly LibrarySummary[];
  readonly onClose: () => void;
  readonly onExecute: (action: CommandAction) => void;
  readonly onLogout?: () => void;
}

export function CommandPalette({
  open,
  theme,
  client,
  libraries = [],
  onClose,
  onExecute,
  onLogout,
}: CommandPaletteProps) {
  const [query, setQuery] = useState('');
  const [activeIndex, setActiveIndex] = useState(0);
  const [catalogHits, setCatalogHits] = useState<ItemSummary[]>([]);
  const [searchingCatalog, setSearchingCatalog] = useState(false);
  const dialogRef = useRef<HTMLDivElement | null>(null);
  const inputRef = useRef<HTMLInputElement | null>(null);
  const searchSeqRef = useRef(0);

  const allCommands = useMemo(() => buildAdminCommands(theme, libraries), [theme, libraries]);
  const staticMatches = useMemo(() => filterAdminCommands(allCommands, query), [allCommands, query]);
  const catalogCommands = useMemo(() => buildCatalogSearchCommands(catalogHits), [catalogHits]);
  const filtered = useMemo(
    () => [...staticMatches, ...catalogCommands],
    [staticMatches, catalogCommands],
  );

  useModalFocusTrap({
    active: open,
    containerRef: dialogRef,
    initialFocusRef: inputRef,
    onEscape: onClose,
  });

  useEffect(() => {
    if (!open) {
      setQuery('');
      setActiveIndex(0);
      setCatalogHits([]);
      setSearchingCatalog(false);
    }
  }, [open]);

  // Debounced live catalog search when the user types 2+ characters.
  useEffect(() => {
    if (!open || !client) {
      searchSeqRef.current++;
      return undefined;
    }
    const trimmed = query.trim();
    if (trimmed.length < 2) {
      searchSeqRef.current++;
      setCatalogHits([]);
      setSearchingCatalog(false);
      return undefined;
    }
    const seq = ++searchSeqRef.current;
    const controller = new AbortController();
    setSearchingCatalog(true);
    const timer = window.setTimeout(() => {
      client
        .searchCatalog(trimmed, { limit: 6 }, controller.signal)
        .then((res) => {
          if (!controller.signal.aborted && seq === searchSeqRef.current) {
            setCatalogHits(res.items ?? []);
          }
        })
        .catch(() => {
          if (!controller.signal.aborted && seq === searchSeqRef.current) {
            setCatalogHits([]);
          }
        })
        .finally(() => {
          if (!controller.signal.aborted && seq === searchSeqRef.current) {
            setSearchingCatalog(false);
          }
        });
    }, 200);
    return () => {
      window.clearTimeout(timer);
      controller.abort();
      searchSeqRef.current++;
    };
  }, [open, client, query]);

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
    if (item.action.kind === 'logout' && onLogout) {
      onLogout();
      return;
    }
    onExecute(item.action);
  }

  return (
    <div className="cmdk-backdrop" role="presentation" onClick={onClose}>
      <div
        ref={dialogRef}
        className="cmdk-dialog"
        role="dialog"
        aria-modal="true"
        aria-label="搜索或跳转"
        data-testid="admin-command-palette"
        tabIndex={-1}
        onClick={(e) => e.stopPropagation()}
      >
        <div className="cmdk-input-row">
          <AdminIcon name="search" size={18} />
          <input
            ref={inputRef}
            type="text"
            className="cmdk-input"
            placeholder="搜索页面、媒体标题或快捷命令…"
            aria-label="搜索页面、媒体标题或快捷命令"
            value={query}
            onChange={(e) => {
              setQuery(e.target.value);
              setActiveIndex(0);
            }}
            onKeyDown={(e) => {
              if (e.key === 'ArrowDown') {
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
          {searchingCatalog && <span className="muted-mono">搜索中…</span>}
          <button
            type="button"
            className="topbar-icon-btn"
            aria-label="关闭搜索"
            onClick={onClose}
          >
            <AdminIcon name="close" size={16} />
          </button>
        </div>

        <div className="cmdk-list" role="listbox" aria-label="页面与命令列表">
          {filtered.length === 0 ? (
            <div className="cmdk-empty">
              {searchingCatalog ? '正在搜索媒体目录…' : '没有匹配的页面或命令'}
            </div>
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

        <footer className="cmdk-footer">
          <span>
            <kbd className="cmdk-kbd">↑</kbd> <kbd className="cmdk-kbd">↓</kbd> 导航
          </span>
          <span>
            <kbd className="cmdk-kbd">↵</kbd> 打开
          </span>
          <span>
            <kbd className="cmdk-kbd">esc</kbd> 关闭
          </span>
        </footer>
      </div>
    </div>
  );
}
