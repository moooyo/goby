import { useState } from 'react';
import type { FormEvent } from 'react';
import type {
  AdminClient,
  LibrarySummary,
  WebhookIngestRequest,
  WebhookIngestResponse,
} from '../../api/adminClient';
import { AdminIcon } from '../../components/AdminIcons';
import { classifyWebhookIngestError } from '../../lib/adminHelpers';
import { buildWebhookEndpointSnippet, parseWebhookPaths } from './librariesHelpers';

export interface WebhookIngestPanelProps {
  client: AdminClient;
  libraries: LibrarySummary[];
  onIngested: (res: WebhookIngestResponse) => void;
  onError: (message: string) => void;
}

export function WebhookIngestPanel({
  client,
  libraries,
  onIngested,
  onError,
}: WebhookIngestPanelProps) {
  const [webhookLibraryId, setWebhookLibraryId] = useState('');
  const [webhookPathsText, setWebhookPathsText] = useState('');
  const [webhookTokenInput, setWebhookTokenInput] = useState('');
  const [triggeringWebhook, setTriggeringWebhook] = useState(false);
  const [formError, setFormError] = useState<string | null>(null);
  const [copiedSnippet, setCopiedSnippet] = useState(false);

  const webhookEndpointUrl =
    typeof window !== 'undefined'
      ? `${window.location.origin}/admin/v1/webhooks/ingest`
      : '/admin/v1/webhooks/ingest';

  const endpointSnippet = buildWebhookEndpointSnippet(
    webhookEndpointUrl,
    libraries[0]?.id ?? 1,
  );

  async function handleCopySnippet() {
    if (typeof navigator === 'undefined' || !navigator.clipboard) {
      return;
    }
    try {
      await navigator.clipboard.writeText(endpointSnippet);
      setCopiedSnippet(true);
      window.setTimeout(() => setCopiedSnippet(false), 2000);
    } catch {
      // Ignore clipboard permission errors in restricted contexts.
    }
  }

  async function handleTriggerWebhookIngest(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const paths = parseWebhookPaths(webhookPathsText);
    if (paths.length === 0) {
      setFormError('请至少输入一条相对或绝对媒体路径。');
      return;
    }

    const payload: WebhookIngestRequest = { paths };
    if (webhookLibraryId.trim()) {
      const parsedLibId = Number.parseInt(webhookLibraryId.trim(), 10);
      if (!Number.isSafeInteger(parsedLibId) || parsedLibId <= 0) {
        setFormError('请选择有效的目标媒体库。');
        return;
      }
      payload.library_id = parsedLibId;
    }

    setTriggeringWebhook(true);
    setFormError(null);
    const trimmedWebhookToken = webhookTokenInput.trim();
    try {
      const res = await client.triggerWebhookIngest(payload, trimmedWebhookToken || undefined);
      setWebhookPathsText('');
      onIngested(res);
    } catch (err: unknown) {
      const classified = classifyWebhookIngestError(err, trimmedWebhookToken);
      if (!classified.shouldLogout) {
        const msg =
          classified.message === 'Webhook token rejected (401)'
            ? 'Webhook 密钥校验失败（401），请检查密钥是否正确。'
            : classified.message === 'Failed to trigger webhook ingest.'
              ? '触发 Webhook 增量扫描失败，请稍后重试。'
              : classified.message;
        onError(msg);
      }
    } finally {
      setTriggeringWebhook(false);
    }
  }

  return (
    <div className="lib-webhook-stack">
      <div className="panel">
        <div className="panel-header">
          <div>
            <h2 className="panel-title">Webhook 增量入库</h2>
            <p className="panel-subtitle">
              手动提交变更路径以触发局部扫描，或接入 Radarr、Sonarr、Lidarr 等外部工具实现自动入库。
            </p>
          </div>
        </div>

        {formError && (
          <div className="alert alert-err" role="alert">
            {formError}
          </div>
        )}

        <form className="form-stack" onSubmit={handleTriggerWebhookIngest}>
          <div className="form-grid">
            <div className="field">
              <label htmlFor="webhook-library-select">
                目标媒体库（填写相对路径时必选）
              </label>
              <select
                id="webhook-library-select"
                value={webhookLibraryId}
                onChange={(e) => setWebhookLibraryId(e.target.value)}
                disabled={triggeringWebhook}
              >
                <option value="">自动按绝对路径匹配媒体库</option>
                {libraries.map((lib) => (
                  <option key={lib.id} value={String(lib.id)}>
                    #{lib.id} · {lib.name}（{lib.storage_uri}）
                  </option>
                ))}
              </select>
            </div>

            <div className="field">
              <label htmlFor="webhook-token">Webhook 密钥（可选）</label>
              <input
                id="webhook-token"
                type="password"
                autoComplete="off"
                placeholder="留空则沿用当前管理员登录态"
                value={webhookTokenInput}
                onChange={(e) => setWebhookTokenInput(e.target.value)}
                disabled={triggeringWebhook}
              />
            </div>

            <div className="field field-wide">
              <label htmlFor="webhook-paths">媒体路径（每行一条）</label>
              <textarea
                id="webhook-paths"
                rows={4}
                className="mono"
                spellCheck={false}
                placeholder={'Action/Dune (2021)/Dune.mkv\nSci-Fi/Arrival (2016)'}
                value={webhookPathsText}
                onChange={(e) => setWebhookPathsText(e.target.value)}
                disabled={triggeringWebhook}
                required
              />
              <span className="field-help">
                可输入相对于所选媒体库的路径，或直接填写位于任意已配置媒体库根目录下的绝对路径。
              </span>
            </div>
          </div>

          <div className="action-row">
            <button
              type="submit"
              className="btn btn-primary"
              disabled={triggeringWebhook || !webhookPathsText.trim()}
            >
              <AdminIcon name="scan" size={15} />
              <span>{triggeringWebhook ? '正在提交…' : '触发增量扫描'}</span>
            </button>
          </div>
        </form>
      </div>

      <details className="panel collapsible-panel">
        <summary className="collapsible-summary">
          <div>
            <strong className="panel-title">外部工具接入指南</strong>
            <p className="panel-subtitle">
              配置 Radarr、Sonarr、Lidarr 或自定义下载完成脚本向此服务器发送增量通知。
            </p>
          </div>
          <span className="badge badge-neutral">Webhook 示例</span>
        </summary>
        <div className="collapsible-body lib-webhook-guide-body">
          <div className="action-row lib-webhook-guide-actions">
            <span className="field-help">
              将外部工具的自定义 Webhook 地址指向下方示例，并附上鉴权请求头即可自动触发对应目录扫描。
            </span>
            <button
              type="button"
              className="btn btn-ghost btn-sm"
              onClick={() => void handleCopySnippet()}
            >
              <AdminIcon name={copiedSnippet ? 'check' : 'externalLink'} size={14} />
              <span>{copiedSnippet ? '已复制示例' : '复制示例'}</span>
            </button>
          </div>
          <pre className="code-viewer code-viewer-sm">{endpointSnippet}</pre>
        </div>
      </details>
    </div>
  );
}
