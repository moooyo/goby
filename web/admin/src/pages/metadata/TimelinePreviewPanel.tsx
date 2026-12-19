import { useState } from 'react';
import type { AdminClient, MediaVersion } from '../../api/adminClient';
import { AdminIcon } from '../../components/AdminIcons';

export function TimelinePreviewPanel({
  client,
  versions,
}: {
  client: AdminClient;
  versions: MediaVersion[];
}) {
  const [selected, setSelected] = useState<number>();
  const [busy, setBusy] = useState(false);
  const [status, setStatus] = useState('');
  const [error, setError] = useState('');
  const assets = [
    ...new Map(
      versions.flatMap((version) =>
        (version.assets ?? [])
          .filter(
            (asset) =>
              asset.status === 'active' &&
              asset.streams?.some((stream) => stream.kind === 'video' || stream.kind === 'audio'),
          )
          .map((asset) => [asset.id, asset] as const),
      ),
    ).values(),
  ];
  const asset = assets.find(({ id }) => id === selected) ?? assets[0];
  if (!asset) return null;

  async function generate(assetId: number) {
    setBusy(true);
    setStatus('');
    setError('');
    try {
      const job = await client.analyzeAsset(assetId);
      setStatus(
        job.enqueued
          ? `已将时间轴预览生成任务加入队列（任务 #${job.job_id}）。`
          : '该文件的时间轴预览生成任务已在队列中，无需重复提交。',
      );
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : '提交时间轴预览生成任务失败。');
    } finally {
      setBusy(false);
    }
  }

  return (
    <section className="panel" aria-label="媒体时间轴预览">
      <div className="panel-header">
        <div>
          <h2 className="panel-title">媒体时间轴预览</h2>
          <p className="panel-subtitle">
            在后台为选定的原始媒体文件生成缩略图、波形等时间轴辅助轨道。此操作不会触发播放，也不影响用户观看进度。
          </p>
        </div>
      </div>

      <div className="inline-form">
        <div className="field field-grow">
          <label htmlFor="timeline-asset-select">媒体文件</label>
          <select
            id="timeline-asset-select"
            className="select"
            disabled={busy}
            value={asset.id}
            onChange={(event) => {
              setSelected(Number(event.target.value));
              setStatus('');
              setError('');
            }}
          >
            {assets.map(({ id, rel_path }) => (
              <option key={id} value={id}>
                {rel_path.split('/').at(-1)} · #{id}
              </option>
            ))}
          </select>
        </div>

        <button
          type="button"
          className="btn btn-ghost"
          disabled={busy}
          onClick={() => void generate(asset.id)}
        >
          <AdminIcon name="refresh" size={15} />
          {busy ? '提交中…' : '生成时间轴预览'}
        </button>
      </div>

      {status && (
        <p className="field-help" role="status" style={{ margin: 0 }}>
          {status}
        </p>
      )}
      {error && (
        <div role="alert" className="alert alert-err">
          {error}
        </div>
      )}
    </section>
  );
}
