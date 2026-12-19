import { useEffect, useRef, useState, type FormEvent } from 'react';
import { Icon } from '../../components/Icons';
import { api, type CollectionKind, type Collection } from '../../lib/api.ts';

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
  const panelRef = useRef<HTMLDivElement>(null);
  const [editableLists, setEditableLists] = useState<Collection[]>([]);
  const [listsLoading, setListsLoading] = useState(true);
  const [quickListTitle, setQuickListTitle] = useState('');
  const [quickListKind, setQuickListKind] = useState<CollectionKind>('playlist');

  useEffect(() => {
    const handleKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') {
        event.preventDefault();
        onClose();
      }
    };
    const handlePointerDown = (event: PointerEvent) => {
      const target = event.target;
      if (!(target instanceof Node)) return;
      if (panelRef.current?.contains(target)) return;
      if (target instanceof Element && target.closest('[data-list-picker-toggle]')) return;
      onClose();
    };
    document.addEventListener('keydown', handleKeyDown);
    document.addEventListener('pointerdown', handlePointerDown);
    return () => {
      document.removeEventListener('keydown', handleKeyDown);
      document.removeEventListener('pointerdown', handlePointerDown);
    };
  }, [onClose]);

  useEffect(() => {
    let active = true;
    setListsLoading(true);
    api
      .listCollections({ limit: 100 })
      .then((res) => {
        if (active) {
          setEditableLists((res.collections ?? []).filter((c) => c.can_edit));
        }
      })
      .catch((err) => {
        if (active) {
          onNotify(err instanceof Error ? err.message : '无法载入片单。');
        }
      })
      .finally(() => {
        if (active) {
          setListsLoading(false);
        }
      });
    return () => {
      active = false;
    };
  }, [itemId, onNotify]);

  async function addToExistingList(col: Collection) {
    if (busyAction) return;
    onBusyChange(true);
    try {
      await api.addCollectionItems(col.id, [itemId]);
      onClose();
      onNotify(`已加入「${col.title}」`);
    } catch (err) {
      onNotify(err instanceof Error ? err.message : '无法加入片单。');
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
        kind: quickListKind,
        title,
        item_ids: [itemId],
      });
      setQuickListTitle('');
      onClose();
      onNotify(
        `已加入新片单「${created.title}」`,
      );
    } catch (err) {
      onNotify(err instanceof Error ? err.message : '无法创建片单。');
    } finally {
      onBusyChange(false);
    }
  }

  return (
    <div ref={panelRef} className="list-picker-panel" role="region" aria-label="加入合集或播放列表">
      <div
        className="list-picker-panel__header"
        style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 12 }}
      >
        <div className="list-picker-panel__title">加入合集或播放列表</div>
        <button
          type="button"
          className="btn btn--ghost btn--icon list-picker-panel__close"
          aria-label="关闭"
          onClick={onClose}
          style={{ width: 28, height: 28, minHeight: 28, padding: 0, borderRadius: '50%', flex: 'none' }}
        >
          <Icon name="close" size={14} />
        </button>
      </div>
      {listsLoading ? (
        <p className="muted">正在载入片单…</p>
      ) : editableLists.length > 0 ? (
        <div className="list-picker-panel__items">
          {editableLists.map((col) => (
            <button
              key={col.id}
              type="button"
              className="btn btn--ghost list-picker-panel__item"
              disabled={busyAction}
              onClick={() => void addToExistingList(col)}
            >
              <span>{col.title}</span>
              <small>{col.kind === 'boxset' ? '合集' : '播放列表'}</small>
            </button>
          ))}
        </div>
      ) : (
        <p className="muted">暂无可编辑的片单。</p>
      )}
      <form className="list-picker-panel__create" onSubmit={handleQuickCreateList}>
        <input
          type="text"
          aria-label="新片单名称"
          placeholder="新片单名称"
          value={quickListTitle}
          onChange={(e) => setQuickListTitle(e.target.value)}
        />
        <select
          aria-label="新片单类型"
          value={quickListKind}
          onChange={(e) => setQuickListKind(e.target.value as CollectionKind)}
        >
          <option value="playlist">播放列表</option>
          <option value="boxset">合集</option>
        </select>
        <button
          type="submit"
          className="btn btn--primary"
          disabled={busyAction || !quickListTitle.trim()}
        >
          创建并加入
        </button>
      </form>
    </div>
  );
}
