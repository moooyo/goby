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
      onNotify('Enter valid start and end times (e.g. 00:32 and 01:34).');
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
      onNotify(`Saved manual ${markerKind} marker.`);
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Unable to save manual marker.');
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
      onNotify(`Removed ${kind} marker.`);
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Unable to remove marker.');
    } finally {
      setAdminBusy(false);
    }
  }

  async function handleUploadSubtitle(event: FormEvent) {
    event.preventDefault();
    if (adminBusy || !subFile) return;
    const ext = extractSupportedSubtitleExtension(subFile.name);
    if (!ext) {
      onNotify('Unsupported file extension. Choose .srt, .vtt, .ass, .ssa, or .sup.');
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
      onNotify('External subtitle uploaded.');
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Unable to upload subtitle.');
    } finally {
      setAdminBusy(false);
    }
  }

  return (
    <section
      className="shelf admin-tools-card"
      data-testid="admin-media-tools"
      aria-label="Administrator media tools"
    >
      <div className="shelf__header">
        <h2>Admin Tools · Markers &amp; External Subtitles</h2>
      </div>

      <div className="admin-tools-grid">
        <div className="admin-tools-panel">
          <h3>Manual Intro / Credits Calibration</h3>
          <p className="muted">
            Saved markers use source <code>manual</code> and are never overwritten by automatic
            detection.
          </p>

          {calibratableMarkers.length > 0 && (
            <ul className="admin-marker-list">
              {calibratableMarkers.map((m) => (
                <li key={`${m.kind}-${m.start_ms}`} className="admin-marker-item">
                  <span>
                    <strong>{m.kind.toUpperCase()}</strong> {formatTimestampMs(m.start_ms)} –{' '}
                    {formatTimestampMs(m.end_ms)}
                    {m.source ? <small> ({m.source})</small> : null}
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
                    Remove
                  </button>
                </li>
              ))}
            </ul>
          )}

          <form className="admin-tools-form" onSubmit={handleSaveManualMarker}>
            <div className="settings-row">
              <label className="settings-field">
                <span>Marker Kind</span>
                <select
                  aria-label="Marker kind"
                  value={markerKind}
                  onChange={(e) => setMarkerKind(e.target.value as 'intro' | 'credits' | 'recap')}
                >
                  <option value="intro">Intro</option>
                  <option value="credits">Credits</option>
                  <option value="recap">Recap</option>
                </select>
              </label>
              <label className="settings-field">
                <span>Start (sec or MM:SS)</span>
                <input
                  type="text"
                  aria-label="Marker start time"
                  placeholder="e.g. 00:32"
                  value={markerStartInput}
                  onChange={(e) => setMarkerStartInput(e.target.value)}
                  required
                />
              </label>
              <label className="settings-field">
                <span>End (sec or MM:SS)</span>
                <input
                  type="text"
                  aria-label="Marker end time"
                  placeholder="e.g. 01:34"
                  value={markerEndInput}
                  onChange={(e) => setMarkerEndInput(e.target.value)}
                  required
                />
              </label>
            </div>
            <label className="settings-field">
              <span>Label (optional)</span>
              <input
                type="text"
                aria-label="Marker label"
                placeholder="e.g. Opening"
                value={markerTitleInput}
                onChange={(e) => setMarkerTitleInput(e.target.value)}
              />
            </label>
            <div className="settings-actions">
              <button type="submit" className="btn btn--primary" disabled={adminBusy}>
                {adminBusy ? 'Saving…' : 'Save Manual Marker'}
              </button>
            </div>
          </form>
        </div>

        <div className="admin-tools-panel">
          <h3>Upload External Subtitle</h3>
          <p className="muted">
            Supports <code>.srt</code>, <code>.vtt</code>, <code>.ass</code>, <code>.ssa</code>,
            and Blu-ray <code>.sup</code> (PGS).
          </p>
          <form className="admin-tools-form" onSubmit={handleUploadSubtitle}>
            <label className="settings-field">
              <span>Subtitle File</span>
              <input
                type="file"
                aria-label="Subtitle file"
                accept=".srt,.vtt,.ass,.ssa,.sup"
                onChange={(e) => setSubFile(e.target.files?.[0] ?? null)}
                required
              />
            </label>
            <div className="settings-row">
              <label className="settings-field">
                <span>Language Code</span>
                <input
                  type="text"
                  aria-label="Subtitle language"
                  placeholder="e.g. zho, eng"
                  value={subLangInput}
                  onChange={(e) => setSubLangInput(e.target.value)}
                />
              </label>
              <label className="settings-field">
                <span>Display Title</span>
                <input
                  type="text"
                  aria-label="Subtitle title"
                  placeholder="e.g. Chinese (Uploaded)"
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
                <span>Set as default subtitle track</span>
              </label>
              <label className="settings-checkbox">
                <input
                  type="checkbox"
                  checked={subIsForced}
                  onChange={(e) => setSubIsForced(e.target.checked)}
                />
                <span>Forced subtitle track</span>
              </label>
            </div>
            <div className="settings-actions">
              <button type="submit" className="btn btn--primary" disabled={adminBusy || !subFile}>
                {adminBusy ? 'Uploading…' : 'Upload Subtitle'}
              </button>
            </div>
          </form>
        </div>
      </div>
    </section>
  );
}
