import { useState } from 'react';
import type { ChangeEvent, FormEvent } from 'react';
import { AdminApiError } from '../../api/adminClient';
import type { AdminClient, MetadataDocument, MetadataFormat } from '../../api/adminClient';
import { CODEC_FORMATS } from './metadataHelpers';

export interface MetadataCodecPanelProps {
  client: AdminClient;
  loadedDoc: MetadataDocument;
  onMetadataUpdated: (doc: MetadataDocument, message: string) => void;
  onError: (message: string | null, toast?: boolean) => void;
  onNotice: (message: string | null, toast?: boolean) => void;
  onUnauthorized: () => void;
}

export function MetadataCodecPanel({
  client,
  loadedDoc,
  onMetadataUpdated,
  onError,
  onNotice,
  onUnauthorized,
}: MetadataCodecPanelProps) {
  const [importFormat, setImportFormat] = useState<MetadataFormat>('goby');
  const [importPayload, setImportPayload] = useState('');
  const [importing, setImporting] = useState(false);
  const [exportFormat, setExportFormat] = useState<MetadataFormat>('goby');
  const [exportOutput, setExportOutput] = useState('');
  const [exportContentType, setExportContentType] = useState('');
  const [exporting, setExporting] = useState(false);

  async function handleImport(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const itemId = loadedDoc.item_id;
    if (!importPayload.trim()) {
      onError('Paste or upload a metadata payload to import.');
      return;
    }
    setImporting(true);
    onError(null);
    onNotice(null);
    try {
      const updated = await client.importItemMetadata(itemId, importFormat, importPayload);
      onMetadataUpdated(
        updated,
        `Imported ${importFormat} metadata into item #${updated.item_id} (preserving ${updated.locked_fields.length} locked fields).`,
      );
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to import metadata.';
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

  async function handleExport() {
    const itemId = loadedDoc.item_id;
    setExporting(true);
    onError(null);
    onNotice(null);
    try {
      const result = await client.exportItemMetadata(itemId, exportFormat);
      setExportOutput(result.body);
      setExportContentType(result.contentType);
      onNotice(`Exported item #${itemId} as ${exportFormat}.`, true);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to export metadata.';
      onError(msg, true);
    } finally {
      setExporting(false);
    }
  }

  function handleDownloadExport() {
    if (!exportOutput) {
      return;
    }
    const spec = CODEC_FORMATS.find((f) => f.id === exportFormat);
    const filename = `item-${loadedDoc.item_id}${spec?.ext ?? '.txt'}`;
    const blob = new Blob([exportOutput], { type: exportContentType || 'text/plain;charset=utf-8' });
    const url = URL.createObjectURL(blob);
    const link = document.createElement('a');
    link.href = url;
    link.download = filename;
    document.body.appendChild(link);
    link.click();
    link.remove();
    URL.revokeObjectURL(url);
  }

  return (
    <div className="split-grid">
      <div className="panel">
        <div className="panel-header">
          <div>
            <h2 className="panel-title">Import via Codec</h2>
            <p className="panel-subtitle">
              <code>POST /admin/v1/items/&#123;id&#125;/metadata/import?format=...</code>
            </p>
          </div>
        </div>

        <form className="form-stack" onSubmit={handleImport}>
          <div className="field">
            <label htmlFor="import-format">Source Format</label>
            <select
              id="import-format"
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
            <label htmlFor="import-file">Load from file (optional)</label>
            <input
              id="import-file"
              type="file"
              accept=".json,.nfo,.xml,.txt"
              onChange={(e) => void handleImportFile(e)}
            />
          </div>

          <div className="field">
            <label htmlFor="import-payload">Payload</label>
            <textarea
              id="import-payload"
              rows={8}
              className="mono"
              placeholder="Paste goby.meta.v1 JSON, NFO XML, or Plex JSON..."
              value={importPayload}
              onChange={(e) => setImportPayload(e.target.value)}
            />
          </div>

          <button type="submit" className="btn btn-primary" disabled={importing}>
            {importing ? 'Importing...' : `Import (${importFormat})`}
          </button>
        </form>
      </div>

      <div className="panel">
        <div className="panel-header">
          <div>
            <h2 className="panel-title">Export via Codec</h2>
            <p className="panel-subtitle">
              <code>GET /admin/v1/items/&#123;id&#125;/metadata/export?format=...</code>
            </p>
          </div>
        </div>

        <div className="form-stack">
          <div className="field">
            <label htmlFor="export-format">Target Format</label>
            <select
              id="export-format"
              value={exportFormat}
              onChange={(e) => setExportFormat(e.target.value as MetadataFormat)}
            >
              {CODEC_FORMATS.map((fmt) => (
                <option key={fmt.id} value={fmt.id}>
                  {fmt.label}
                </option>
              ))}
            </select>
          </div>

          <div className="action-row">
            <button
              type="button"
              className="btn btn-primary"
              onClick={() => void handleExport()}
              disabled={exporting}
            >
              {exporting ? 'Exporting...' : `Export (${exportFormat})`}
            </button>
            <button
              type="button"
              className="btn btn-ghost"
              disabled={!exportOutput}
              onClick={handleDownloadExport}
            >
              Download File
            </button>
          </div>

          {exportContentType && (
            <div className="muted-mono">Content-Type: {exportContentType}</div>
          )}

          <pre className="code-viewer code-viewer-sm">
            {exportOutput || 'Select a format and click Export to preview encoded output.'}
          </pre>
        </div>
      </div>
    </div>
  );
}
