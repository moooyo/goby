import { useState } from 'react';
import type { AdminClient, MediaVersion } from '../../api/adminClient';

export function TimelinePreviewPanel({ client, versions }: { client: AdminClient; versions: MediaVersion[] }) {
  const [selected, setSelected] = useState<number>();
  const [busy, setBusy] = useState(false);
  const [status, setStatus] = useState('');
  const [error, setError] = useState('');
  const assets = [...new Map(versions.flatMap((version) => (version.assets ?? [])
    .filter((asset) => asset.status === 'active' && asset.streams?.some((stream) => stream.kind === 'video' || stream.kind === 'audio'))
    .map((asset) => [asset.id, asset] as const))).values()];
  const asset = assets.find(({ id }) => id === selected) ?? assets[0];
  if (!asset) return null;

  async function generate(assetId: number) {
    setBusy(true);
    setStatus('');
    setError('');
    try {
      const job = await client.analyzeAsset(assetId);
      setStatus(job.enqueued ? `Queued preview generation #${job.job_id}.` : 'Preview generation is already queued for this file.');
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : 'Unable to queue preview generation.');
    } finally {
      setBusy(false);
    }
  }

  return (
    <section className="panel" aria-label="Media timeline previews">
      <h2 className="panel-title">Media timeline previews</h2>
      <p className="panel-subtitle">Generate available timeline tracks in the background for a selected original file. This does not start playback or change viewer progress.</p>
      <div className="page-actions">
        <label>Media file
          <select className="input" disabled={busy} value={asset.id} onChange={(event) => { setSelected(Number(event.target.value)); setStatus(''); setError(''); }}>
            {assets.map(({ id, rel_path }) => <option key={id} value={id}>{rel_path.split('/').at(-1)} · #{id}</option>)}
          </select>
        </label>
        <button type="button" className="btn btn-ghost" disabled={busy} onClick={() => void generate(asset.id)}>{busy ? 'Queuing…' : 'Generate timeline previews'}</button>
      </div>
      {status && <p role="status">{status}</p>}
      {error && <div role="alert" className="alert alert-err">{error}</div>}
    </section>
  );
}
