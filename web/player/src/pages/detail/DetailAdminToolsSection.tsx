import { useState, type FormEvent } from 'react';
import { api, type ItemDetail, type MediaAsset } from '../../lib/api.ts';
import { parseMarkerTimeInputMs } from '../../lib/audioQueue.ts';
import { formatTimestampMs } from '../../lib/format.ts';
import {
  arrayBufferToBase64,
  deriveSubtitleDisplayTitle,
  extractSupportedSubtitleExtension,
  filterCalibratableMarkers,
} from './detailHelpers.ts';

const MARKER_KIND_LABELS: Record<'intro' | 'credits' | 'recap', string> = {
  intro: '片头',
  credits: '片尾',
  recap: '前情提要',
};

const MARKER_SOURCE_LABELS: Record<string, string> = {
  manual: '手动',
  chapter: '章节',
  auto: '自动检测',
};

export interface DetailAdminToolsSectionProps {
  detail: ItemDetail;
  asset: MediaAsset;
  onDetailRefreshed: (next: ItemDetail) => void;
  onStateChanged: () => void;
  onNotify: (message: string) => void;
}

export function DetailAdminToolsSection({
  detail,
  asset,
  onDetailRefreshed,
  onStateChanged,
  onNotify,
}: DetailAdminToolsSectionProps) {
  const [markerKind, setMarkerKind] = useState<'intro' | 'credits' | 'recap'>('intro');
  const [markerStartInput, setMarkerStartInput] = useState('');
  const [markerEndInput, setMarkerEndInput] = useState('');
  const [markerTitleInput, setMarkerTitleInput] = useState('');
  const [subFile, setSubFile] = useState<File | null>(null);
  const [subLangInput, setSubLangInput] = useState('');
  const [subTitleInput, setSubTitleInput] = useState('');
  const [subIsDefault, setSubIsDefault] = useState(false);
  const [subIsForced, setSubIsForced] = useState(false);
  const [adminBusy, setAdminBusy] = useState(false);

  const calibratableMarkers = filterCalibratableMarkers(detail.markers, asset.id);

  async function handleSaveManualMarker(event: FormEvent) {
    event.preventDefault();
    if (adminBusy) return;
    const startMs = parseMarkerTimeInputMs(markerStartInput);
    const endMs = parseMarkerTimeInputMs(markerEndInput);
    if (startMs === null || endMs === null || endMs <= startMs) {
      onNotify('请输入有效的开始和结束时间（例如 00:32 与 01:34）。');
      return;
    }
    setAdminBusy(true);
    try {
      await api.upsertManualMarker(detail.id, {
        asset_id: asset.id,
        kind: markerKind,
        start_ms: startMs,
        end_ms: endMs,
        title: markerTitleInput.trim() || undefined,
      });
      setMarkerStartInput('');
      setMarkerEndInput('');
      setMarkerTitleInput('');
      const refreshed = await api.getItem(detail.id);
      onDetailRefreshed(refreshed);
      onStateChanged();
      onNotify(`已保存${MARKER_KIND_LABELS[markerKind]}手动标记。`);
    } catch (err) {
      onNotify(err instanceof Error ? err.message : '无法保存手动标记。');
    } finally {
      setAdminBusy(false);
    }
  }

  async function handleDeleteManualMarker(
    kind: 'intro' | 'credits' | 'recap',
    targetAssetId?: number,
  ) {
    if (adminBusy) return;
    setAdminBusy(true);
    try {
      await api.deleteManualMarker(detail.id, kind, targetAssetId);
      const refreshed = await api.getItem(detail.id);
      onDetailRefreshed(refreshed);
      onStateChanged();
      onNotify(`已移除${MARKER_KIND_LABELS[kind]}标记。`);
    } catch (err) {
      onNotify(err instanceof Error ? err.message : '无法移除标记。');
    } finally {
      setAdminBusy(false);
    }
  }

  async function handleUploadSubtitle(event: FormEvent) {
    event.preventDefault();
    if (adminBusy || !subFile) return;
    const ext = extractSupportedSubtitleExtension(subFile.name);
    if (!ext) {
      onNotify('不支持的文件格式，请选择 .srt、.vtt、.ass、.ssa 或 .sup 文件。');
      return;
    }
    setAdminBusy(true);
    try {
      const buf = await subFile.arrayBuffer();
      await api.uploadExternalSubtitle(detail.id, {
        asset_id: asset.id,
        codec: ext,
        language: subLangInput.trim().toLowerCase() || undefined,
        title: deriveSubtitleDisplayTitle(subTitleInput, subFile.name),
        is_default: subIsDefault,
        is_forced: subIsForced,
        content_base64: arrayBufferToBase64(buf),
      });
      setSubFile(null);
      setSubLangInput('');
      setSubTitleInput('');
      setSubIsDefault(false);
      setSubIsForced(false);
      const refreshed = await api.getItem(detail.id);
      onDetailRefreshed(refreshed);
      onStateChanged();
      onNotify('外挂字幕已上传。');
    } catch (err) {
      onNotify(err instanceof Error ? err.message : '无法上传字幕。');
    } finally {
      setAdminBusy(false);
    }
  }

  return (
    <section
      className="detail-secondary-content detail-admin-panel"
      data-testid="admin-media-tools"
      aria-label="管理员媒体工具"
    >
      <div className="detail-media-heading">
        <h2>管理工具</h2>
        <div className="detail-media-heading-meta">
          <span>标记校准与外挂字幕</span>
        </div>
      </div>

      <div className="admin-tools-card">
        <div className="admin-tools-grid">
          <div className="admin-tools-panel">
            <h3>手动校准片头 / 片尾</h3>
            <p className="muted">
              手动保存的标记来源为 <code>manual</code>，不会被自动检测覆盖。
            </p>

            {calibratableMarkers.length > 0 && (
              <ul className="admin-marker-list">
                {calibratableMarkers.map((m) => (
                  <li key={`${m.kind}-${m.start_ms}`} className="admin-marker-item">
                    <span>
                      <strong>{MARKER_KIND_LABELS[m.kind as 'intro' | 'credits' | 'recap'] ?? m.kind}</strong>{' '}
                      {formatTimestampMs(m.start_ms)} – {formatTimestampMs(m.end_ms)}
                      {m.source ? <small>（{MARKER_SOURCE_LABELS[m.source] ?? m.source}）</small> : null}
                    </span>
                    <button
                      type="button"
                      className="btn btn--ghost"
                      disabled={adminBusy}
                      onClick={() =>
                        void handleDeleteManualMarker(
                          m.kind as 'intro' | 'credits' | 'recap',
                          asset.id,
                        )
                      }
                    >
                      移除
                    </button>
                  </li>
                ))}
              </ul>
            )}

            <form className="admin-tools-form" onSubmit={handleSaveManualMarker}>
              <div className="settings-row">
                <label className="settings-field">
                  <span>标记类型</span>
                  <select
                    aria-label="标记类型"
                    value={markerKind}
                    onChange={(e) => setMarkerKind(e.target.value as 'intro' | 'credits' | 'recap')}
                  >
                    <option value="intro">片头</option>
                    <option value="credits">片尾</option>
                    <option value="recap">前情提要</option>
                  </select>
                </label>
                <label className="settings-field">
                  <span>开始时间（秒或 MM:SS）</span>
                  <input
                    type="text"
                    aria-label="标记开始时间"
                    placeholder="例如 00:32"
                    value={markerStartInput}
                    onChange={(e) => setMarkerStartInput(e.target.value)}
                    required
                  />
                </label>
                <label className="settings-field">
                  <span>结束时间（秒或 MM:SS）</span>
                  <input
                    type="text"
                    aria-label="标记结束时间"
                    placeholder="例如 01:34"
                    value={markerEndInput}
                    onChange={(e) => setMarkerEndInput(e.target.value)}
                    required
                  />
                </label>
              </div>
              <label className="settings-field">
                <span>标签名称（可选）</span>
                <input
                  type="text"
                  aria-label="标记标签名称"
                  placeholder="例如 片头曲"
                  value={markerTitleInput}
                  onChange={(e) => setMarkerTitleInput(e.target.value)}
                />
              </label>
              <div className="settings-actions">
                <button type="submit" className="btn btn--primary" disabled={adminBusy}>
                  {adminBusy ? '保存中…' : '保存手动标记'}
                </button>
              </div>
            </form>
          </div>

          <div className="admin-tools-panel">
            <h3>上传外挂字幕</h3>
            <p className="muted">
              支持 <code>.srt</code>、<code>.vtt</code>、<code>.ass</code>、<code>.ssa</code>{' '}
              以及蓝光 <code>.sup</code>（PGS）字幕文件。
            </p>
            <form className="admin-tools-form" onSubmit={handleUploadSubtitle}>
              <label className="settings-field">
                <span>字幕文件</span>
                <input
                  type="file"
                  aria-label="字幕文件"
                  accept=".srt,.vtt,.ass,.ssa,.sup"
                  onChange={(e) => setSubFile(e.target.files?.[0] ?? null)}
                  required
                />
              </label>
              <div className="settings-row">
                <label className="settings-field">
                  <span>语言代码</span>
                  <input
                    type="text"
                    aria-label="字幕语言代码"
                    placeholder="例如 zho、eng"
                    value={subLangInput}
                    onChange={(e) => setSubLangInput(e.target.value)}
                  />
                </label>
                <label className="settings-field">
                  <span>显示名称</span>
                  <input
                    type="text"
                    aria-label="字幕显示名称"
                    placeholder="例如 简体中文（外挂）"
                    value={subTitleInput}
                    onChange={(e) => setSubTitleInput(e.target.value)}
                  />
                </label>
              </div>
              <div className="settings-toggles">
                <label className="settings-checkbox">
                  <input
                    type="checkbox"
                    checked={subIsDefault}
                    onChange={(e) => setSubIsDefault(e.target.checked)}
                  />
                  <span>设为默认字幕轨</span>
                </label>
                <label className="settings-checkbox">
                  <input
                    type="checkbox"
                    checked={subIsForced}
                    onChange={(e) => setSubIsForced(e.target.checked)}
                  />
                  <span>强制字幕轨</span>
                </label>
              </div>
              <div className="settings-actions">
                <button type="submit" className="btn btn--primary" disabled={adminBusy || !subFile}>
                  {adminBusy ? '上传中…' : '上传字幕'}
                </button>
              </div>
            </form>
          </div>
        </div>
      </div>
    </section>
  );
}
