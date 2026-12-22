import { useRef, useState, type DragEvent, type FormEvent } from 'react';
import { Icon } from '../../components/Icons';
import { api, type ItemDetail, type MediaAsset } from '../../lib/api.ts';
import { parseMarkerTimeInputMs } from '../../lib/audioQueue.ts';
import { formatTimestampMs } from '../../lib/format.ts';
import { formatFileSize } from '../../lib/preferences.ts';
import {
  arrayBufferToBase64,
  deriveSubtitleDisplayTitle,
  extractSupportedSubtitleExtension,
  filterCalibratableMarkers,
} from './detailHelpers.ts';

const MARKER_KINDS: readonly { value: 'intro' | 'credits' | 'recap'; label: string }[] = [
  { value: 'intro', label: '片头' },
  { value: 'credits', label: '片尾' },
  { value: 'recap', label: '前情提要' },
];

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
  const fileInputRef = useRef<HTMLInputElement>(null);
  const [markerKind, setMarkerKind] = useState<'intro' | 'credits' | 'recap'>('intro');
  const [markerStartInput, setMarkerStartInput] = useState('');
  const [markerEndInput, setMarkerEndInput] = useState('');
  const [markerTitleInput, setMarkerTitleInput] = useState('');
  const [subFile, setSubFile] = useState<File | null>(null);
  const [draggingFile, setDraggingFile] = useState(false);
  const [subLangInput, setSubLangInput] = useState('');
  const [subTitleInput, setSubTitleInput] = useState('');
  const [subIsDefault, setSubIsDefault] = useState(false);
  const [subIsForced, setSubIsForced] = useState(false);
  const [adminBusy, setAdminBusy] = useState(false);

  const calibratableMarkers = filterCalibratableMarkers(detail.markers, asset.id);
  const totalDurationMs = Math.max(asset.duration_ms ?? 0, detail.duration_ms ?? 0, 1);
  const targetLabel =
    detail.kind === 'episode'
      ? [
          detail.group_num != null ? `第 ${detail.group_num} 季` : '',
          detail.item_num != null ? `第 ${detail.item_num} 集` : '',
          detail.title,
        ]
          .filter(Boolean)
          .join(' · ')
      : detail.title;

  function pickSubtitleFile(file: File | null) {
    if (!file) {
      setSubFile(null);
      return;
    }
    const ext = extractSupportedSubtitleExtension(file.name);
    if (!ext) {
      onNotify('不支持的文件格式，请选择 .srt、.vtt、.ass、.ssa 或 .sup 文件。');
      return;
    }
    setSubFile(file);
  }

  function handleDrop(event: DragEvent<HTMLDivElement>) {
    event.preventDefault();
    setDraggingFile(false);
    const file = event.dataTransfer.files?.[0] ?? null;
    if (file) pickSubtitleFile(file);
  }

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
      if (fileInputRef.current) fileInputRef.current.value = '';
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

  const kindLabel = MARKER_KIND_LABELS[markerKind];

  return (
    <section
      className="detail-secondary-content detail-admin-panel"
      data-testid="admin-media-tools"
      aria-label="管理员媒体工具"
    >
      <div className="detail-media-heading">
        <h2>管理工具</h2>
        <div className="detail-media-heading-meta">
          <span>{targetLabel}</span>
        </div>
      </div>

      <div className="admin-grid">
        {/* Left card: Intro / Credits markers */}
        <div className="admin-card">
          <div className="admin-card-head">
            <h3>片头 / 片尾标记</h3>
            <p>自动检测或章节里的标记可以在这里校准；手动保存的不会被自动检测覆盖。</p>
          </div>

          <div className="admin-track" aria-hidden="true">
            <div className="admin-track-bar">
              {calibratableMarkers.map((m) => {
                const leftPct = Math.max(0, Math.min(100, (m.start_ms / totalDurationMs) * 100));
                const widthPct = Math.max(
                  0.6,
                  Math.min(100 - leftPct, ((m.end_ms - m.start_ms) / totalDurationMs) * 100),
                );
                return (
                  <i
                    key={`${m.kind}-${m.start_ms}-${m.end_ms}`}
                    className={`admin-seg is-${m.kind}`}
                    style={{ left: `${leftPct}%`, width: `${widthPct}%` }}
                  />
                );
              })}
            </div>
            <div className="admin-track-ticks">
              <span>0:00</span>
              <span>{formatTimestampMs(totalDurationMs)}</span>
            </div>
          </div>

          <div className="admin-markers">
            {calibratableMarkers.length > 0 ? (
              calibratableMarkers.map((m) => {
                const mk = m.kind as 'intro' | 'credits' | 'recap';
                return (
                  <div key={`${m.kind}-${m.start_ms}`} className="admin-marker admin-marker-item">
                    <span className={`admin-chip is-${mk}`}>
                      {MARKER_KIND_LABELS[mk] ?? m.kind}
                    </span>
                    <span className="admin-marker-time">
                      {formatTimestampMs(m.start_ms)} – {formatTimestampMs(m.end_ms)}
                    </span>
                    <span className="admin-marker-src">
                      {m.source ? (MARKER_SOURCE_LABELS[m.source] ?? m.source) : ''}
                    </span>
                    <button
                      type="button"
                      className="admin-ghost"
                      disabled={adminBusy}
                      onClick={() => void handleDeleteManualMarker(mk, asset.id)}
                    >
                      移除
                    </button>
                  </div>
                );
              })
            ) : (
              <div className="admin-empty">
                还没有标记。保存后，播放到这里会出现「跳过片头 / 片尾」。
              </div>
            )}
          </div>

          <form className="admin-form" onSubmit={handleSaveManualMarker}>
            <div className="admin-form-title">新增或覆盖标记</div>
            <div className="admin-seg-ctl" role="group" aria-label="标记类型">
              {MARKER_KINDS.map((option) => (
                <button
                  key={option.value}
                  type="button"
                  className={markerKind === option.value ? 'is-on' : ''}
                  aria-pressed={markerKind === option.value}
                  onClick={() => setMarkerKind(option.value)}
                >
                  {option.label}
                </button>
              ))}
            </div>

            <div className="admin-fields">
              <label className="is-time">
                <span>开始</span>
                <input
                  type="text"
                  className="admin-input is-mono"
                  aria-label="标记开始时间"
                  placeholder="00:32"
                  value={markerStartInput}
                  onChange={(e) => setMarkerStartInput(e.target.value)}
                  required
                />
              </label>
              <span className="admin-dash" aria-hidden="true">
                –
              </span>
              <label className="is-time">
                <span>结束</span>
                <input
                  type="text"
                  className="admin-input is-mono"
                  aria-label="标记结束时间"
                  placeholder="01:34"
                  value={markerEndInput}
                  onChange={(e) => setMarkerEndInput(e.target.value)}
                  required
                />
              </label>
              <label className="is-grow">
                <span>名称（可选）</span>
                <input
                  type="text"
                  className="admin-input"
                  aria-label="标记标签名称"
                  placeholder="例如 片头曲"
                  value={markerTitleInput}
                  onChange={(e) => setMarkerTitleInput(e.target.value)}
                />
              </label>
            </div>

            <div className="admin-actions">
              <span className="admin-hint">时间可以写秒数或「分:秒」</span>
              <button type="submit" className="admin-primary" disabled={adminBusy}>
                {adminBusy ? '保存中…' : `保存${kindLabel}标记`}
              </button>
            </div>
          </form>
        </div>

        {/* Right card: External subtitles */}
        <form className="admin-card" onSubmit={handleUploadSubtitle}>
          <div className="admin-card-head">
            <h3>外挂字幕</h3>
            <p>上传后会加到这个片源的字幕列表里，播放器和详情页都能选到。</p>
          </div>

          <div
            className={`admin-drop ${subFile ? 'has-file' : ''} ${draggingFile ? 'is-dragging' : ''}`}
            onDragOver={(e) => {
              e.preventDefault();
              setDraggingFile(true);
            }}
            onDragLeave={() => setDraggingFile(false)}
            onDrop={handleDrop}
            onClick={() => fileInputRef.current?.click()}
          >
            <input
              ref={fileInputRef}
              type="file"
              className="admin-drop__input"
              aria-label="字幕文件"
              accept=".srt,.vtt,.ass,.ssa,.sup"
              onClick={(e) => e.stopPropagation()}
              onChange={(e) => pickSubtitleFile(e.target.files?.[0] ?? null)}
            />
            <Icon name="upload" size={26} strokeWidth={1.8} />
            <strong>{subFile ? subFile.name : '拖放或点击选择字幕文件'}</strong>
            <span>
              {subFile
                ? `${formatFileSize(subFile.size)} · 点击可更换文件`
                : '支持 .srt · .vtt · .ass · .ssa · .sup'}
            </span>
          </div>

          <div className="admin-fields">
            <label className="is-time">
              <span>语言代码</span>
              <input
                type="text"
                className="admin-input is-mono"
                aria-label="字幕语言代码"
                placeholder="zho"
                value={subLangInput}
                onChange={(e) => setSubLangInput(e.target.value)}
              />
            </label>
            <label className="is-grow">
              <span>显示名称</span>
              <input
                type="text"
                className="admin-input"
                aria-label="字幕显示名称"
                placeholder={subFile ? deriveSubtitleDisplayTitle('', subFile.name) : '例如 简体中文（外挂）'}
                value={subTitleInput}
                onChange={(e) => setSubTitleInput(e.target.value)}
              />
            </label>
          </div>

          <div className="admin-toggles">
            <button
              type="button"
              role="switch"
              aria-checked={subIsDefault}
              className="admin-toggle"
              onClick={() => setSubIsDefault((v) => !v)}
            >
              <span>设为默认字幕轨</span>
              <small />
              <i className={`admin-switch ${subIsDefault ? 'is-on' : ''}`} aria-hidden="true" />
            </button>
            <button
              type="button"
              role="switch"
              aria-checked={subIsForced}
              className="admin-toggle"
              onClick={() => setSubIsForced((v) => !v)}
            >
              <span>强制字幕轨</span>
              <small>只在外语对白处显示</small>
              <i className={`admin-switch ${subIsForced ? 'is-on' : ''}`} aria-hidden="true" />
            </button>
          </div>

          <div className="admin-actions">
            <span className="admin-hint">
              {subFile ? '已准备好上传' : '请先选择一个字幕文件'}
            </span>
            <button
              type="submit"
              className={`admin-primary ${!subFile || adminBusy ? 'is-disabled' : ''}`}
              disabled={adminBusy || !subFile}
            >
              {adminBusy ? '上传中…' : '上传字幕'}
            </button>
          </div>
        </form>
      </div>
    </section>
  );
}
