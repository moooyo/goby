import { useEffect, useMemo, useRef, useState, type CSSProperties, type KeyboardEvent, type PointerEvent } from 'react';
import { useQuery } from '@goby/shared/queryCache';
import { BifThumbnailCache, findBifFrameAtMs, type BifArchive } from '../../lib/bif.ts';
import { api, safeResolveMediaUrl, type MediaAsset, type MediaStream, type MediaTimelineResponse, type MediaTimelineSubtitle } from '../../lib/api.ts';
import { formatBitrateBps, formatTimestampMs } from '../../lib/format.ts';
import { formatFileSize } from '../../lib/preferences.ts';
import {
  formatAudioChannels,
  formatAudioMark,
  formatDynamicRangeMark,
  formatResolutionMark,
  formatStreamPrimaryLabel,
} from './detailHelpers.ts';
import {
  clipTimelineCues,
  fetchTimelineAnalysis,
  fetchTimelineCues,
  fetchTimelineFrames,
  sampleTimelineFrames,
  timelineTime,
  waveformPaths,
  type TimelineInterval,
} from './mediaTimelineData.ts';
import './detail-media-timeline.css';

const ratio = (pos: number, duration: number) => (duration > 0 ? (100 * Math.max(0, Math.min(pos, duration))) / duration : 0);

function formatTimecodeHMS(ms: number): string {
  const totalSec = Math.max(0, Math.floor(ms / 1000));
  const hours = Math.floor(totalSec / 3600);
  const minutes = Math.floor((totalSec % 3600) / 60);
  const seconds = totalSec % 60;
  return `${String(hours).padStart(2, '0')}:${String(minutes).padStart(2, '0')}:${String(seconds).padStart(2, '0')}`;
}

function useTimelineFrames(url: string | undefined) {
  const [result, setResult] = useState<{ url: string; archive?: BifArchive }>();
  useEffect(() => {
    if (!url) return;
    const controller = new AbortController();
    void fetchTimelineFrames(url, controller.signal).then(
      (archive) => { if (!controller.signal.aborted) setResult({ url, archive }); },
      () => { if (!controller.signal.aborted) setResult({ url }); },
    );
    return () => controller.abort();
  }, [url]);
  return result?.url === url ? result : undefined;
}

function useBifThumbnails(archive: BifArchive | undefined) {
  const [cache, setCache] = useState<{ archive: BifArchive; thumbnails: BifThumbnailCache }>();
  useEffect(() => {
    if (!archive) return;
    const thumbnails = new BifThumbnailCache(archive, 24);
    setCache({ archive, thumbnails });
    return () => thumbnails.dispose();
  }, [archive]);
  return archive && cache?.archive === archive ? cache.thumbnails : undefined;
}

export function DetailMediaTimeline({ itemId, versionId, asset, partIndex, fallbackArtworkUrl }: {
  itemId: number;
  versionId: number;
  asset: MediaAsset;
  partIndex?: number;
  fallbackArtworkUrl?: string;
}) {
  const query = useQuery(
    ['item', itemId, 'media-timeline', versionId, asset.id, partIndex, asset.media_revision],
    (signal) =>
      api.v1('getItemMediaTimeline', {
        path: { itemId },
        query: { asset_id: asset.id, version_id: versionId, part_index: partIndex },
        options: { signal },
      }),
    { staleTimeMs: 15_000 },
  );

  const timeline = query.data;
  const duration = timeline?.duration_ms || asset.duration_ms || 0;
  const sourceOffset = timeline?.source_offset_ms ?? 0;

  const [cursor, setCursor] = useState<number>();
  const streams = asset.streams ?? [];
  const video = streams.find((stream) => stream.kind === 'video');
  const audioStreams = streams.filter((stream) => stream.kind === 'audio');
  const subtitleStreams = streams.filter((stream) => stream.kind === 'subtitle');

  const defaultAudioIndex = (audioStreams.find((s) => s.is_default) ?? audioStreams[0])?.stream_index;
  const defaultSubtitleIndex = (subtitleStreams.find((s) => s.is_default) ?? subtitleStreams[0])?.stream_index;
  const [selectedAudioIndex, setSelectedAudioIndex] = useState<number | undefined>(defaultAudioIndex);
  const [selectedSubtitleIndex, setSelectedSubtitleIndex] = useState<number | undefined>(defaultSubtitleIndex);

  const activeAudioIndex = audioStreams.some((s) => s.stream_index === selectedAudioIndex)
    ? selectedAudioIndex
    : defaultAudioIndex;
  const activeSubtitleIndex = subtitleStreams.some((s) => s.stream_index === selectedSubtitleIndex)
    ? selectedSubtitleIndex
    : defaultSubtitleIndex;
  const selectedAudioStream = audioStreams.find((s) => s.stream_index === activeAudioIndex) ?? audioStreams[0];

  const resumeMs = timeline?.resume_ms;
  const position = duration > 0 ? Math.max(0, Math.min(duration, cursor ?? resumeMs ?? 0)) : 0;
  const isAtResume = cursor === undefined && resumeMs !== undefined && resumeMs > 0;

  const framesResult = useTimelineFrames(timeline?.trickplay_url);
  const archive = framesResult?.archive;
  const thumbnails = useBifThumbnails(archive);
  const sampledFrames = useMemo(
    () => (archive && duration > 0 ? sampleTimelineFrames(archive, sourceOffset, duration, 12) : []),
    [archive, sourceOffset, duration],
  );
  const loadingFrames = Boolean(timeline?.trickplay_url && !framesResult);

  const activeBifUrl = useMemo(() => {
    if (!archive || !thumbnails || duration <= 0) return undefined;
    const frame = findBifFrameAtMs(archive, sourceOffset + Math.min(position, Math.max(0, duration - 1)));
    const timestamp = frame && frame.timestampMs >= sourceOffset ? frame.timestampMs : sampledFrames[0]?.timestampMs;
    return timestamp !== undefined ? thumbnails.getUrlAtMs(timestamp) ?? undefined : undefined;
  }, [archive, thumbnails, duration, sourceOffset, position, sampledFrames]);

  const analysisURL = timeline?.analysis_url;
  const analysis = useQuery(
    analysisURL && asset.duration_ms > 0 ? ['detail-timeline-analysis', analysisURL, asset.duration_ms] : null,
    (signal) => fetchTimelineAnalysis(analysisURL!, asset.duration_ms, signal),
    { staleTimeMs: 120_000 },
  );

  const resolutionMark = formatResolutionMark(video);
  const dynamicRangeMark = formatDynamicRangeMark(video);
  const audioMark = formatAudioMark(selectedAudioStream, asset);

  const hudLeft = video
    ? [video.codec.toUpperCase(), video.bit_depth ? `${video.bit_depth}-bit` : ''].filter(Boolean).join(' · ')
    : '暂无编码信息';
  const hudRight = [
    asset.container?.toUpperCase(),
    formatBitrateBps(asset.bitrate_bps),
    !asset.bitrate_bps && asset.file_size ? formatFileSize(asset.file_size) : '',
  ].filter(Boolean).join(' · ');
  const v1Spec = [video?.codec.toUpperCase(), formatBitrateBps(asset.bitrate_bps)].filter(Boolean).join(' · ') || '剧照';

  const lanesRef = useRef<HTMLDivElement>(null);
  const draggingRef = useRef(false);

  function scrubAtClientX(clientX: number) {
    const lanes = lanesRef.current;
    if (!lanes || duration <= 0) return;
    const rect = lanes.getBoundingClientRect();
    if (rect.width <= 0) return;
    const fraction = Math.max(0, Math.min(1, (clientX - rect.left) / rect.width));
    setCursor(Math.round(fraction * duration));
  }

  function handlePointerDown(event: PointerEvent<HTMLDivElement>) {
    if (duration <= 0 || event.button !== 0) return;
    draggingRef.current = true;
    event.currentTarget.setPointerCapture(event.pointerId);
    scrubAtClientX(event.clientX);
  }

  function handlePointerMove(event: PointerEvent<HTMLDivElement>) {
    if (!draggingRef.current) return;
    scrubAtClientX(event.clientX);
  }

  function handlePointerEnd(event: PointerEvent<HTMLDivElement>) {
    if (!draggingRef.current) return;
    draggingRef.current = false;
    if (event.currentTarget.hasPointerCapture(event.pointerId)) {
      event.currentTarget.releasePointerCapture(event.pointerId);
    }
  }

  function handleLanesKeyDown(event: KeyboardEvent<HTMLDivElement>) {
    if (duration <= 0) return;
    const step = Math.max(1000, Math.round(duration * 0.02));
    if (event.key === 'ArrowRight') {
      event.preventDefault();
      setCursor(Math.min(duration, position + step));
    } else if (event.key === 'ArrowLeft') {
      event.preventDefault();
      setCursor(Math.max(0, position - step));
    } else if (event.key === 'Home') {
      event.preventDefault();
      setCursor(0);
    } else if (event.key === 'End') {
      event.preventDefault();
      setCursor(duration);
    }
  }

  const playheadPct = ratio(position, duration);
  const playheadPillAlign = playheadPct < 14 ? 'is-start' : playheadPct > 86 ? 'is-end' : '';
  const playheadLabel = isAtResume
    ? `上次看到 ${formatTimestampMs(resumeMs)}`
    : formatTimestampMs(position);

  const rulerTicks = [
    { fraction: 0, style: { left: '0%' } as CSSProperties },
    { fraction: 0.25, style: { left: '25%', transform: 'translateX(-50%)' } as CSSProperties },
    { fraction: 0.5, style: { left: '50%', transform: 'translateX(-50%)' } as CSSProperties },
    { fraction: 0.75, style: { left: '75%', transform: 'translateX(-50%)' } as CSSProperties },
    { fraction: 1, style: { right: '0%' } as CSSProperties },
  ];

  const fallbackArtworkSrc = safeResolveMediaUrl(api, fallbackArtworkUrl);
  const viewfinderSrc = activeBifUrl || fallbackArtworkSrc || '';
  const chapters = timeline?.markers ?? [];

  return (
    <>
      <div className="detail-media-top">
        <div className="detail-viewfinder">
          {viewfinderSrc && <img className="detail-viewfinder-art" src={viewfinderSrc} alt="" />}
          <span className="detail-viewfinder-shade" aria-hidden="true" />
          <i className="viewfinder-corner top-left" aria-hidden="true" />
          <i className="viewfinder-corner top-right" aria-hidden="true" />
          <i className="viewfinder-corner bottom-left" aria-hidden="true" />
          <i className="viewfinder-corner bottom-right" aria-hidden="true" />
          <span className="viewfinder-cross" aria-hidden="true" />
          <div className="detail-hud top">
            <span><i aria-hidden="true" />原画</span>
            <span>TC {formatTimecodeHMS(position)}</span>
          </div>
          <div className="detail-hud bottom">
            <span>{hudLeft}</span>
            <span>{hudRight}</span>
          </div>
        </div>

        <div className="detail-format-marks">
          {video && (
            <div>
              <div className="detail-format-title">{resolutionMark.title}</div>
              {resolutionMark.spec && <div className="detail-format-spec">{resolutionMark.spec}</div>}
            </div>
          )}
          {video && (
            <div>
              <div className="detail-format-title">{dynamicRangeMark.title}</div>
              {dynamicRangeMark.spec && <div className="detail-format-spec">{dynamicRangeMark.spec}</div>}
            </div>
          )}
          {audioMark && (
            <div>
              <div className="detail-format-title">{audioMark.title}</div>
              {audioMark.spec && <div className="detail-format-spec">{audioMark.spec}</div>}
            </div>
          )}
          {!video && !audioMark && <p className="detail-empty-inline">暂无媒体规格</p>}
        </div>
      </div>

      {query.error ? (
        <div className="detail-timeline detail-media-timeline detail-timeline-status" role="status">
          <span>无法载入时间轴。</span>
          <button className="btn btn--ghost" type="button" onClick={() => void query.refetch()}>重试</button>
        </div>
      ) : (
        <div className="detail-timeline detail-media-timeline" aria-label="媒体时间轴">
          <div className="detail-track-labels">
            <div className="detail-track-ruler-spacer" aria-hidden="true" />
            <div className="detail-track-label video">
              <div><code>V1</code><strong>视频</strong></div>
              <small>{v1Spec}</small>
            </div>
            {audioStreams.map((stream, index) => {
              const selected = stream.stream_index === activeAudioIndex;
              const ch = formatAudioChannels(stream.channels, stream.channel_layout);
              return (
                <button key={stream.stream_index} type="button"
                  className={`detail-track-label audio${selected ? ' is-selected' : ''}`}
                  aria-pressed={selected}
                  onClick={() => setSelectedAudioIndex(stream.stream_index)}>
                  <div><code>A{index + 1}</code><strong>{formatStreamPrimaryLabel(stream, 'audio')}</strong></div>
                  <small>{[stream.codec.toUpperCase(), ch].filter(Boolean).join(' ')}</small>
                </button>
              );
            })}
            {subtitleStreams.map((stream, index) => {
              const selected = stream.stream_index === activeSubtitleIndex;
              return (
                <button key={stream.stream_index} type="button"
                  className={`detail-track-label subtitle${selected ? ' is-selected' : ''}`}
                  aria-pressed={selected}
                  onClick={() => setSelectedSubtitleIndex(stream.stream_index)}>
                  <code>S{index + 1}</code>
                  <strong>{formatStreamPrimaryLabel(stream, 'subtitle')}</strong>
                  <small>{stream.codec.toUpperCase()}</small>
                </button>
              );
            })}
          </div>

          <div
            ref={lanesRef}
            className={`detail-track-lanes${duration > 0 ? ' is-scrubbable' : ''}`}
            role="slider"
            tabIndex={duration > 0 ? 0 : -1}
            aria-label="拖动浏览媒体时间轴"
            aria-valuemin={0}
            aria-valuemax={duration}
            aria-valuenow={Math.round(position)}
            aria-valuetext={formatTimecodeHMS(position)}
            onPointerDown={handlePointerDown}
            onPointerMove={handlePointerMove}
            onPointerUp={handlePointerEnd}
            onPointerCancel={handlePointerEnd}
            onLostPointerCapture={handlePointerEnd}
            onKeyDown={handleLanesKeyDown}
          >
            <div className="detail-time-ruler" aria-hidden="true">
              {rulerTicks.map(({ fraction, style }) => {
                const obscured = duration > 0 && Math.abs(fraction * 100 - playheadPct) < (isAtResume ? 11 : 7);
                return (
                  <span key={fraction} style={obscured ? { ...style, opacity: 0 } : style}>
                    {duration > 0 ? formatTimecodeHMS(duration * fraction) : '00:00:00'}
                  </span>
                );
              })}
            </div>

            <div className="detail-filmstrip" title={sampledFrames.length > 0 ? '影片预览时间轴' : '暂无时间轴缩略图'}>
              {sampledFrames.length > 0 && thumbnails ? (
                sampledFrames.map(({ index, timestampMs }) => (
                  <span key={index} className="detail-filmstrip-frame">
                    <img src={thumbnails.getUrlAtMs(timestampMs) ?? undefined} alt="" draggable={false} />
                  </span>
                ))
              ) : (
                <>
                  {fallbackArtworkSrc && (
                    <img className="detail-filmstrip-fallback" src={fallbackArtworkSrc} alt="" draggable={false} />
                  )}
                  <span className="detail-filmstrip-empty-note">
                    {query.isLoading || loadingFrames ? '正在载入缩略图…' : '暂无时间轴缩略图'}
                  </span>
                </>
              )}
              {duration > 0 && chapters.map((mark, index) => (
                <i key={index} className="detail-chapter-mark" style={{ left: `${ratio(mark.start_ms, duration)}%` }} />
              ))}
            </div>

            {audioStreams.map((stream) => (
              <AudioTrackLane
                key={stream.stream_index}
                stream={stream}
                selected={stream.stream_index === activeAudioIndex}
                buckets={analysis.data?.audio.find((row) => row.stream_index === stream.stream_index)?.buckets}
                sourceDuration={asset.duration_ms}
                sourceOffset={sourceOffset}
                duration={duration}
              />
            ))}

            {subtitleStreams.map((stream) => (
              <SubtitleTrackLane
                key={stream.stream_index}
                stream={stream}
                selected={stream.stream_index === activeSubtitleIndex}
                textTrack={timeline?.subtitles.find((row) => row.stream_index === stream.stream_index)}
                bitmapIntervals={analysis.data?.bitmap.find((row) => row.stream_index === stream.stream_index)?.intervals}
                sourceOffset={sourceOffset}
                duration={duration}
              />
            ))}

            {duration > 0 && (
              <div className="detail-playhead" style={{ left: `${playheadPct}%` }} aria-hidden="true">
                <span className={playheadPillAlign}>{playheadLabel}</span>
              </div>
            )}
          </div>
        </div>
      )}
    </>
  );
}

function AudioTrackLane({ stream, selected, buckets, sourceDuration, sourceOffset, duration }: {
  stream: MediaStream;
  selected: boolean;
  buckets?: (readonly [number, number] | null)[];
  sourceDuration: number;
  sourceOffset: number;
  duration: number;
}) {
  const paths = useMemo(
    () => (buckets && sourceDuration > 0 && duration > 0 ? waveformPaths(buckets as ([number, number] | null)[], sourceDuration, sourceOffset, duration) : undefined),
    [buckets, sourceDuration, sourceOffset, duration],
  );
  return (
    <div className={`detail-audio-lane${selected ? ' is-selected' : ''}${paths ? ' has-waveform' : ''}`}
      data-stream-index={stream.stream_index} aria-hidden="true">
      {paths ? (
        <svg className="detail-waveform-svg" viewBox="0 0 1000 46" preserveAspectRatio="none">
          <path className="detail-waveform-gaps" d={paths.gaps} vectorEffect="non-scaling-stroke" />
          <path className="detail-waveform-peaks" d={paths.peaks} vectorEffect="non-scaling-stroke" />
        </svg>
      ) : (
        <span className="detail-lane-baseline" />
      )}
    </div>
  );
}

function SubtitleTrackLane({ stream, selected, textTrack, bitmapIntervals, sourceOffset, duration }: {
  stream: MediaStream;
  selected: boolean;
  textTrack?: MediaTimelineSubtitle;
  bitmapIntervals?: TimelineInterval[];
  sourceOffset: number;
  duration: number;
}) {
  const subtitleQuery = useQuery(
    textTrack ? (['detail-timeline-subtitle', textTrack.url] as const) : null,
    (signal) => fetchTimelineCues(textTrack!.url, textTrack!.codec, signal),
    { staleTimeMs: 120_000 },
  );

  const cuePath = useMemo(() => {
    if (duration <= 0) return '';
    let intervals: TimelineInterval[] = [];
    if (textTrack && subtitleQuery.data) {
      intervals = clipTimelineCues(subtitleQuery.data, sourceOffset, duration).map(({ startMs, endMs }) => [startMs, endMs]);
    } else if (bitmapIntervals) {
      intervals = bitmapIntervals.flatMap(([startMs, endMs]): TimelineInterval[] => {
        const start = Math.max(0, startMs - sourceOffset);
        const end = Math.min(duration, endMs - sourceOffset);
        return end > start ? [[start, end]] : [];
      });
    }
    return intervals
      .map(([start, end]) => {
        const x1 = (ratio(start, duration) * 10).toFixed(2);
        const x2 = Math.max(Number(x1) + 1.2, ratio(end, duration) * 10).toFixed(2);
        return `M${x1},12H${x2}`;
      })
      .join('');
  }, [textTrack, subtitleQuery.data, bitmapIntervals, sourceOffset, duration]);

  return (
    <div className={`detail-subtitle-lane${selected ? ' is-selected' : ''}`}
      data-stream-index={stream.stream_index} aria-hidden="true">
      {cuePath ? (
        <svg className="detail-cue-svg" viewBox="0 0 1000 24" preserveAspectRatio="none">
          <path d={cuePath} />
        </svg>
      ) : (
        <span className="detail-lane-baseline" />
      )}
    </div>
  );
}

export type { MediaTimelineResponse };
export { timelineTime };
