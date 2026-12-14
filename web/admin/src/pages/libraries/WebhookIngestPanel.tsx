import { useState } from 'react';
import type { FormEvent } from 'react';
import type {
  AdminClient,
  LibrarySummary,
  WebhookIngestRequest,
  WebhookIngestResponse,
} from '../../api/adminClient';
import { classifyWebhookIngestError } from '../../lib/adminHelpers';
import { buildWebhookEndpointSnippet, parseWebhookPaths } from './librariesHelpers';

export interface WebhookIngestPanelProps {
  client: AdminClient;
  libraries: LibrarySummary[];
  onIngested: (res: WebhookIngestResponse) => void;
  onError: (message: string | null, toast?: boolean) => void;
  onClearSuccess: () => void;
  onUnauthorized: () => void;
}

export function WebhookIngestPanel({
  client,
  libraries,
  onIngested,
  onError,
  onClearSuccess,
  onUnauthorized,
}: WebhookIngestPanelProps) {
  const [webhookLibraryId, setWebhookLibraryId] = useState('');
  const [webhookPathsText, setWebhookPathsText] = useState('');
  const [webhookTokenInput, setWebhookTokenInput] = useState('');
  const [triggeringWebhook, setTriggeringWebhook] = useState(false);
  const [webhookResult, setWebhookResult] = useState<WebhookIngestResponse | null>(null);

  const webhookEndpointUrl =
    typeof window !== 'undefined'
      ? `${window.location.origin}/admin/v1/webhooks/ingest`
      : '/admin/v1/webhooks/ingest';

  async function handleTriggerWebhookIngest(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const paths = parseWebhookPaths(webhookPathsText);
    if (paths.length === 0) {
      onError('Enter at least one relative or absolute media path for webhook ingest.');
      return;
    }

    const payload: WebhookIngestRequest = { paths };
    if (webhookLibraryId.trim()) {
      const parsedLibId = Number.parseInt(webhookLibraryId.trim(), 10);
      if (!Number.isSafeInteger(parsedLibId) || parsedLibId <= 0) {
        onError('Select a valid target library for webhook ingest.');
        return;
      }
      payload.library_id = parsedLibId;
    }

    setTriggeringWebhook(true);
    onError(null);
    onClearSuccess();
    const trimmedWebhookToken = webhookTokenInput.trim();
    try {
      const res = await client.triggerWebhookIngest(payload, trimmedWebhookToken || undefined);
      setWebhookResult(res);
      setWebhookPathsText('');
      onIngested(res);
    } catch (err: unknown) {
      const classified = classifyWebhookIngestError(err, trimmedWebhookToken);
      if (classified.shouldLogout) {
        onUnauthorized();
        return;
      }
      onError(classified.message, true);
    } finally {
      setTriggeringWebhook(false);
    }
  }

  return (
    <div className="panel">
      <div className="panel-header">
        <div>
          <h2 className="panel-title">Targeted Webhook Ingest</h2>
          <p className="panel-subtitle">
            Trigger event-driven subpath scans via <code>POST /admin/v1/webhooks/ingest</code> or
            connect Radarr, Sonarr, and Lidarr directly.
          </p>
        </div>
      </div>

      <div className="split-grid">
        <div className="subpanel">
          <div>
            <h3 className="subpanel-title">Dispatch Targeted Prefix Scan</h3>
            <p className="panel-subtitle">
              Provide relative paths with a target library or absolute paths under a configured
              library root.
            </p>
          </div>

          <form className="form-stack" onSubmit={handleTriggerWebhookIngest}>
            <div className="field">
              <label htmlFor="webhook-library-select">
                Target Library (required for relative paths)
              </label>
              <select
                id="webhook-library-select"
                value={webhookLibraryId}
                onChange={(e) => setWebhookLibraryId(e.target.value)}
                disabled={triggeringWebhook}
              >
                <option value="">Auto-detect from absolute paths</option>
                {libraries.map((lib) => (
                  <option key={lib.id} value={String(lib.id)}>
                    #{lib.id} · {lib.name} ({lib.storage_uri})
                  </option>
                ))}
              </select>
            </div>

            <div className="field">
              <label htmlFor="webhook-paths">Paths (one per line)</label>
              <textarea
                id="webhook-paths"
                rows={4}
                className="mono"
                placeholder={'Action/Dune (2021)/Dune.mkv\nSci-Fi/Arrival (2016)'}
                value={webhookPathsText}
                onChange={(e) => setWebhookPathsText(e.target.value)}
                disabled={triggeringWebhook}
                required
              />
            </div>

            <div className="field">
              <label htmlFor="webhook-token">Optional Webhook Token (X-Webhook-Token)</label>
              <input
                id="webhook-token"
                type="password"
                autoComplete="off"
                placeholder="Leave blank to use current admin Bearer session"
                value={webhookTokenInput}
                onChange={(e) => setWebhookTokenInput(e.target.value)}
                disabled={triggeringWebhook}
              />
            </div>

            <div className="action-row">
              <button
                type="submit"
                className="btn btn-primary"
                disabled={triggeringWebhook || !webhookPathsText.trim()}
              >
                {triggeringWebhook ? 'Dispatching...' : 'Trigger Webhook Ingest'}
              </button>
            </div>
          </form>

          {webhookResult && (
            <div className="alert alert-ok" role="status">
              Library <code>#{webhookResult.library_id}</code> · enqueued{' '}
              <strong>{webhookResult.jobs_enqueued}</strong> job(s) for prefixes:{' '}
              <code>{webhookResult.prefixes.join(', ') || '—'}</code>
            </div>
          )}
        </div>

        <div className="subpanel">
          <div>
            <h3 className="subpanel-title">Radarr / Sonarr / Native Endpoint</h3>
            <p className="panel-subtitle">
              Configure external media managers to POST directly to this node (or any node behind
              your reverse proxy).
            </p>
          </div>

          <pre className="code-viewer code-viewer-sm">
            {buildWebhookEndpointSnippet(webhookEndpointUrl, libraries[0]?.id ?? 1)}
          </pre>
        </div>
      </div>
    </div>
  );
}
