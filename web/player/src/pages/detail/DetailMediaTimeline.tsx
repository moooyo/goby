import { useEffect, useMemo, useState, type CSSProperties } from 'react';
import { useQuery } from '@goby/shared/queryCache';
import { BifThumbnailCache, findActiveChapter, findBifFrameAtMs, type BifArchive } from '../../lib/bif.ts';
import { api, type MediaTimelineResponse, type MediaTimelineMarker, type MediaAsset } from '../../lib/api.ts';
import { clipTimelineCues, fetchTimelineCues, fetchTimelineFrames, sampleTimelineFrames, timelineTime } from './mediaTimelineData.ts';
import './detail-media-timeline.css';

const markLabels: Record<string, string> = { chapter: '章节', intro: '片头', credits: '片尾', recap: '前情提要' };
const labelMarker = (mark: MediaTimelineMarker) => mark.title || markLabels[mark.kind] || mark.kind;
const ratio = (pos: number, duration: number) => 100 * Math.max(0, Math.min(pos, duration)) / duration;

export function DetailMediaTimeline({ itemId, versionId, asset, partIndex }: {
  itemId: number;
  versionId: number;
  asset: MediaAsset;
  partIndex?: number;
}) {
  const query = useQuery(['item', itemId, 'media-timeline', versionId, asset.id, partIndex, asset.media_revision], (signal) =>
    api.v1('getItemMediaTimeline', { path: { itemId }, query: { asset_id: asset.id, version_id: versionId, part_index: partIndex }, options: { signal } }),
  { staleTimeMs: 15_000 });

  return (
    <section className="detail-media-timeline" aria-label="媒体时间轴">
      <h3>媒体时间轴</h3>
      {query.error ? (
        <p className="detail-timeline-muted" role="status">无法载入时间轴。 <button className="btn btn--ghost" type="button" onClick={() => void query.refetch()}>重试时间轴</button></p>
      ) : !query.data ? (
        <p className="detail-timeline-muted" role="status">正在载入时间轴…</p>
      ) : query.data.duration_ms > 0 ? (
        <PartTimeline timeline={query.data} asset={asset} />
      ) : <p className="detail-timeline-muted">片长未知，暂时无法显示时间轴。</p>}
    </section>
  );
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

function PartTimeline({ timeline, asset }: { timeline: MediaTimelineResponse; asset: MediaAsset }) {
  const duration = timeline.duration_ms;
  const format = (position: number) => timelineTime(position, duration);
  const [cursor, setCursor] = useState<number>();
  const [subtitleIndex, setSubtitleIndex] = useState<number>();
  const position = Math.min(duration, cursor ?? timeline.resume_ms ?? 0);
  const tracks = timeline.subtitles;
  const track = tracks.find(({ stream_index }) => stream_index === subtitleIndex) ?? tracks[0];
  const subtitleQuery = useQuery(track ? (['detail-timeline-subtitle', track.url] as const) : null, (signal) =>
    fetchTimelineCues(track!.url, track!.codec, signal), { staleTimeMs: 120_000 });
  const cues = useMemo(() => clipTimelineCues(subtitleQuery.data ?? [], timeline.source_offset_ms, duration), [subtitleQuery.data, timeline.source_offset_ms, duration]);
  const near = cues.find(({ startMs, endMs }) => startMs <= position && position < endMs);
  const frames = useTimelineFrames(timeline.trickplay_url);
  const chapters = timeline.markers;
  const currentChapter = findActiveChapter(chapters.filter(({ kind }) => kind === 'chapter'), position);
  const audio = (asset.streams ?? []).filter(({ kind }) => kind === 'audio');
  const rangePath = useMemo(() => cues.map(({ startMs, endMs }) => `M${ratio(startMs, duration)},6H${ratio(endMs, duration)}`).join(''), [cues, duration]);
  const multiPart = timeline.presentation_offset_ms > 0 || duration !== timeline.presentation_duration_ms;

  return (
    <div className="detail-timeline-body">
      <div className="detail-timeline-guide">
        <span>预览 {format(position)} / {format(duration)}</span>
        {multiPart && <span>全片 {timelineTime(timeline.presentation_offset_ms + position, timeline.presentation_duration_ms)}</span>}
        {timeline.resume_ms !== undefined && (
          <button type="button" className="detail-timeline-link" onClick={() => setCursor(timeline.resume_ms)}>
            上次看到 {format(timeline.resume_ms)}
          </button>
        )}
      </div>
      {frames?.archive && <Filmstrip archive={frames.archive} sourceOffset={timeline.source_offset_ms} duration={duration} cursor={position} onSelect={setCursor} />}
      {(!frames?.archive || !sampleTimelineFrames(frames.archive, timeline.source_offset_ms, duration).length) && (
        <p className="detail-timeline-muted">{timeline.trickplay_url && !frames ? '正在载入缩略图…' : '此片段没有可用的缩略图。'}</p>
      )}
      <div className="detail-timeline-scale" style={{ '--timeline-position': `${ratio(position, duration)}%` } as CSSProperties}>
        <div className="detail-timeline-track" aria-hidden="true">
          {chapters.map((mark, index) => <i key={index} style={{ left: `${ratio(mark.start_ms, duration)}%`, width: mark.end_ms > mark.start_ms ? `${ratio(mark.end_ms - mark.start_ms, duration)}%` : undefined }} />)}
          {timeline.resume_ms !== undefined && <i className="detail-timeline-resume" style={{ left: `${ratio(timeline.resume_ms, duration)}%` }} />}
        </div>
        <input type="range" min={0} max={duration} step="any" value={position}
          aria-label="浏览时间轴" aria-valuetext={`${format(position)}${currentChapter ? `，${labelMarker(currentChapter)}` : ''}`}
          onChange={(event) => setCursor(Number(event.currentTarget.value))} />
        <div className="detail-timeline-ticks" aria-hidden="true">
          {[0, 0.25, 0.5, 0.75, 1].map((point) => <span key={point}>{format(duration * point)}</span>)}
        </div>
      </div>
      {chapters.length > 0 && (
        <details>
          <summary>章节与标记（{chapters.length}）</summary>
          <table><thead><tr><th>标记</th><th>时间</th></tr></thead><tbody>
            {chapters.map((mark, index) => (
              <tr key={index}><td><button type="button" className="detail-timeline-link" onClick={() => setCursor(mark.start_ms)}>{labelMarker(mark)}</button></td>
                <td>{format(mark.start_ms)}{mark.end_ms > mark.start_ms ? ` – ${format(mark.end_ms)}` : ''}</td></tr>
            ))}
          </tbody></table>
        </details>
      )}
      {!!audio.length && <p className="detail-timeline-muted">{audio.length} 条音轨 · 此来源没有预生成的音频波形。</p>}
      {track ? (
        <div className="detail-timeline-subtitles">
          <label>字幕轨道 <select value={track.stream_index} onChange={(event) => setSubtitleIndex(Number(event.currentTarget.value))}>
            {tracks.map(({ stream_index, codec }) => {
              const stream = asset.streams?.find((stream) => stream.stream_index === stream_index);
              return <option key={stream_index} value={stream_index}>{stream?.title || stream?.language?.toUpperCase() || `轨道 ${stream_index}`} · {codec.toUpperCase()}</option>;
            })}
          </select></label>
          {subtitleQuery.error ? <p className="detail-timeline-muted">无法载入字幕区间。 <button type="button" className="detail-timeline-link" onClick={() => void subtitleQuery.refetch()}>重试字幕</button></p>
            : !subtitleQuery.data ? <p className="detail-timeline-muted">正在载入字幕区间…</p>
            : !cues.length ? <p className="detail-timeline-muted">此片段没有字幕区间。</p>
            : (
              <>
                <div className="detail-timeline-subtitle-track" style={{ '--timeline-position': `${ratio(position, duration)}%` } as CSSProperties} aria-hidden="true">
                  <svg viewBox="0 0 100 12" preserveAspectRatio="none"><path d={rangePath} vectorEffect="non-scaling-stroke" /></svg>
                </div>
                <p className="detail-timeline-cue">{near ? `${format(near.startMs)} – ${format(near.endMs)} · ${near.text}` : '当前位置没有字幕'}</p>
              </>
              )}
        </div>
      ) : asset.streams?.some(({ kind }) => kind === 'subtitle') && <p className="detail-timeline-muted">此片段没有可用的文本字幕区间。</p>}
    </div>
  );
}

function Filmstrip({ archive, sourceOffset, duration, cursor, onSelect }: {
  archive: BifArchive;
  sourceOffset: number;
  duration: number;
  cursor: number;
  onSelect: (ms: number) => void;
}) {
  const [cache, setCache] = useState<{ archive: BifArchive; thumbnails: BifThumbnailCache }>();
  const frames = useMemo(() => sampleTimelineFrames(archive, sourceOffset, duration), [archive, sourceOffset, duration]);
  useEffect(() => {
    const thumbnails = new BifThumbnailCache(archive, 24);
    setCache({ archive, thumbnails });
    return () => thumbnails.dispose();
  }, [archive]);
  const thumbnails = cache?.archive === archive ? cache.thumbnails : undefined;
  if (!frames.length || !thumbnails) return null;
  const active = findBifFrameAtMs(archive, sourceOffset + Math.min(cursor, duration - 1));
  const activeTimestamp = active && active.timestampMs >= sourceOffset ? active.timestampMs : frames[0]!.timestampMs;
  const localFormat = (timestamp: number) => timelineTime(timestamp - sourceOffset, duration);

  return (
    <>
      <div className="detail-timeline-preview">
        <img src={thumbnails.getUrlAtMs(activeTimestamp) ?? undefined} alt={`画面预览 ${localFormat(activeTimestamp)}`} />
      </div>
      <div className="detail-timeline-filmstrip" aria-label="缩略图预览">
        {frames.map(({ index, timestampMs }) => (
          <button type="button" key={index} aria-label={`预览 ${localFormat(timestampMs)}`} onClick={() => onSelect(timestampMs - sourceOffset)}>
            <img src={thumbnails.getUrlAtMs(timestampMs) ?? undefined} alt="" />
            <span>{localFormat(timestampMs)}</span>
          </button>
        ))}
      </div>
    </>
  );
}
