import { useQuery } from '@goby/shared/queryCache';
import { api, type ViewingStatisticsResponse } from '../lib/api.ts';

const formatter = new Intl.NumberFormat('zh-CN');
const ESTIMATION_NOTE = '按已看片长和未看完的进度估算，不是实际播放时间；重复观看和未知片长不计入。';

function formatHours(ms: number): string {
  if (ms <= 0) return '0';
  const hours = ms / 3_600_000;
  if (hours < 1) {
    const roundedTenth = Math.round(hours * 10) / 10;
    if (roundedTenth >= 1) return '1';
    if (roundedTenth < 0.5) return '<1';
    return String(roundedTenth);
  }
  return formatter.format(Math.round(hours));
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

  if (!stats && !error) return null;
  if (!error && stats && !stats.watched_movies && !stats.watched_episodes && !stats.estimated_content_ms) {
    return null;
  }

  if (error || !stats) {
    return (
      <div
        className="settings-statistics settings-statistics--error"
        aria-label="观看统计"
        aria-description="暂时无法载入观看统计"
        role="status"
      >
        <div>
          <strong aria-hidden="true">—</strong>
          <span>部电影</span>
        </div>
        <div>
          <strong aria-hidden="true">—</strong>
          <span>集剧集</span>
        </div>
        <div>
          <strong aria-hidden="true">—</strong>
          <span>小时</span>
        </div>
        <button
          type="button"
          className="settings-statistics__retry"
          aria-label="重试观看统计"
          disabled={isFetching}
          onClick={() => void refetch()}
        >
          {isFetching ? '载入中…' : '重试'}
        </button>
      </div>
    );
  }

  return (
    <div
      className="settings-statistics"
      aria-label="观看统计"
      aria-description={ESTIMATION_NOTE}
      title={ESTIMATION_NOTE}
    >
      <div>
        <strong>{formatter.format(stats.watched_movies)}</strong>
        <span>部电影</span>
      </div>
      <div>
        <strong>{formatter.format(stats.watched_episodes)}</strong>
        <span>集剧集</span>
      </div>
      <div>
        <strong>{formatHours(stats.estimated_content_ms)}</strong>
        <span>小时</span>
      </div>
    </div>
  );
}
