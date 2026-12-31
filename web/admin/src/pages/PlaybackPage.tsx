import { useCallback, useMemo, useState } from 'react';
import { ConfirmDialog } from '@goby/shared/ConfirmDialog';
import { useQuery, useQueryCache } from '@goby/shared/queryCache';
import type { RealtimeStatus } from '@goby/shared/realtimeEvents';
import { formatBitrate, formatDurationMs } from '../lib/format';
import type {
  ActiveStream,
  AdminClient,
  PlaybackDecisionTrace,
} from '../api/adminClient';
import { AdminIcon } from '../components/AdminIcons';
import { useToast } from '../components/ToastStack';
import '../styles/playback.css';
import {
  buildTracePipelineLines,
  countStreamsByTier,
  filterActiveStreams,
  filterDecisionTraces,
  formatPlaybackStateLabel,
  formatPlaybackTierLabel,
  formatProtocolLabel,
  formatTraceSessionMeta,
  formatTranscodeReasonLabel,
  formatUserDisplay,
  PLAYBACK_TIER_FILTERS,
  type PlaybackTierFilter,
} from '../playbackFilters';
import { formatAdminHash } from '../router';

export interface PlaybackPageProps {
  client: AdminClient;
  realtimeStatus?: RealtimeStatus;
  onInspectItem?: (itemId: number) => void;
}

function streamId(stream: ActiveStream): number {
  if (stream.playback_id) {
    const parsed = Number(stream.playback_id);
    if (Number.isSafeInteger(parsed) && parsed > 0) {
      return parsed;
    }
  }
  return stream.session_id;
}

function tierBadgeClass(tier: string): string {
  switch (tier) {
    case 'direct_play':
      return 'badge-ok';
    case 'cmaf_remux':
      return 'badge-acc';
    case 'demuxed_hybrid':
      return 'badge-warn';
    case 'window_transcode':
    case 'transcode':
      return 'badge-err';
    default:
      return 'badge-neutral';
  }
}

function formatUnixSeconds(ts: number): string {
  if (!Number.isFinite(ts) || ts <= 0) {
    return '—';
  }
  const ms = ts > 1_000_000_000_000 ? ts : ts * 1000;
  return new Date(ms).toLocaleTimeString();
}

function formatTraceTime(iso: string): string {
  if (!iso) {
    return '—';
  }
  const parsed = Date.parse(iso);
  if (!Number.isFinite(parsed)) {
    return iso;
  }
  return new Date(parsed).toLocaleTimeString();
}

function formatPlanDuration(us: number): string {
  if (!Number.isFinite(us) || us < 0) {
    return '—';
  }
  if (us >= 1000) {
    return `${(us / 1000).toFixed(2)} ms`;
  }
  return `${us} µs`;
}

function formatTraceQualitySummary(trace: PlaybackDecisionTrace): string {
  const srcParts: string[] = [];
  if (trace.source_video_codec) {
    srcParts.push(trace.source_video_codec.toUpperCase());
  }
  if (trace.source_width && trace.source_height) {
    srcParts.push(`${trace.source_width}×${trace.source_height}`);
  }
  if (trace.source_hdr) {
    srcParts.push('HDR');
  }

  const dstParts: string[] = [];
  if (trace.target_video_codec) {
    dstParts.push(trace.target_video_codec.toUpperCase());
  }
  if (trace.target_width && trace.target_height) {
    dstParts.push(`${trace.target_width}×${trace.target_height}`);
  }
  if (trace.target_bitrate_bps && trace.target_bitrate_bps > 0) {
    dstParts.push(formatBitrate(trace.target_bitrate_bps));
  }
  if (trace.tone_map_sdr) {
    dstParts.push('SDR 色调映射');
  }

  const src = srcParts.join(' ');
  const dst = dstParts.join(' ');
  if (src && dst) {
    return `${src} → ${dst}`;
  }
  return src || dst || '—';
}

export function PlaybackPage({
  client,
  realtimeStatus = 'disconnected',
  onInspectItem,
}: PlaybackPageProps) {
  const queryCache = useQueryCache();
  const { pushToast } = useToast();
  const [autoRefresh, setAutoRefresh] = useState(true);
  const [pendingStopStream, setPendingStopStream] = useState<ActiveStream | null>(null);
  const [stoppingSessionId, setStoppingSessionId] = useState<number | null>(null);
  const [actionError, setActionError] = useState<string | null>(null);
  const [tierFilter, setTierFilter] = useState<PlaybackTierFilter>('all');
  const [searchQuery, setSearchQuery] = useState('');
  const [diagTierFilter, setDiagTierFilter] = useState<string | null>(null);
  const [diagReasonFilter, setDiagReasonFilter] = useState<string | null>(null);

  const pollIntervalMs = autoRefresh ? (realtimeStatus === 'connected' ? 15_000 : 5_000) : undefined;

  const usersQuery = useQuery(
    ['users', 'directory'] as const,
    (signal) => client.listUsers({ limit: 200 }, signal),
    { staleTimeMs: 60_000 },
  );
  const activeQuery = useQuery(
    ['playback', 'active'] as const,
    (signal) => client.listActivePlayback(signal),
    { staleTimeMs: 5_000, pollIntervalMs },
  );
  const diagQuery = useQuery(
    ['playback', 'diagnostics', 50] as const,
    (signal) => client.getPlaybackDiagnostics(50, signal),
    { staleTimeMs: 5_000, pollIntervalMs },
  );

  const userNames = useMemo(() => {
    const map = new Map<number, string>();
    for (const u of usersQuery.data?.users ?? []) {
      if (u.id > 0 && u.username) {
        map.set(u.id, u.username);
      }
    }
    return map as ReadonlyMap<number, string>;
  }, [usersQuery.data]);

  const streams = activeQuery.data?.streams ?? [];
  const diagnostics = diagQuery.data ?? null;
  const error = actionError ?? activeQuery.error?.message ?? null;
  const diagError = diagQuery.error?.message ?? null;
  const initialLoading = activeQuery.isLoading || diagQuery.isLoading;
  const manualRefreshing = activeQuery.isRefreshing || diagQuery.isRefreshing;
  const latestUpdatedAt = Math.max(activeQuery.updatedAt, diagQuery.updatedAt);
  const lastUpdated = latestUpdatedAt > 0 ? new Date(latestUpdatedAt).toLocaleTimeString() : null;

  const tierCounts = useMemo(() => countStreamsByTier(streams), [streams]);
  const filteredStreams = useMemo(
    () => filterActiveStreams(streams, tierFilter, searchQuery, userNames),
    [streams, tierFilter, searchQuery, userNames],
  );

  const handleRefresh = useCallback(async () => {
    setActionError(null);
    await Promise.all([activeQuery.refetch(), diagQuery.refetch()]);
  }, [activeQuery.refetch, diagQuery.refetch]);

  async function executeStopStream(stream: ActiveStream) {
    const targetId = streamId(stream);
    setStoppingSessionId(targetId);
    setActionError(null);
    try {
      await client.stopActiveStream(targetId);
      queryCache.setQueryData(['playback', 'active'] as const, (prev: typeof activeQuery.data) =>
        prev
          ? {
              ...prev,
              streams: prev.streams.filter((s) => streamId(s) !== targetId),
            }
          : prev,
      );
      pushToast('ok', `已停止会话 #${targetId}（条目 #${stream.item_id}）的播放流。`);
      setPendingStopStream(null);
      queryCache.invalidate('playback');
    } catch (err: unknown) {
      const msg = err instanceof Error ? err.message : '停止活跃播放流失败。';
      setActionError(msg);
      pushToast('err', msg);
      setPendingStopStream(null);
    } finally {
      setStoppingSessionId(null);
    }
  }

  function renderItemLink(itemId: number) {
    if (!Number.isSafeInteger(itemId) || itemId <= 0) {
      return <span className="mono">{itemId}</span>;
    }
    return (
      <a
        href={formatAdminHash('metadata', itemId)}
        className="item-link mono"
        title={`查看条目 #${itemId} 元数据`}
        onClick={(e) => {
          if (onInspectItem) {
            e.preventDefault();
            onInspectItem(itemId);
          }
        }}
      >
        #{itemId}
      </a>
    );
  }

  const tierEntries = Object.entries(diagnostics?.summary?.by_tier ?? {}).sort(
    ([, a], [, b]) => b - a,
  );
  const reasonEntries = Object.entries(diagnostics?.summary?.by_reason ?? {}).sort(
    ([, a], [, b]) => b - a,
  );
  const recentDecisions = diagnostics?.recent ?? [];
  const filteredDecisions = useMemo(
    () => filterDecisionTraces(recentDecisions, diagTierFilter, diagReasonFilter),
    [recentDecisions, diagTierFilter, diagReasonFilter],
  );
  const hasDiagFilter = diagTierFilter !== null || diagReasonFilter !== null;
  const refreshBusy = initialLoading || manualRefreshing;

  return (
    <section className="page">
      <header className="page-header playback-page-header">
        <div className="playback-header-copy">
          <h1 className="page-title">播放诊断</h1>
          <p className="page-subtitle">
            实时查看活跃播放会话、按需终止异常流，并排查传输模式分布与转码回退决策。
          </p>
        </div>
        <div className="page-actions playback-header-actions">
          <label className="checkbox-row" htmlFor="playback-auto-refresh">
            <input
              id="playback-auto-refresh"
              type="checkbox"
              checked={autoRefresh}
              onChange={(e) => setAutoRefresh(e.target.checked)}
            />
            <span>自动刷新 ({realtimeStatus === 'connected' ? '15秒' : '5秒'})</span>
          </label>
          <button
            type="button"
            className="btn btn-primary"
            onClick={() => void handleRefresh()}
            disabled={refreshBusy}
            aria-busy={refreshBusy}
          >
            <AdminIcon
              name="refresh"
              size={15}
              className={refreshBusy ? 'icon-spin' : undefined}
            />
            <span>刷新</span>
          </button>
        </div>
      </header>

      {error && (
        <div className="alert alert-err" role="alert">
          {error}
        </div>
      )}

      <div className="panel">
        <div className="panel-header">
          <div>
            <h2 className="panel-title">
              活跃播放会话 ({filteredStreams.length}
              {filteredStreams.length !== streams.length ? ` / ${streams.length}` : ''})
            </h2>
            <p className="panel-subtitle">
              {lastUpdated ? `最近更新于 ${lastUpdated}` : '正在等待首次同步'}
            </p>
          </div>
          {streams.length > 0 && (
            <div className="playback-filter-controls">
              <input
                type="search"
                className="input playback-search-input"
                placeholder="筛选会话、用户、条目或传输模式…"
                aria-label="筛选活跃播放会话"
                value={searchQuery}
                onChange={(e) => setSearchQuery(e.target.value)}
              />
            </div>
          )}
        </div>

        {streams.length > 0 && (
          <div className="playback-tier-pills" role="group" aria-label="按传输模式筛选活跃会话">
            {PLAYBACK_TIER_FILTERS.map((opt) => (
              <button
                key={opt.id}
                type="button"
                className={`btn btn-sm ${tierFilter === opt.id ? 'btn-primary' : 'btn-ghost'}`}
                onClick={() => setTierFilter(opt.id)}
              >
                {opt.label} ({tierCounts[opt.id]})
              </button>
            ))}
          </div>
        )}

        {initialLoading && streams.length === 0 ? (
          <div className="table-wrap" aria-busy="true" aria-label="正在加载活跃播放会话">
            <table className="data-table">
              <thead>
                <tr>
                  <th>播放 / 登录</th>
                  <th>用户</th>
                  <th>条目 / 资源</th>
                  <th>传输模式</th>
                  <th>状态</th>
                  <th>播放进度</th>
                  <th>更新时间</th>
                  <th>操作</th>
                </tr>
              </thead>
              <tbody>
                {[0, 1, 2].map((row) => (
                  <tr key={row} className="skeleton-row">
                    {Array.from({ length: 8 }).map((_, col) => (
                      <td key={col}>
                        <span className="skeleton-bar" />
                      </td>
                    ))}
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        ) : streams.length === 0 ? (
          <div className="empty-state">当前没有正在播放的会话。</div>
        ) : filteredStreams.length === 0 ? (
          <div className="empty-state">没有符合当前筛选条件的活跃会话。</div>
        ) : (
          <div className="table-wrap">
            <table className="data-table table--cards-mobile playback-table">
              <thead>
                <tr>
                  <th>播放 / 登录</th>
                  <th>用户</th>
                  <th>条目 / 资源</th>
                  <th>传输模式</th>
                  <th>状态</th>
                  <th>播放进度</th>
                  <th>更新时间</th>
                  <th>操作</th>
                </tr>
              </thead>
              <tbody>
                {filteredStreams.map((stream) => {
                  const stopping = stoppingSessionId === streamId(stream);
                  return (
                    <tr key={streamId(stream)}>
                      <td className="mono" data-label="播放 / 登录">
                        <div className="playback-cell-stack">
                          <span>#{streamId(stream)}</span>
                          {stream.playback_id && (
                            <span className="muted-mono">
                              登录 #{stream.session_id}
                              {stream.plan_revision !== undefined ? ` · 方案 v${stream.plan_revision}` : ''}
                            </span>
                          )}
                        </div>
                      </td>
                      <td className="mono" data-label="用户">
                        {formatUserDisplay(stream.user_id, userNames)}
                      </td>
                      <td data-label="条目 / 资源">
                        <span className="playback-inline-group">
                          {renderItemLink(stream.item_id)}{' '}
                          <span className="muted-mono">#{stream.asset_id}</span>
                        </span>
                      </td>
                      <td data-label="传输模式">
                        <span className={`badge ${tierBadgeClass(stream.tier)}`} title={stream.tier}>
                          {formatPlaybackTierLabel(stream.tier)}
                        </span>
                      </td>
                      <td data-label="状态">
                        <span className={`badge ${stream.paused ? 'badge-warn' : 'badge-ok'}`}>
                          {formatPlaybackStateLabel(stream.state, stream.paused)}
                        </span>
                      </td>
                      <td
                        className="mono"
                        data-label="播放进度"
                        title={`${stream.position_ms.toLocaleString()} ms`}
                      >
                        {formatDurationMs(stream.position_ms)}
                      </td>
                      <td className="mono" data-label="更新时间">
                        {formatUnixSeconds(stream.updated_at)}
                      </td>
                      <td data-label="操作">
                        <button
                          type="button"
                          className="btn btn-danger btn-sm"
                          disabled={stopping}
                          onClick={() => setPendingStopStream(stream)}
                        >
                          <AdminIcon name="stop" size={14} />
                          <span>{stopping ? '停止中…' : '停止播放'}</span>
                        </button>
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
      </div>

      <div className="panel">
        <div className="panel-header">
          <div>
            <h2 className="panel-title">播放决策与转码分析</h2>
            <p className="panel-subtitle">
              汇总各传输模式占比、转码回退原因及近期播放决策记录；点击下方标签可快速筛选。
            </p>
          </div>
        </div>

        {diagError && (
          <div className="alert alert-warn" role="alert">
            无法刷新播放诊断数据：{diagError}
          </div>
        )}

        <div className="kpi-grid">
          <div className="kpi-card">
            <div className="kpi-label">累计决策次数</div>
            <div className="kpi-value">{diagnostics?.summary?.total_plans ?? 0}</div>
            <div className="kpi-detail">自本次服务启动以来统计</div>
          </div>

          <div className="kpi-card">
            <div className="kpi-label">传输模式分布</div>
            <div className="tag-row diag-chip-list" role="group" aria-label="按传输模式筛选近期决策">
              {tierEntries.length === 0 ? (
                <span className="muted-mono">暂无决策记录</span>
              ) : (
                tierEntries.map(([tier, count]) => {
                  const active = diagTierFilter === tier;
                  return (
                    <button
                      key={tier}
                      type="button"
                      className={`badge ${tierBadgeClass(tier)} badge-interactive chip-filter${active ? ' is-active' : ''}`}
                      aria-pressed={active}
                      title={tier}
                      onClick={() => setDiagTierFilter((prev) => (prev === tier ? null : tier))}
                    >
                      {formatPlaybackTierLabel(tier)} · {count}
                    </button>
                  );
                })
              )}
            </div>
          </div>

          <div className="kpi-card">
            <div className="kpi-label">转码 / 回退原因</div>
            <div className="tag-row diag-chip-list" role="group" aria-label="按原因筛选近期决策">
              {reasonEntries.length === 0 ? (
                <span className="muted-mono">暂无转码回退记录</span>
              ) : (
                reasonEntries.map(([reason, count]) => {
                  const active = diagReasonFilter === reason;
                  return (
                    <button
                      key={reason}
                      type="button"
                      className={`badge badge-warn badge-interactive chip-filter${active ? ' is-active' : ''}`}
                      aria-pressed={active}
                      title={reason}
                      onClick={() =>
                        setDiagReasonFilter((prev) => (prev === reason ? null : reason))
                      }
                    >
                      {formatTranscodeReasonLabel(reason)} · {count}
                    </button>
                  );
                })
              )}
            </div>
          </div>
        </div>

        {hasDiagFilter && (
          <div className="action-row" role="status">
            <span className="muted-mono">
              显示 {filteredDecisions.length} / {recentDecisions.length} 条决策记录
              {diagTierFilter ? ` · 传输模式：${formatPlaybackTierLabel(diagTierFilter)}` : ''}
              {diagReasonFilter ? ` · 原因：${formatTranscodeReasonLabel(diagReasonFilter)}` : ''}
            </span>
            <button
              type="button"
              className="btn btn-ghost btn-sm"
              onClick={() => {
                setDiagTierFilter(null);
                setDiagReasonFilter(null);
              }}
            >
              清除筛选
            </button>
          </div>
        )}

        {initialLoading && !diagnostics ? (
          <div className="table-wrap" aria-busy="true" aria-label="正在加载近期播放决策记录">
            <table className="data-table">
              <thead>
                <tr>
                  <th>时间</th>
                  <th>条目 / 资源</th>
                  <th>用户 / 会话</th>
                  <th>传输模式</th>
                  <th>画质</th>
                  <th>视频 / 音频</th>
                  <th>原因</th>
                  <th>决策耗时</th>
                </tr>
              </thead>
              <tbody>
                {[0, 1, 2].map((row) => (
                  <tr key={row} className="skeleton-row">
                    {Array.from({ length: 8 }).map((_, col) => (
                      <td key={col}>
                        <span className="skeleton-bar" />
                      </td>
                    ))}
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        ) : recentDecisions.length === 0 ? (
          <div className="empty-state">暂无近期播放决策记录。</div>
        ) : filteredDecisions.length === 0 ? (
          <div className="empty-state">没有符合当前筛选条件的决策记录。</div>
        ) : (
          <div className="table-wrap">
            <table className="data-table table--cards-mobile playback-table">
              <thead>
                <tr>
                  <th>时间</th>
                  <th>条目 / 资源</th>
                  <th>用户 / 会话</th>
                  <th>传输模式</th>
                  <th>画质</th>
                  <th>视频 / 音频</th>
                  <th>原因</th>
                  <th>决策耗时</th>
                </tr>
              </thead>
              <tbody>
                {filteredDecisions.map((trace, idx) => {
                  const sessionMeta = formatTraceSessionMeta(trace);
                  const pipelineLines = buildTracePipelineLines(trace);
                  return (
                    <tr key={`${trace.timestamp}-${trace.session_id}-${trace.item_id}-${idx}`}>
                      <td className="mono" data-label="时间">
                        <div className="playback-cell-stack">
                          <span>{formatTraceTime(trace.timestamp)}</span>
                          <span className="badge badge-neutral playback-proto-badge">
                            {formatProtocolLabel(trace.protocol)}
                          </span>
                        </div>
                      </td>
                      <td className="mono" data-label="条目 / 资源">
                        <div className="playback-cell-stack">
                          <span>
                            {renderItemLink(trace.item_id)} / #{trace.asset_id}
                          </span>
                          {trace.shadow_tier && (
                            <span className="muted-mono">
                              候选 #{trace.shadow_asset_id ?? trace.asset_id} ·{' '}
                              {formatPlaybackTierLabel(trace.shadow_tier)}
                            </span>
                          )}
                        </div>
                      </td>
                      <td className="mono" data-label="用户 / 会话">
                        <div className="playback-cell-stack">
                          <span>
                            {formatUserDisplay(trace.user_id, userNames)} · #{trace.session_id}
                          </span>
                          {sessionMeta && <span className="muted-mono">{sessionMeta}</span>}
                        </div>
                      </td>
                      <td data-label="传输模式">
                        <span className={`badge ${tierBadgeClass(trace.tier)}`} title={trace.tier}>
                          {formatPlaybackTierLabel(trace.tier)}
                        </span>
                      </td>
                      <td className="mono" data-label="画质">
                        <div className="playback-cell-stack">{formatTraceQualitySummary(trace)}</div>
                      </td>
                      <td className="mono" data-label="视频 / 音频">
                        {pipelineLines.length > 0 ? (
                          <div className="playback-cell-stack">
                            {pipelineLines.map((line, lineIdx) => (
                              <span
                                key={lineIdx}
                                className={lineIdx === 0 ? undefined : 'muted-mono'}
                              >
                                {line}
                              </span>
                            ))}
                          </div>
                        ) : (
                          <span className="muted-mono">—</span>
                        )}
                      </td>
                      <td data-label="原因">
                        {trace.transcode_reason ? (
                          <span className="badge badge-warn" title={trace.transcode_reason}>
                            {formatTranscodeReasonLabel(trace.transcode_reason)}
                          </span>
                        ) : (
                          <span className="muted-mono">—</span>
                        )}
                      </td>
                      <td className="mono" data-label="决策耗时">
                        {formatPlanDuration(trace.plan_duration_us)}
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
      </div>

      <ConfirmDialog
        open={pendingStopStream !== null}
        title={`确认停止活跃播放流（会话 #${pendingStopStream ? streamId(pendingStopStream) : ''}）？`}
        description={
          pendingStopStream && (
            <>
              此操作将取消该会话关联的转码任务并中断当前播放：会话{' '}
              <code>#{streamId(pendingStopStream)}</code>（用户{' '}
              <code>{formatUserDisplay(pendingStopStream.user_id, userNames)}</code>，条目{' '}
              <code>#{pendingStopStream.item_id}</code>）。
            </>
          )
        }
        confirmLabel="停止播放"
        cancelLabel="取消"
        variant="danger"
        busy={stoppingSessionId !== null}
        onConfirm={() => {
          if (pendingStopStream) {
            void executeStopStream(pendingStopStream);
          }
        }}
        onCancel={() => setPendingStopStream(null)}
      />
    </section>
  );
}
