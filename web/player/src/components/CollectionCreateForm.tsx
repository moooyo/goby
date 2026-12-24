import { useEffect, useState, type FormEvent } from 'react';
import { useQueryCache } from '@goby/shared/queryCache';
import {
  api,
  type Collection,
  type CollectionKind,
  type CollectionVisibility,
} from '../lib/api.ts';
import { formatCollectionKind } from '../lib/collections.ts';
import '../styles/collections-settings.css';

export interface CollectionCreateFormProps {
  onCreated: (created: Collection) => void;
  onCancel?: () => void;
  onNotify?: (message: string) => void;
}

export function CollectionCreateForm({ onCreated, onCancel, onNotify }: CollectionCreateFormProps) {
  const queryCache = useQueryCache();
  const [title, setTitle] = useState('');
  const [kind, setKind] = useState<CollectionKind>('playlist');
  const [visibility, setVisibility] = useState<CollectionVisibility>('private');
  const [overview, setOverview] = useState('');
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    if (!onCancel) return;
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') {
        event.stopPropagation();
        onCancel();
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [onCancel]);

  async function handleSubmit(event: FormEvent) {
    event.preventDefault();
    const trimmed = title.trim();
    if (!trimmed || busy) return;
    setBusy(true);
    try {
      const created = await api.createCollection({
        title: trimmed,
        kind,
        visibility,
        overview: overview.trim() || undefined,
      });
      setTitle('');
      setOverview('');
      queryCache.invalidate('collections');
      onNotify?.(`已创建${formatCollectionKind(created.kind)}「${created.title}」`);
      onCreated(created);
    } catch (err) {
      onNotify?.(err instanceof Error ? err.message : '无法创建片单。');
    } finally {
      setBusy(false);
    }
  }

  return (
    <form className="collection-create-form" onSubmit={handleSubmit}>
      <div className="collection-create-form__row">
        <label className="collection-field">
          <span>名称</span>
          <input
            type="text"
            required
            autoFocus
            maxLength={120}
            placeholder="例如：周末科幻片单"
            value={title}
            onChange={(e) => setTitle(e.target.value)}
          />
        </label>

        <label className="collection-field">
          <span>类型</span>
          <select value={kind} onChange={(e) => setKind(e.target.value as CollectionKind)}>
            <option value="playlist">片单</option>
            <option value="boxset">合集</option>
          </select>
        </label>

        <label className="collection-field">
          <span>可见范围</span>
          <select
            value={visibility}
            onChange={(e) => setVisibility(e.target.value as CollectionVisibility)}
          >
            <option value="private">私有</option>
            <option value="shared">共享</option>
            <option value="public">公开</option>
          </select>
        </label>
      </div>

      <label className="collection-field">
        <span>简介（选填）</span>
        <input
          type="text"
          maxLength={240}
          placeholder="为片单写一段简介"
          value={overview}
          onChange={(e) => setOverview(e.target.value)}
        />
      </label>

      <div className="collection-create-form__actions">
        {onCancel && (
          <button type="button" className="btn btn--ghost" onClick={onCancel}>
            取消
          </button>
        )}
        <button type="submit" className="btn btn--primary" disabled={busy || !title.trim()}>
          {busy ? '创建中…' : '创建'}
        </button>
      </div>
    </form>
  );
}
