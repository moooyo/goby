import { useState } from 'react';
import { AdminApiError, type AdminClient, type CatalogMediaVersion, type EditionState } from '../../api/adminClient';

interface Props {
  client: AdminClient;
  itemId: number;
  versions: CatalogMediaVersion[];
  onSaved: (versionId: number, saved: EditionState) => void;
  onUnauthorized: () => void;
}

export function EditionPanel({ client, itemId, versions, onSaved, onUnauthorized }: Props) {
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
        version_id: version.id, edition_revision: version.edition_revision,
        ...(undo ? { undo: true } : { edition_key: next }),
      });
      onSaved(version.id, saved);
      setDraft(null);
    } catch (err) {
      if (err instanceof AdminApiError && err.status === 401) onUnauthorized();
      else setError(err instanceof Error ? err.message : 'Unable to update edition. Reload the item.');
    } finally {
      setBusy(false);
    }
  }

  return (
    <section className="panel" aria-label="Playback editions">
      <h2 className="panel-title">Playback editions</h2>
      <p className="panel-subtitle">Group only identical cuts of this title. A group overrides version label matching, not duration, language or subtitle checks. Leave blank for automatic matching.</p>
      <div className="page-actions">
        <label>Media version
          <select className="input" disabled={busy} value={version.id} onChange={(e) => {
            setSelected(Number(e.target.value)); setDraft(null); setError('');
          }}>
            {versions.map((v) => <option key={v.id} value={v.id}>{v.label} · #{v.id}</option>)}
          </select>
        </label>
        <label>Edition group
          <input className="input" maxLength={80} disabled={busy} value={value} placeholder="Automatic"
            onChange={(e) => setDraft(e.target.value)} />
        </label>
        <button className="btn btn-primary" disabled={busy || next === version.edition_key} onClick={() => void save(false)}>Save edition</button>
        <button className="btn btn-ghost" disabled={busy || !version.can_undo_edition} onClick={() => void save(true)}>Undo edition change</button>
      </div>
      <p role="status">{!next ? 'Automatic matching with other ungrouped versions.' : peers.length
        ? `Possible alternatives: ${peers.map((v) => v.label).join(', ')}.`
        : 'No other version in this group. No automatic substitution.'}</p>
      {error && <div role="alert" className="alert alert-err">{error}</div>}
    </section>
  );
}
