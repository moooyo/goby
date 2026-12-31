import { useEffect, useRef, useState, type FormEvent } from 'react';
import { useModalFocusTrap } from '@goby/shared/modalFocusTrap';
import { useQueryCache } from '@goby/shared/queryCache';
import { Icon } from '../../components/Icons';
import { api, type Collection, type CollectionDetail } from '../../lib/api.ts';
import { formatCollectionKind, runWithConcurrency } from '../../lib/collections.ts';
import './list-picker-panel.css';

const MEMBERSHIP_CONCURRENCY = 4;
const COLLECTION_STALE_MS = 30_000;

function detailContainsItem(detail: CollectionDetail | undefined, itemId: number): boolean {
  if (!detail) return false;
  return Boolean(
    detail.entries?.some((entry) => entry.item_id === itemId) ||
      detail.items?.some((entry) => entry.id === itemId),
  );
}

export interface DetailListPickerProps {
  itemId: number;
  busyAction: boolean;
  onBusyChange: (busy: boolean) => void;
  onClose: () => void;
  onNotify: (message: string) => void;
}

export function DetailListPicker({
  itemId,
  busyAction,
  onBusyChange,
  onClose,
  onNotify,
}: DetailListPickerProps) {
  const queryCache = useQueryCache();
  const panelRef = useRef<HTMLDivElement>(null);
  const [editableLists, setEditableLists] = useState<Collection[]>(() => {
    const cached = queryCache.getQueryData<{ collections?: Collection[] }>([
      'collections',
      'list',
      'all',
    ] as const);
    return (cached?.collections ?? []).filter((c) => c.can_edit);
  });
  const [memberIds, setMemberIds] = useState<Set<number>>(() => {
    const cached = queryCache.getQueryData<{ collections?: Collection[] }>([
      'collections',
      'list',
      'all',
    ] as const);
    const hits = new Set<number>();
    for (const col of (cached?.collections ?? []).filter((c) => c.can_edit && c.item_count > 0)) {
      const detail = queryCache.getQueryData<CollectionDetail>(['collections', 'detail', col.id]);
      if (detailContainsItem(detail, itemId)) {
        hits.add(col.id);
      }
    }
    return hits;
  });
  const [listsLoading, setListsLoading] = useState(
    () => !queryCache.getSnapshot(['collections', 'list', 'all'] as const).hasData,
  );
  const [quickListTitle, setQuickListTitle] = useState('');

  useModalFocusTrap({
    active: true,
    containerRef: panelRef,
    initialFocusRef: panelRef,
    onEscape: onClose,
  });

  useEffect(() => {
    const handlePointerDown = (event: PointerEvent) => {
      const target = event.target;
      if (!(target instanceof Node)) return;
      if (panelRef.current?.contains(target)) return;
      if (target instanceof Element && target.closest('[data-list-picker-toggle]')) return;
      onClose();
    };
    document.addEventListener('pointerdown', handlePointerDown);
    return () => document.removeEventListener('pointerdown', handlePointerDown);
  }, [onClose]);

  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    if (!queryCache.getSnapshot(['collections', 'list', 'all'] as const).hasData) {
      setListsLoading(true);
    }

    queryCache
      .fetch(
        ['collections', 'list', 'all'] as const,
        (sig) => api.listCollections({ limit: 100 }, sig),
        { staleTimeMs: COLLECTION_STALE_MS },
      )
      .then((res) => {
        if (signal.aborted) return;
        const lists = (res.collections ?? []).filter((c) => c.can_edit);
        setEditableLists(lists);
        setListsLoading(false);

        const nonEmpty = lists.filter((col) => col.item_count > 0);
        if (nonEmpty.length === 0) {
          setMemberIds(new Set());
          return;
        }

        // Seed from already-cached details synchronously so checkmarks don't flash.
        const initialHits = new Set<number>();
        for (const col of nonEmpty) {
          const cached = queryCache.getQueryData<CollectionDetail>(['collections', 'detail', col.id]);
          if (detailContainsItem(cached, itemId)) {
            initialHits.add(col.id);
          }
        }
        setMemberIds(initialHits);

        // Probe membership lazily via QueryCache with bounded concurrency (max 4 in-flight).
        void runWithConcurrency(nonEmpty, MEMBERSHIP_CONCURRENCY, signal, async (col, sig) => {
          try {
            const detail = await queryCache.fetch(
              ['collections', 'detail', col.id] as const,
              (fetchSignal) => api.getCollection(col.id, fetchSignal),
              { staleTimeMs: COLLECTION_STALE_MS },
            );
            if (sig.aborted) return;
            const contains = detailContainsItem(detail, itemId);
            setMemberIds((prev) => {
              if (prev.has(col.id) === contains) return prev;
              const next = new Set(prev);
              if (contains) next.add(col.id);
              else next.delete(col.id);
              return next;
            });
          } catch {
            // Ignore individual membership probe errors so remaining lists still resolve.
          }
        });
      })
      .catch((err) => {
        if (!signal.aborted) {
          setListsLoading(false);
          onNotify(err instanceof Error ? err.message : '无法载入片单。');
        }
      });

    return () => controller.abort();
  }, [itemId, onNotify, queryCache]);

  async function toggleMembership(col: Collection) {
    if (busyAction) return;
    const isIn = memberIds.has(col.id);
    onBusyChange(true);
    try {
      if (isIn) {
        const updated = await api.removeCollectionItem(col.id, itemId);
        queryCache.setQueryData(['collections', 'detail', col.id], updated);
        setMemberIds((prev) => {
          const next = new Set(prev);
          next.delete(col.id);
          return next;
        });
        setEditableLists((prev) =>
          prev.map((entry) =>
            entry.id === col.id
              ? { ...entry, item_count: Math.max(0, entry.item_count - 1) }
              : entry,
          ),
        );
        queryCache.invalidate(['collections', 'list']);
        onNotify(`已从「${col.title}」移除`);
      } else {
        const updated = await api.addCollectionItems(col.id, [itemId]);
        queryCache.setQueryData(['collections', 'detail', col.id], updated);
        setMemberIds((prev) => {
          const next = new Set(prev);
          next.add(col.id);
          return next;
        });
        setEditableLists((prev) =>
          prev.map((entry) =>
            entry.id === col.id ? { ...entry, item_count: entry.item_count + 1 } : entry,
          ),
        );
        queryCache.invalidate(['collections', 'list']);
        onNotify(`已加入「${col.title}」`);
      }
    } catch (err) {
      onNotify(err instanceof Error ? err.message : isIn ? '无法移除片单条目。' : '无法加入片单。');
    } finally {
      onBusyChange(false);
    }
  }

  async function handleQuickCreateList(event: FormEvent) {
    event.preventDefault();
    const title = quickListTitle.trim();
    if (!title || busyAction) return;
    onBusyChange(true);
    try {
      const created = await api.createCollection({
        kind: 'playlist',
        title,
        item_ids: [itemId],
      });
      setQuickListTitle('');
      setEditableLists((prev) => [created, ...prev]);
      setMemberIds((prev) => {
        const next = new Set(prev);
        next.add(created.id);
        return next;
      });
      queryCache.invalidate(['collections', 'list']);
      onNotify(`已加入新片单「${created.title}」`);
    } catch (err) {
      onNotify(err instanceof Error ? err.message : '无法创建片单。');
    } finally {
      onBusyChange(false);
    }
  }

  return (
    <div ref={panelRef} tabIndex={-1} className="list-picker-panel" role="dialog" aria-label="加入片单">
      <div className="list-picker-panel__header">
        <span className="list-picker-panel__title">加入片单</span>
        <a
          href="#/favorites?tab=lists"
          className="list-picker-panel__manage"
          onClick={onClose}
        >
          管理片单
        </a>
      </div>

      {listsLoading ? (
        <p className="list-picker-panel__empty">正在载入片单…</p>
      ) : editableLists.length > 0 ? (
        <div className="list-picker-panel__items">
          {editableLists.map((col) => {
            const isIn = memberIds.has(col.id);
            return (
              <button
                key={col.id}
                type="button"
                className={`list-picker-panel__row ${isIn ? 'is-in' : ''}`}
                aria-pressed={isIn}
                disabled={busyAction}
                onClick={() => void toggleMembership(col)}
              >
                <span className="list-picker-panel__check" aria-hidden="true">
                  {isIn && <Icon name="check" size={13} strokeWidth={2.6} />}
                </span>
                <span className="list-picker-panel__name">
                  <strong>{col.title}</strong>
                  <small>
                    {formatCollectionKind(col.kind)} · {col.item_count} 项
                  </small>
                </span>
              </button>
            );
          })}
        </div>
      ) : (
        <p className="list-picker-panel__empty">暂无可编辑的片单</p>
      )}

      <form className="list-picker-panel__create" onSubmit={handleQuickCreateList}>
        <input
          type="text"
          aria-label="新片单名称"
          placeholder="新片单名称"
          value={quickListTitle}
          onChange={(e) => setQuickListTitle(e.target.value)}
        />
        <button
          type="submit"
          className="list-picker-panel__submit"
          disabled={busyAction || !quickListTitle.trim()}
        >
          新建并加入
        </button>
      </form>
    </div>
  );
}
