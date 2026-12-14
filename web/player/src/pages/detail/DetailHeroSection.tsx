import { Icon } from '../../components/Icons';
import type { ItemDetail, ItemSummary, MediaAsset, MediaVersion } from '../../lib/api.ts';
import {
  formatBitrateBps,
  formatDurationMs,
  formatEpisodeCode,
  formatKindLabel,
  formatRemainingMs,
  progressPercent,
} from '../../lib/format.ts';
import { formatFileSize } from '../../lib/preferences.ts';
import { formatVersionOptionLabel } from '../../lib/upNext.ts';
import { DetailListPicker } from './DetailListPicker.tsx';

export interface DetailHeroSectionProps {
  detail: ItemDetail;
  isPlayable: boolean;
  posterSrc: string;
  rawPosterSrc: string;
  onPosterError: (src: string) => void;
  versions: MediaVersion[];
  selectedVersion: MediaVersion | undefined;
  onSelectVersionId: (versionId: number | null) => void;
  asset: MediaAsset | undefined;
  selectedAssetId: number | undefined;
  albumTracks: ItemSummary[];
  nextEpisodeToPlay: ItemSummary | undefined;
  allowDownload: boolean;
  busyAction: boolean;
  onBusyChange: (busy: boolean) => void;
  showListPicker: boolean;
  onToggleListPicker: () => void;
  onCloseListPicker: () => void;
  onPlayItem: (itemId: number, restart?: boolean, assetId?: number) => void;
  onPlayTracks?: (tracks: readonly ItemSummary[], startIndex?: number) => void;
  onEnqueueTrack?: (track: ItemSummary) => void;
  onToggleWatched: () => void;
  onToggleFavorite: () => void;
  onDownloadAsset: (assetId?: number) => void;
  onNotify: (message: string) => void;
}

export function DetailHeroSection({
  detail,
  isPlayable,
  posterSrc,
  rawPosterSrc,
  onPosterError,
  versions,
  selectedVersion,
  onSelectVersionId,
  asset,
  selectedAssetId,
  albumTracks,
  nextEpisodeToPlay,
  allowDownload,
  busyAction,
  onBusyChange,
  showListPicker,
  onToggleListPicker,
  onCloseListPicker,
  onPlayItem,
  onPlayTracks,
  onEnqueueTrack,
  onToggleWatched,
  onToggleFavorite,
  onDownloadAsset,
  onNotify,
}: DetailHeroSectionProps) {
  const resumeMs = detail.user_state?.position_ms ?? 0;
  const pct = progressPercent(detail);
  const videoStream = asset?.streams?.find((s) => s.kind === 'video');
  const audioStreams = asset?.streams?.filter((s) => s.kind === 'audio') ?? [];
  const subStreams = asset?.streams?.filter((s) => s.kind === 'subtitle') ?? [];

  return (
    <section className="detail-hero">
      <div className="detail-poster">
        {posterSrc ? (
          <img src={posterSrc} alt={detail.title} onError={() => onPosterError(rawPosterSrc)} />
        ) : (
          <div className="media-card__placeholder detail-poster__placeholder" aria-hidden="true">
            <span className="media-card__kind-tag">{formatKindLabel(detail.kind)}</span>
            <span className="media-card__monogram">{detail.title.slice(0, 2).toUpperCase()}</span>
          </div>
        )}
      </div>

      <div className="detail-copy">
        <div className="detail-kicker">
          <span>{formatKindLabel(detail.kind)}</span>
          {detail.kind === 'episode' && (
            <span>{formatEpisodeCode(detail.group_num, detail.item_num)}</span>
          )}
          {detail.release_year ? <span>{detail.release_year}</span> : null}
          {detail.duration_ms ? <span>{formatDurationMs(detail.duration_ms)}</span> : null}
          {detail.community_rating ? <span>★ {detail.community_rating.toFixed(1)}</span> : null}
        </div>

        <h1>{detail.title}</h1>
        {detail.tagline && <p className="detail-tagline">{detail.tagline}</p>}

        {isPlayable && versions.length > 1 && (
          <div className="version-picker">
            <label htmlFor="detail-version-select" className="version-picker__label">
              Version
            </label>
            <select
              id="detail-version-select"
              aria-label="Media version"
              className="version-picker__select"
              value={selectedVersion?.id ?? ''}
              onChange={(e) => onSelectVersionId(e.target.value ? Number(e.target.value) : null)}
            >
              <option value="">Automatic</option>
              {versions.map((ver) => (
                <option key={ver.id} value={ver.id}>
                  {formatVersionOptionLabel(ver)}
                </option>
              ))}
            </select>
          </div>
        )}

        <div className="detail-actions">
          {isPlayable && detail.kind !== 'track' && (
            <>
              <button
                type="button"
                className="btn btn--primary"
                onClick={() => onPlayItem(detail.id, false, selectedAssetId)}
              >
                <Icon name="play" size={16} />
                <span>
                  {resumeMs > 0
                    ? `Resume (${formatRemainingMs(resumeMs, detail.duration_ms) || `${Math.round(pct)}%`})`
                    : 'Play'}
                </span>
              </button>
              {resumeMs > 0 && (
                <button
                  type="button"
                  className="btn btn--ghost"
                  onClick={() => onPlayItem(detail.id, true, selectedAssetId)}
                >
                  <Icon name="restart" size={16} />
                  <span>Start Over</span>
                </button>
              )}
            </>
          )}

          {detail.kind === 'track' && (
            <>
              <button
                type="button"
                className="btn btn--primary"
                onClick={() =>
                  onPlayTracks
                    ? onPlayTracks([detail], 0)
                    : onPlayItem(detail.id, false, selectedAssetId)
                }
              >
                <Icon name="play" size={16} />
                <span>Play Track</span>
              </button>
              {onEnqueueTrack && (
                <button
                  type="button"
                  className="btn btn--ghost"
                  onClick={() => onEnqueueTrack(detail)}
                >
                  <Icon name="plus" size={16} />
                  <span>Add to Queue</span>
                </button>
              )}
            </>
          )}

          {detail.kind === 'album' && albumTracks.length > 0 && onPlayTracks && (
            <button
              type="button"
              className="btn btn--primary"
              onClick={() => onPlayTracks(albumTracks, 0)}
            >
              <Icon name="play" size={16} />
              <span>Play Album ({albumTracks.length})</span>
            </button>
          )}

          {detail.kind === 'series' && nextEpisodeToPlay && (
            <button
              type="button"
              className="btn btn--primary"
              onClick={() => onPlayItem(nextEpisodeToPlay.id, false)}
            >
              <Icon name="play" size={16} />
              <span>
                Play{' '}
                {formatEpisodeCode(nextEpisodeToPlay.group_num, nextEpisodeToPlay.item_num) ||
                  nextEpisodeToPlay.title}
              </span>
            </button>
          )}

          <button
            type="button"
            className={`btn btn--ghost ${detail.user_state.watched ? 'is-active' : ''}`}
            disabled={busyAction}
            onClick={onToggleWatched}
          >
            <Icon name="check" size={16} />
            <span>{detail.user_state.watched ? 'Watched' : 'Mark Watched'}</span>
          </button>

          <button
            type="button"
            className={`btn btn--ghost ${detail.user_state.favorite ? 'is-active' : ''}`}
            disabled={busyAction}
            onClick={onToggleFavorite}
          >
            <Icon name={detail.user_state.favorite ? 'heartFilled' : 'heart'} size={16} />
            <span>{detail.user_state.favorite ? 'Favorited' : 'Favorite'}</span>
          </button>

          <button
            type="button"
            className={`btn btn--ghost ${showListPicker ? 'is-active' : ''}`}
            disabled={busyAction}
            onClick={onToggleListPicker}
          >
            <Icon name="plus" size={16} />
            <span>Add to List</span>
          </button>

          {allowDownload && isPlayable && asset && (
            <button
              type="button"
              className="btn btn--ghost"
              disabled={busyAction}
              onClick={() => onDownloadAsset(asset.id)}
            >
              <Icon name="download" size={16} />
              <span>
                Download
                {asset.file_size ? ` (${formatFileSize(asset.file_size)})` : ''}
              </span>
            </button>
          )}
        </div>

        {showListPicker && (
          <DetailListPicker
            itemId={detail.id}
            busyAction={busyAction}
            onBusyChange={onBusyChange}
            onClose={onCloseListPicker}
            onNotify={onNotify}
          />
        )}

        {detail.overview && <p className="detail-overview">{detail.overview}</p>}

        {detail.genres && detail.genres.length > 0 && (
          <div className="chip-row">
            {detail.genres.map((genre) => (
              <span key={genre} className="chip">
                {genre}
              </span>
            ))}
          </div>
        )}

        {asset && (
          <dl className="tech-specs">
            {asset.container && (
              <div>
                <dt>Container</dt>
                <dd>{asset.container.toUpperCase()}</dd>
              </div>
            )}
            {videoStream && (
              <div>
                <dt>Video</dt>
                <dd>
                  {[
                    videoStream.codec.toUpperCase(),
                    videoStream.width && videoStream.height
                      ? `${videoStream.width}×${videoStream.height}`
                      : '',
                    videoStream.bit_depth ? `${videoStream.bit_depth}-bit` : '',
                  ]
                    .filter(Boolean)
                    .join(' · ')}
                </dd>
              </div>
            )}
            {asset.bitrate_bps > 0 && (
              <div>
                <dt>Bitrate</dt>
                <dd>{formatBitrateBps(asset.bitrate_bps)}</dd>
              </div>
            )}
            {audioStreams.length > 0 && (
              <div>
                <dt>Audio</dt>
                <dd>
                  {audioStreams
                    .map((a) =>
                      [
                        a.language?.toUpperCase(),
                        a.codec.toUpperCase(),
                        a.channels ? `${a.channels}ch` : '',
                      ]
                        .filter(Boolean)
                        .join(' '),
                    )
                    .join(', ')}
                </dd>
              </div>
            )}
            {subStreams.length > 0 && (
              <div>
                <dt>Subtitles</dt>
                <dd>
                  {subStreams
                    .map((s) =>
                      [s.language?.toUpperCase() || s.title, s.codec.toUpperCase()]
                        .filter(Boolean)
                        .join(' '),
                    )
                    .join(', ')}
                </dd>
              </div>
            )}
          </dl>
        )}
      </div>
    </section>
  );
}
