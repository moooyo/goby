import { useEffect, useState, type FormEvent } from 'react';
import { api, type CollectionKind, type CollectionSummary } from '../../lib/api.ts';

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
  const [editableLists, setEditableLists] = useState<CollectionSummary[]>([]);
  const [listsLoading, setListsLoading] = useState(true);
  const [quickListTitle, setQuickListTitle] = useState('');
  const [quickListKind, setQuickListKind] = useState<CollectionKind>('playlist');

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
          onNotify(err instanceof Error ? err.message : 'Unable to load collections.');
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

  async function addToExistingList(col: CollectionSummary) {
    if (busyAction) return;
    onBusyChange(true);
    try {
      await api.addCollectionItems(col.id, [itemId]);
      onClose();
      onNotify(`Added to "${col.title}".`);
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Unable to add item to list.');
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
        `Added to new ${quickListKind === 'boxset' ? 'collection' : 'playlist'} "${created.title}".`,
      );
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Unable to create list.');
    } finally {
      onBusyChange(false);
    }
  }

  return (
    <div className="list-picker-panel" role="region" aria-label="Add to collection or playlist">
      <div className="list-picker-panel__title">Add to Collection or Playlist</div>
      {listsLoading ? (
        <p className="muted">Loading lists…</p>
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
              <small>{col.kind === 'boxset' ? 'Collection' : 'Playlist'}</small>
            </button>
          ))}
        </div>
      ) : (
        <p className="muted">No editable lists yet.</p>
      )}
      <form className="list-picker-panel__create" onSubmit={handleQuickCreateList}>
        <input
          type="text"
          placeholder="New list title…"
          value={quickListTitle}
          onChange={(e) => setQuickListTitle(e.target.value)}
        />
        <select
          aria-label="New list kind"
          value={quickListKind}
          onChange={(e) => setQuickListKind(e.target.value as CollectionKind)}
        >
          <option value="playlist">Playlist</option>
          <option value="boxset">Collection</option>
        </select>
        <button
          type="submit"
          className="btn btn--primary"
          disabled={busyAction || !quickListTitle.trim()}
        >
          Create &amp; Add
        </button>
      </form>
    </div>
  );
}
