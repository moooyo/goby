import { formatDurationMs } from '../../api/adminClient';
import type {
  ArtworkSlot,
  CatalogItemDetail,
  CatalogMediaVersion,
  MetadataDocument,
} from '../../api/adminClient';
import { ItemArtworkManager } from '../../components/ItemArtworkManager';
import { describeMediaVersion } from './metadataHelpers';

export interface MetadataOverviewPanelProps {
  loadedDoc: MetadataDocument;
  loadedItemDetail: CatalogItemDetail | null;
  loadedVersions: CatalogMediaVersion[];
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
  const artworkLocked = Boolean(
    loadedDoc.locked_fields.some((f) => f.trim().toLowerCase() === 'artwork'),
  );
  const displayTitle =
    loadedDoc.metadata.title || loadedItemDetail?.title || `Item #${loadedDoc.item_id}`;

  return (
    <div className="panel">
      <div className="panel-header">
        <div>
          <h2 className="panel-title">
            Item Artwork &amp; Attached Media Versions ({loadedVersions.length})
          </h2>
          <p className="panel-subtitle">
            Live catalog snapshot from <code>GET /api/v1/items/{loadedDoc.item_id}</code>
          </p>
        </div>
      </div>

      <div className="item-preview-card">
        <ItemArtworkManager
          itemId={loadedDoc.item_id}
          itemTitle={displayTitle}
          posterUrl={posterUrl}
          backdropUrl={backdropUrl}
          artworkMap={loadedDoc.metadata.artwork}
          artworkLocked={artworkLocked}
          busySlot={artworkBusySlot}
          onUpload={onUploadArtwork}
          onRequestDelete={onRequestDeleteArtwork}
          onValidationError={onArtworkValidationError}
        />

        <div className="item-preview-meta">
          <div className="item-preview-heading">
            <strong>{displayTitle}</strong>
            <span className="badge badge-acc">
              {loadedDoc.metadata.kind || loadedItemDetail?.kind || 'other'}
            </span>
            {(loadedDoc.metadata.release_year || loadedItemDetail?.release_year) && (
              <span className="muted-mono">
                {loadedDoc.metadata.release_year || loadedItemDetail?.release_year}
              </span>
            )}
            {loadedItemDetail?.library_id ? (
              <span className="badge badge-neutral">Library #{loadedItemDetail.library_id}</span>
            ) : null}
            {loadedItemDetail?.duration_ms ? (
              <span className="muted-mono">{formatDurationMs(loadedItemDetail.duration_ms)}</span>
            ) : null}
          </div>

          {loadedVersions.length === 0 ? (
            <div className="muted-mono">
              {loadedItemDetail
                ? 'No media versions attached to this item (container/series or unlinked entry).'
                : 'Catalog item detail unavailable for this ID.'}
            </div>
          ) : (
            <div className="table-wrap">
              <table className="data-table">
                <thead>
                  <tr>
                    <th>Version ID</th>
                    <th>Label</th>
                    <th>Streams &amp; Container</th>
                    <th>File Path</th>
                    <th>Size</th>
                  </tr>
                </thead>
                <tbody>
                  {loadedVersions.map((ver) => {
                    const info = describeMediaVersion(ver);
                    return (
                      <tr key={ver.id}>
                        <td className="mono">#{ver.id}</td>
                        <td>
                          <strong>{ver.label || 'Default'}</strong>
                          {ver.is_default && <span className="badge badge-ok">default</span>}
                        </td>
                        <td className="mono">{info.summary}</td>
                        <td className="mono">{info.filePath}</td>
                        <td className="mono">{info.sizeLabel}</td>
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
