import { useId } from 'react';
import { useQuery } from '@goby/shared/queryCache';
import { api, type ViewingStatisticsResponse } from '../lib/api.ts';

const formatter = new Intl.NumberFormat('zh-CN');

function formatDuration(ms: number): string {
  if (ms === 0) return '0 小时';
  const minutes = Math.floor(ms / 60_000);
  if (minutes === 0) return '不足 1 分钟';
  const hours = Math.floor(minutes / 60);
  if (hours === 0) return `${minutes} 分钟`;
  const remainder = minutes % 60;
  return `${formatter.format(hours)} 小时${remainder > 0 ? ` ${remainder} 分钟` : ''}`;
}

function isViewingStatistics(stats: ViewingStatisticsResponse): boolean {
  return stats != null && [stats.watched_movies, stats.watched_episodes, stats.estimated_content_ms]
    .every((value) => Number.isSafeInteger(value) && value >= 0);
}

export function ViewingStatistics({ userId }: { userId: number }) {
  const { data: stats, error, isFetching, refetch } = useQuery(['viewing-statistics', userId], async (signal) => {
    const result = await api.v1('getViewingStatistics', { options: { signal } });
    if (!isViewingStatistics(result)) throw new Error('Invalid viewing statistics response');
    return result;
  }, { staleTimeMs: 0 });
  const note = useId();

  if (!stats && !error) return null;
  if (!error && stats && !stats.watched_movies && !stats.watched_episodes && !stats.estimated_content_ms) return null;

  return (
    <section className="settings-statistics" aria-label="观看统计">
      {error || !stats ? (
        <p className="settings-statistics__notice" role="status">
          暂时无法载入观看统计。
          <button type="button" className="btn btn--ghost" aria-label="重试观看统计" disabled={isFetching} onClick={() => void refetch()}>重试</button>
        </p>
      ) : (
        <>
          <dl aria-describedby={note}>
            <div><dt>看过的电影</dt><dd><strong>{formatter.format(stats.watched_movies)}</strong> 部</dd></div>
            <div><dt>看过的剧集</dt><dd><strong>{formatter.format(stats.watched_episodes)}</strong> 集</dd></div>
            <div><dt>已看内容时长（估算）</dt><dd><strong>{formatDuration(stats.estimated_content_ms)}</strong></dd></div>
          </dl>
          <p id={note}>按已看片长和未看完的进度估算，不是实际播放时间；重复观看和未知片长不计入。</p>
        </>
      )}
    </section>
  );
}
