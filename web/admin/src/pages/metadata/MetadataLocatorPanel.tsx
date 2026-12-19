import { useCallback, useEffect, useRef, useState } from 'react';
import type { FormEvent, KeyboardEvent } from 'react';
import type { AdminClient, ItemSummary, MetadataDocument } from '../../api/adminClient';
import { AdminIcon } from '../../components/AdminIcons';
import {
  formatItemKind,
  INSTANT_SEARCH_DEBOUNCE_MS,
  INSTANT_SEARCH_LIMIT,
  shouldAutoSearchCatalog,
  stepSearchSelectionIndex,
} from './metadataHelpers';

export interface MetadataLocatorPanelProps {
  client: AdminClient;
  itemIdInput: string;
  onItemIdInputChange: (next: string) => void;
  loadedDoc: MetadataDocument | null;
  loading: boolean;
  onLoadItemById: (itemId: number) => void;
  onError: (message: string | null, toast?: boolean) => void;
}

export function MetadataLocatorPanel({
  client,
  itemIdInput,
  onItemIdInputChange,
  loadedDoc,
  loading,
  onLoadItemById,
  onError,
}: MetadataLocatorPanelProps) {
  const [searchQuery, setSearchQuery] = useState('');
  const [searchResults, setSearchResults] = useState<ItemSummary[]>([]);
  const [searching, setSearching] = useState(false);
  const [hasSearched, setHasSearched] = useState(false);
  const [activeIndex, setActiveIndex] = useState(-1);

  const searchSeqRef = useRef(0);
  const debounceTimerRef = useRef<number | null>(null);
  const resultButtonRefs = useRef<Array<HTMLButtonElement | null>>([]);

  const clearPendingDebounce = useCallback(() => {
    if (debounceTimerRef.current !== null) {
      window.clearTimeout(debounceTimerRef.current);
      debounceTimerRef.current = null;
    }
  }, []);

  const executeSearch = useCallback(
    async (trimmedQuery: string) => {
      const reqSeq = ++searchSeqRef.current;
      setSearching(true);
      onError(null);
      try {
        const res = await client.searchCatalog(trimmedQuery, { limit: INSTANT_SEARCH_LIMIT });
        if (reqSeq !== searchSeqRef.current) {
          return;
        }
        const items = res.items ?? [];
        setSearchResults(items);
        setHasSearched(true);
        setActiveIndex(-1);
      } catch (err: unknown) {
        if (reqSeq !== searchSeqRef.current) {
          return;
        }
        const msg = err instanceof Error ? err.message : '搜索媒体条目失败。';
        onError(msg, true);
      } finally {
        if (reqSeq === searchSeqRef.current) {
          setSearching(false);
        }
      }
    },
    [client, onError],
  );

  // Instant debounced catalog search when typing >= 2 characters.
  useEffect(() => {
    clearPendingDebounce();
    const trimmed = searchQuery.trim();
    if (!trimmed) {
      searchSeqRef.current += 1;
      setSearchResults([]);
      setHasSearched(false);
      setSearching(false);
      setActiveIndex(-1);
      return;
    }
    if (!shouldAutoSearchCatalog(trimmed)) {
      return;
    }
    debounceTimerRef.current = window.setTimeout(() => {
      debounceTimerRef.current = null;
      void executeSearch(trimmed);
    }, INSTANT_SEARCH_DEBOUNCE_MS);
    return () => {
      clearPendingDebounce();
    };
  }, [searchQuery, clearPendingDebounce, executeSearch]);

  // Keep keyboard-highlighted search result visible inside the scrollable list.
  useEffect(() => {
    if (activeIndex < 0) {
      return;
    }
    const el = resultButtonRefs.current[activeIndex];
    el?.scrollIntoView?.({ block: 'nearest' });
  }, [activeIndex]);

  function handleSelectSearchItem(item: ItemSummary) {
    clearPendingDebounce();
    onItemIdInputChange(String(item.id));
    onLoadItemById(item.id);
  }

  function handleSearchCatalog(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    clearPendingDebounce();
    const trimmed = searchQuery.trim();
    if (!trimmed) {
      searchSeqRef.current += 1;
      setSearchResults([]);
      setHasSearched(false);
      setActiveIndex(-1);
      return;
    }
    void executeSearch(trimmed);
  }

  function handleSearchKeyDown(event: KeyboardEvent<HTMLInputElement>) {
    if (event.key === 'ArrowDown' && searchResults.length > 0) {
      event.preventDefault();
      setActiveIndex((prev) => stepSearchSelectionIndex(prev, searchResults.length, 'next'));
      return;
    }
    if (event.key === 'ArrowUp' && searchResults.length > 0) {
      event.preventDefault();
      setActiveIndex((prev) => stepSearchSelectionIndex(prev, searchResults.length, 'prev'));
      return;
    }
    if (event.key === 'Enter' && activeIndex >= 0 && activeIndex < searchResults.length) {
      event.preventDefault();
      const chosen = searchResults[activeIndex];
      if (chosen) {
        handleSelectSearchItem(chosen);
      }
      return;
    }
    if (event.key === 'Escape' && activeIndex !== -1) {
      event.preventDefault();
      setActiveIndex(-1);
    }
  }

  function handleClearSearch() {
    clearPendingDebounce();
    searchSeqRef.current += 1;
    setSearchQuery('');
    setSearchResults([]);
    setHasSearched(false);
    setSearching(false);
    setActiveIndex(-1);
  }

  function handleLoadItem(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const id = Number.parseInt(itemIdInput.trim(), 10);
    if (!Number.isSafeInteger(id) || id <= 0) {
      onError('请输入有效的正整数条目编号。');
      return;
    }
    onLoadItemById(id);
  }

  const itemIdInputDiffers =
    loadedDoc !== null && itemIdInput.trim() !== String(loadedDoc.item_id);
  const activeOptionId =
    activeIndex >= 0 && searchResults[activeIndex]
      ? `meta-search-result-${searchResults[activeIndex].id}`
      : undefined;

  return (
    <div className="panel">
      <div className="panel-header">
        <div>
          <h2 className="panel-title">定位媒体条目</h2>
          <p className="panel-subtitle">
            输入至少 2 个字符即可实时搜索（支持方向键选择、回车加载），或直接输入数字条目编号打开编辑。
          </p>
        </div>
      </div>

      <form className="inline-form" onSubmit={handleSearchCatalog}>
        <div className="field field-grow">
          <label htmlFor="meta-search-query">按片名搜索</label>
          <input
            id="meta-search-query"
            className="input"
            type="text"
            placeholder="输入电影、剧集、单集或专辑名称…"
            value={searchQuery}
            aria-activedescendant={activeOptionId}
            aria-autocomplete="list"
            onChange={(e) => setSearchQuery(e.target.value)}
            onKeyDown={handleSearchKeyDown}
          />
        </div>
        <button type="submit" className="btn btn-primary" disabled={searching || !searchQuery.trim()}>
          <AdminIcon name="search" size={15} />
          {searching ? '搜索中…' : '搜索'}
        </button>
        {(searchQuery || hasSearched) && (
          <button
            type="button"
            className="btn btn-ghost"
            onClick={handleClearSearch}
          >
            清除
          </button>
        )}
      </form>

      {hasSearched && (
        searchResults.length === 0 ? (
          <div className="muted-mono">未找到与「{searchQuery.trim()}」匹配的媒体条目。</div>
        ) : (
          <div className="search-results-list" role="list" aria-label="媒体条目搜索结果">
            {searchResults.map((item, idx) => {
              const isHighlighted = idx === activeIndex;
              const isLoaded = loadedDoc?.item_id === item.id;
              return (
                <button
                  key={item.id}
                  id={`meta-search-result-${item.id}`}
                  ref={(el) => {
                    resultButtonRefs.current[idx] = el;
                  }}
                  type="button"
                  className={`search-result-item${isHighlighted || isLoaded ? ' is-selected' : ''}`}
                  aria-current={isHighlighted ? 'true' : undefined}
                  onMouseEnter={() => setActiveIndex(idx)}
                  onClick={() => handleSelectSearchItem(item)}
                >
                  <span className="search-result-title">{item.title}</span>
                  <span className="search-result-meta">
                    <span className="badge badge-acc">{formatItemKind(item.kind)}</span>
                    {item.release_year ? <span className="muted-mono">{item.release_year}</span> : null}
                    <span className="muted-mono">#{item.id}</span>
                  </span>
                </button>
              );
            })}
          </div>
        )
      )}

      <form className="inline-form" onSubmit={handleLoadItem}>
        <div className="field">
          <label htmlFor="meta-item-id">条目编号</label>
          <input
            id="meta-item-id"
            className="input mono"
            type="number"
            min={1}
            step={1}
            placeholder="输入条目编号"
            value={itemIdInput}
            onChange={(e) => onItemIdInputChange(e.target.value)}
            required
          />
        </div>
        <button
          type="submit"
          className="btn btn-primary"
          disabled={loading || !itemIdInput.trim()}
        >
          {loading ? '正在加载…' : '加载条目'}
        </button>
        {loadedDoc && (
          <span className="muted-mono">
            当前已加载条目 #{loadedDoc.item_id}
          </span>
        )}
      </form>

      {itemIdInputDiffers && loadedDoc && (
        <div className="alert alert-warn" role="status">
          当前输入的条目编号（<code>{itemIdInput.trim() || '空'}</code>）与已加载条目{' '}
          <code>#{loadedDoc.item_id}</code> 不一致。点击「加载条目」可切换；在此之前，下方所有编辑仍作用于条目{' '}
          <code>#{loadedDoc.item_id}</code>。
        </div>
      )}
    </div>
  );
}
