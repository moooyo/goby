import { formatDurationMs } from '../../lib/format';
import type {
  ArtworkSlot,
  ItemDetail,
  MediaVersion,
  MetadataDocument,
} from '../../api/adminClient';
import { ItemArtworkManager } from '../../components/ItemArtworkManager';
import { describeMediaVersion, formatItemKind } from './metadataHelpers';

export interface MetadataOverviewPanelProps {
  loadedDoc: MetadataDocument;
  loadedItemDetail: ItemDetail | null;
  loadedVersions: MediaVersion[];
  artworkBusySlot: ArtworkSlot | null;
  onUploadArtwork: (slot: ArtworkSlot, file: File) => void;
  onRequestDeleteArtwork: (slot: ArtworkSlot) => void;
  onArtworkValidationError: (message: string) => void;
}

export function MetadataOverviewPanel({
  loadedDoc,
  loadedItemDetail,
  loadedVersions,
  artworkBusySlot,
  onUploadArtwork,
  onRequestDeleteArtwork,
  onArtworkValidationError,
}: MetadataOverviewPanelProps) {
  const posterUrl = loadedItemDetail?.poster_url || loadedItemDetail?.artwork_urls?.poster;
  const backdropUrl = loadedItemDetail?.backdrop_url || loadedItemDetail?.artwork_urls?.backdrop;
  const lockedFields = loadedDoc.locked_fields ?? [];
  const meta = loadedDoc.metadata;
  const artworkLocked = Boolean(
    lockedFields.some((f) => {
      const normalized = f.trim().toLowerCase();
      return normalized === 'artwork' || normalized === 'poster' || normalized === 'backdrop';
    }),
  );
  const displayTitle =
    meta?.title || loadedItemDetail?.title || `条目 #${loadedDoc.item_id}`;
  const kindLabel = formatItemKind(meta?.kind || loadedItemDetail?.kind);
  const releaseYear = meta?.release_year || loadedItemDetail?.release_year;

  return (
    <div className="panel">
      <div className="panel-header">
        <div>
          <div className="item-preview-heading">
            <h2 className="panel-title">{displayTitle}</h2>
            <span className="badge badge-acc">{kindLabel}</span>
            {releaseYear ? <span className="muted-mono">{releaseYear}</span> : null}
            <span className="badge badge-neutral">#{loadedDoc.item_id}</span>
            {loadedItemDetail?.library_id ? (
              <span className="badge badge-neutral">媒体库 #{loadedItemDetail.library_id}</span>
            ) : null}
            {loadedItemDetail?.duration_ms ? (
              <span className="muted-mono">{formatDurationMs(loadedItemDetail.duration_ms)}</span>
            ) : null}
            {lockedFields.length > 0 && (
              <span className="badge badge-acc">
                {lockedFields.length} 项字段已锁定
              </span>
            )}
          </div>
          <p className="panel-subtitle">
            管理当前条目的海报与背景图，并查看已关联的 {loadedVersions.length} 个媒体版本。
          </p>
        </div>
      </div>

      <div className="item-preview-card">
        <ItemArtworkManager
          itemId={loadedDoc.item_id}
          itemTitle={displayTitle}
          posterUrl={posterUrl}
          backdropUrl={backdropUrl}
          artworkMap={meta?.artwork}
          artworkLocked={artworkLocked}
          busySlot={artworkBusySlot}
          onUpload={onUploadArtwork}
          onRequestDelete={onRequestDeleteArtwork}
          onValidationError={onArtworkValidationError}
        />

        <div className="item-preview-meta">
          <div className="item-versions-header">
            <h3 className="subpanel-title">已关联媒体版本（{loadedVersions.length}）</h3>
          </div>

          {loadedVersions.length === 0 ? (
            <div className="muted-mono">
              {loadedItemDetail
                ? '此条目当前未关联具体媒体文件（可能为剧集、季等合集容器或尚未绑定文件）。'
                : '暂无法获取此条目的版本详情。'}
            </div>
          ) : (
            <div className="table-wrap">
              <table className="data-table table--cards-mobile">
                <thead>
                  <tr>
                    <th>版本编号</th>
                    <th>版本名称</th>
                    <th>音视频与封装</th>
                    <th>文件路径</th>
                    <th>大小</th>
                  </tr>
                </thead>
                <tbody>
                  {loadedVersions.map((ver) => {
                    const info = describeMediaVersion(ver);
                    return (
                      <tr key={ver.id}>
                        <td className="mono" style={{ whiteSpace: 'nowrap' }} data-label="版本编号">
                          #{ver.id}
                        </td>
                        <td data-label="版本名称">
                          <strong>{ver.label || '默认版本'}</strong>
                          {ver.is_default && <span className="badge badge-ok">默认</span>}
                        </td>
                        <td className="mono metadata-cell-wrap" data-label="音视频与封装">
                          {info.summary}
                        </td>
                        <td className="mono metadata-cell-path" data-label="文件路径">
                          {info.filePath}
                        </td>
                        <td className="mono" style={{ whiteSpace: 'nowrap' }} data-label="大小">
                          {info.sizeLabel}
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
          )}
        </div>
      </div>
    </div>
  );
}
