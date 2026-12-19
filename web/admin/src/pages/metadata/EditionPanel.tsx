import { useState } from 'react';
import type { AdminClient, EditionState, MediaVersion } from '../../api/adminClient';

interface Props {
  client: AdminClient;
  itemId: number;
  versions: MediaVersion[];
  onSaved: (versionId: number, saved: EditionState) => void;
}

export function EditionPanel({ client, itemId, versions, onSaved }: Props) {
  const [selected, setSelected] = useState(versions[0]?.id);
  const version = versions.find((v) => v.id === selected) ?? versions[0];
  const [draft, setDraft] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  if (!version) return null;
  const value = draft ?? version.edition_key;
  const next = value.trim();
  const peers = versions.filter((v) => v.id !== version.id && next && v.edition_key === next);

  async function save(undo: boolean) {
    if (!version || busy) return;
    setBusy(true);
    setError('');
    try {
      const saved = await client.updateEdition(itemId, {
        version_id: version.id,
        edition_revision: version.edition_revision,
        ...(undo ? { undo: true } : { edition_key: next }),
      });
      onSaved(version.id, saved);
      setDraft(null);
    } catch (err) {
      setError(err instanceof Error ? err.message : '更新版本分组失败，请重新加载条目后再试。');
    } finally {
      setBusy(false);
    }
  }

  return (
    <section className="panel" aria-label="播放版本分组">
      <div className="panel-header">
        <div>
          <h2 className="panel-title">播放版本分组</h2>
          <p className="panel-subtitle">
            仅将剪辑内容完全一致的版本归入同一分组。分组仅覆盖版本名称匹配，不跳过时长、音轨语言或字幕兼容性检查；留空则自动匹配。
          </p>
        </div>
      </div>

      <div className="inline-form">
        <div className="field field-grow">
          <label htmlFor="edition-version-select">媒体版本</label>
          <select
            id="edition-version-select"
            className="select"
            disabled={busy}
            value={version.id}
            onChange={(e) => {
              setSelected(Number(e.target.value));
              setDraft(null);
              setError('');
            }}
          >
            {versions.map((v) => (
              <option key={v.id} value={v.id}>
                {v.label || '默认版本'} · #{v.id}
              </option>
            ))}
          </select>
        </div>

        <div className="field field-grow">
          <label htmlFor="edition-group-input">版本分组标识</label>
          <input
            id="edition-group-input"
            className="input"
            type="text"
            maxLength={80}
            disabled={busy}
            value={value}
            placeholder="留空为自动匹配"
            onChange={(e) => setDraft(e.target.value)}
          />
        </div>

        <div className="action-row">
          <button
            type="button"
            className="btn btn-primary"
            disabled={busy || next === version.edition_key}
            onClick={() => void save(false)}
          >
            {busy ? '保存中…' : '保存分组'}
          </button>
          <button
            type="button"
            className="btn btn-ghost"
            disabled={busy || !version.can_undo_edition}
            onClick={() => void save(true)}
          >
            撤销更改
          </button>
        </div>
      </div>

      <p className="field-help" role="status" style={{ margin: 0 }}>
        {!next
          ? '当前使用自动匹配，可与其余未分组版本互为备选。'
          : peers.length
            ? `同组可切换版本：${peers.map((v) => v.label || `版本 #${v.id}`).join('、')}。`
            : '该分组目前没有其他版本，播放时不会自动切换替代版本。'}
      </p>

      {error && (
        <div role="alert" className="alert alert-err">
          {error}
        </div>
      )}
    </section>
  );
}
