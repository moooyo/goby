import { useState } from 'react';
import type { ChangeEvent, FormEvent } from 'react';
import type { AdminClient, MetadataDocument, MetadataFormat } from '../../api/adminClient';
import { CODEC_FORMATS } from './metadataHelpers';

export interface MetadataCodecPanelProps {
  client: AdminClient;
  loadedDoc: MetadataDocument;
  onMetadataUpdated: (doc: MetadataDocument, message: string) => void;
  onError: (message: string | null, toast?: boolean) => void;
}

export function MetadataCodecPanel({
  client,
  loadedDoc,
  onMetadataUpdated,
  onError,
}: MetadataCodecPanelProps) {
  const [importFormat, setImportFormat] = useState<MetadataFormat>('emby_nfo');
  const [importPayload, setImportPayload] = useState('');
  const [importing, setImporting] = useState(false);

  async function handleImport(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const itemId = loadedDoc.item_id;
    if (!importPayload.trim()) {
      onError('请先粘贴或选择要导入的 NFO 文件内容。');
      return;
    }
    setImporting(true);
    onError(null);
    try {
      const updated = await client.importItemMetadata(itemId, importFormat, importPayload);
      onMetadataUpdated(
        updated,
        `已成功导入 NFO 元数据至条目 #${updated.item_id}（保留了 ${updated.locked_fields.length} 项锁定字段）。`,
      );
    } catch (err: unknown) {
      const msg = err instanceof Error ? err.message : '导入元数据失败。';
      onError(msg, true);
    } finally {
      setImporting(false);
    }
  }

  async function handleImportFile(event: ChangeEvent<HTMLInputElement>) {
    const file = event.target.files?.[0];
    if (!file) {
      return;
    }
    const text = await file.text();
    setImportPayload(text);
  }

  return (
    <div className="panel">
      <div className="panel-header">
        <div>
          <h2 className="panel-title">NFO 元数据导入</h2>
          <p className="panel-subtitle">
            上传或粘贴本地 NFO 文件内容并导入条目 <code>#{loadedDoc.item_id}</code>，已锁定的字段将在导入时自动保留。
          </p>
        </div>
      </div>

      <form className="form-stack" onSubmit={handleImport}>
        <div className="field">
          <label htmlFor="import-format">源格式</label>
          <select
            id="import-format"
            className="select"
            value={importFormat}
            onChange={(e) => setImportFormat(e.target.value as MetadataFormat)}
          >
            {CODEC_FORMATS.map((fmt) => (
              <option key={fmt.id} value={fmt.id}>
                {fmt.label}
              </option>
            ))}
          </select>
        </div>

        <div className="field">
          <label htmlFor="import-file">从本地文件读取（可选）</label>
          <input
            id="import-file"
            className="input"
            type="file"
            accept=".nfo,.xml"
            onChange={(e) => void handleImportFile(e)}
          />
        </div>

        <div className="field">
          <label htmlFor="import-payload">NFO 文件内容</label>
          <textarea
            id="import-payload"
            rows={8}
            className="textarea mono"
            placeholder="在此粘贴标准 NFO XML 内容…"
            value={importPayload}
            onChange={(e) => setImportPayload(e.target.value)}
          />
        </div>

        <div className="action-row">
          <button type="submit" className="btn btn-primary" disabled={importing}>
            {importing ? '正在导入…' : '导入元数据'}
          </button>
        </div>
      </form>
    </div>
  );
}
