import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useQuery, useQueryCache } from '@goby/shared/queryCache';
import type { RealtimeStatus } from '@goby/shared/realtimeEvents';
import type {
  AdminClient,
  HealthResponse,
  MediaDiagnosticsCategory,
} from '../api/adminClient';
import { AdminIcon } from '../components/AdminIcons';
import { useToast } from '../components/ToastStack';
import {
  buildOverviewPendingItems,
  deriveRecentLibraryScans,
  enqueueAllLibraryScans,
  extractOverviewJobLibraryId,
  formatJobKindLabel,
  formatJobStateLabel,
  formatScanAllSummaryZh,
  normalizeOverviewJobState,
  pickPrimaryDiagnosticsCategory,
  type OverviewPendingItem,
} from '../lib/adminHelpers';
import { formatCountZh, formatRelativeTimeZh } from '../lib/format';
import type { AdminSection } from '../router';
import { formatAdminHash } from '../router';
import { OverviewMetricsPanel } from './overview/OverviewMetricsPanel';
import '../styles/overview.css';

export interface OverviewPageProps {
  client: AdminClient;
  realtimeStatus?: RealtimeStatus;
  onHealthUpdate: (health: HealthResponse) => void;
  onOpenSection?: (section: AdminSection) => void;
  onOpenDiagnostics?: (category?: MediaDiagnosticsCategory) => void;
}

function scanStatusBadgeClass(
  stateBucket: 'running' | 'queued' | 'done' | 'failed' | 'never',
): string {
  switch (stateBucket) {
    case 'done':
      return 'badge-ok';
    case 'running':
      return 'badge-acc';
    case 'queued':
      return 'badge-warn';
    case 'failed':
      return 'badge-err';
    default:
      return 'badge-neutral';
  }
}

export function OverviewPage({
  client,
  realtimeStatus = 'disconnected',
  onHealthUpdate,
  onOpenSection,
  onOpenDiagnostics,
}: OverviewPageProps) {
  const queryCache = useQueryCache();
  const { pushToast } = useToast();
  const metricsRefreshRef = useRef<(() => Promise<void>) | null>(null);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  const [scanAllProgress, setScanAllProgress] = useState<{
    current: number;
    total: number;
    libraryName: string;
  } | null>(null);
  const [scanNotice, setScanNotice] = useState<{
    tone: 'ok' | 'warn' | 'err';
    message: string;
  } | null>(null);
  const [scanningLibraryIds, setScanningLibraryIds] = useState<ReadonlySet<number>>(
    () => new Set(),
  );

  const fallbackPollMs = realtimeStatus === 'connected' ? undefined : 10_000;
  const healthPollMs = realtimeStatus === 'connected' ? 15_000 : 10_000;

  const healthQuery = useQuery('health', (signal) => client.getHealth(signal), {
    staleTimeMs: 10_000,
    pollIntervalMs: healthPollMs,
    onSuccess: onHealthUpdate,
  });
  const librariesQuery = useQuery('libraries', (signal) => client.listLibraries(signal), {
    staleTimeMs: 30_000,
    pollIntervalMs: fallbackPollMs,
  });
  const playbackQuery = useQuery(
    ['playback', 'active'] as const,
    (signal) => client.listActivePlayback(signal),
    { staleTimeMs: 10_000, pollIntervalMs: fallbackPollMs },
  );
  const diagQuery = useQuery(
    ['diagnostics', 'summary'] as const,
    (signal) => client.getMediaDiagnostics({ limit: 1 }, signal),
    { staleTimeMs: 15_000, pollIntervalMs: fallbackPollMs },
  );
  const jobsQuery = useQuery(
    ['jobs', 'summary'] as const,
    (signal) => client.listJobs({ limit: 50 }, signal),
    { staleTimeMs: 10_000, pollIntervalMs: fallbackPollMs },
  );

  const handleRefreshAll = useCallback(async () => {
    await Promise.all([
      healthQuery.refetch(),
      librariesQuery.refetch(),
      playbackQuery.refetch(),
      diagQuery.refetch(),
      jobsQuery.refetch(),
      metricsRefreshRef.current ? metricsRefreshRef.current() : Promise.resolve(undefined),
    ]);
  }, [
    healthQuery.refetch,
    librariesQuery.refetch,
    playbackQuery.refetch,
    diagQuery.refetch,
    jobsQuery.refetch,
  ]);

  const health = healthQuery.data ?? null;
  const libraries = librariesQuery.data?.libraries ?? [];
  const streams = playbackQuery.data?.streams ?? [];
  const recentJobs = jobsQuery.data?.jobs ?? [];
  const mediaDiagSummary = diagQuery.data?.summary ?? null;

  const initialLoading =
    healthQuery.isLoading && librariesQuery.isLoading && jobsQuery.isLoading;
  const manualRefreshing =
    healthQuery.isRefreshing ||
    librariesQuery.isRefreshing ||
    playbackQuery.isRefreshing ||
    diagQuery.isRefreshing ||
    jobsQuery.isRefreshing;
  const refreshBusy = initialLoading || manualRefreshing;

  const error =
    healthQuery.error?.message ??
    librariesQuery.error?.message ??
    playbackQuery.error?.message ??
    null;

  const latestUpdatedAt = Math.max(
    healthQuery.updatedAt,
    librariesQuery.updatedAt,
    playbackQuery.updatedAt,
    diagQuery.updatedAt,
    jobsQuery.updatedAt,
  );
  const refreshedAt =
    latestUpdatedAt > 0
      ? new Date(latestUpdatedAt).toLocaleTimeString('zh-CN', {
          hour: '2-digit',
          minute: '2-digit',
          second: '2-digit',
        })
      : null;

  const libraryNameById = useMemo(() => {
    const map = new Map<number, string>();
    for (const lib of libraries) {
      map.set(lib.id, lib.name);
    }
    return map;
  }, [libraries]);

  const totalLibraryItems = useMemo(
    () => libraries.reduce((sum, lib) => sum + (lib.item_count ?? 0), 0),
    [libraries],
  );

  const failedJobs = useMemo(
    () => recentJobs.filter((j) => normalizeOverviewJobState(j.state) === 'failed'),
    [recentJobs],
  );

  const activeJobs = useMemo(
    () =>
      recentJobs
        .filter((j) => {
          const bucket = normalizeOverviewJobState(j.state);
          return bucket === 'running' || bucket === 'queued';
        })
        .sort((a, b) => {
          const aRun = normalizeOverviewJobState(a.state) === 'running' ? 0 : 1;
          const bRun = normalizeOverviewJobState(b.state) === 'running' ? 0 : 1;
          if (aRun !== bRun) {
            return aRun - bRun;
          }
          return Date.parse(b.updated_at || b.created_at) - Date.parse(a.updated_at || a.created_at);
        }),
    [recentJobs],
  );

  const jobsRunning = activeJobs.filter(
    (j) => normalizeOverviewJobState(j.state) === 'running',
  ).length;
  const jobsQueued = activeJobs.length - jobsRunning;
  const jobsFailed = failedJobs.length;
  const jobsInFlight = activeJobs.length;

  const pendingItems = useMemo(
    () =>
      buildOverviewPendingItems({
        health,
        healthError: healthQuery.error?.message ?? null,
        diagnostics: mediaDiagSummary,
        failedJobs,
      }),
    [health, healthQuery.error, mediaDiagSummary, failedJobs],
  );

  const criticalPendingCount = useMemo(
    () => pendingItems.filter((item) => item.severity === 'err').length,
    [pendingItems],
  );

  const recentScans = useMemo(
    () => deriveRecentLibraryScans(libraries, recentJobs, 6),
    [libraries, recentJobs],
  );

  const mediaCriticalCount = mediaDiagSummary
    ? mediaDiagSummary.missing_assets + mediaDiagSummary.probe_failed_assets
    : 0;
  const mediaTotalIssues = mediaDiagSummary
    ? mediaDiagSummary.missing_assets +
      mediaDiagSummary.probe_failed_assets +
      mediaDiagSummary.unmatched_items +
      mediaDiagSummary.missing_artwork_items +
      mediaDiagSummary.probe_pending_assets +
      mediaDiagSummary.duplicate_groups
    : 0;

  const playingStreams = useMemo(() => streams.filter((s) => !s.paused).length, [streams]);
  const pausedStreams = streams.length - playingStreams;

  function handleJumpToDiagnostics(category?: MediaDiagnosticsCategory) {
    if (onOpenDiagnostics) {
      onOpenDiagnostics(category);
    } else if (typeof window !== 'undefined') {
      window.location.hash = formatAdminHash('diagnostics', { category });
    }
  }

  function handleJumpToSection(section: AdminSection) {
    if (onOpenSection) {
      onOpenSection(section);
    } else if (typeof window !== 'undefined') {
      window.location.hash = formatAdminHash(section);
    }
  }

  function handlePendingAction(item: OverviewPendingItem) {
    if (item.target.kind === 'diagnostics') {
      handleJumpToDiagnostics(item.target.category);
    } else if (item.target.kind === 'section') {
      handleJumpToSection(item.target.section);
    } else {
      void handleRefreshAll();
    }
  }

  async function handleScanAllLibraries() {
    if (scanAllProgress !== null) {
      return;
    }
    if (libraries.length === 0) {
      pushToast('warn', '暂无可扫描的媒体库，请先前往媒体库添加目录。');
      return;
    }

    setScanAllProgress({
      current: 0,
      total: libraries.length,
      libraryName: libraries[0]?.name ?? '',
    });

    const { enqueued, deduplicated, failed } = await enqueueAllLibraryScans(client, libraries, {
      force: false,
      onLibraryFinish: (library, current, total) => {
        if (mountedRef.current) {
          setScanAllProgress({ current, total, libraryName: library.name });
        }
      },
    });

    queryCache.invalidateMany(['jobs', 'libraries']);
    if (!mountedRef.current) {
      return;
    }

    setScanAllProgress(null);
    const summary = formatScanAllSummaryZh(enqueued, deduplicated, failed);
    setScanNotice(summary);
    pushToast(summary.tone, summary.message);
    void jobsQuery.refetch();
  }

  async function handleScanSingleLibrary(libraryId: number, libraryName: string) {
    if (scanningLibraryIds.has(libraryId) || scanAllProgress !== null) {
      return;
    }
    setScanningLibraryIds((prev) => {
      const next = new Set(prev);
      next.add(libraryId);
      return next;
    });
    try {
      const res = await client.enqueueLibraryScan(libraryId, { force: false });
      pushToast(
        'ok',
        res.enqueued
          ? `已请求扫描媒体库“${libraryName}”。`
          : `媒体库“${libraryName}”已在扫描队列中。`,
      );
      queryCache.invalidateMany(['jobs', 'libraries']);
      void jobsQuery.refetch();
    } catch (err: unknown) {
      pushToast(
        'err',
        err instanceof Error ? `扫描“${libraryName}”失败：${err.message}` : `扫描“${libraryName}”失败。`,
      );
    } finally {
      setScanningLibraryIds((prev) => {
        const next = new Set(prev);
        next.delete(libraryId);
        return next;
      });
    }
  }

  const serverDotClass = healthQuery.error
    ? 'is-err'
    : !health
      ? 'is-idle'
      : health.status === 'ok'
        ? 'is-ok'
        : 'is-err';
  const serverStatusText = healthQuery.error
    ? '连接异常'
    : !health
      ? '检查中…'
      : health.status === 'ok'
        ? '运行正常'
        : '状态降级';
  const serverSummaryText = healthQuery.error
    ? '点击重试健康检查'
    : health?.node_id
      ? `节点 ${health.node_id} · ${realtimeStatus === 'connected' ? '实时同步' : '轮询同步'}`
      : '正在等待节点响应';

  const libraryDotClass = librariesQuery.error
    ? 'is-err'
    : libraries.length > 0
      ? 'is-ok'
      : 'is-idle';
  const jobsDotClass =
    jobsFailed > 0 ? 'is-err' : jobsInFlight > 0 ? 'is-acc' : 'is-ok';
  const mediaHealthDotClass = diagQuery.error
    ? 'is-err'
    : mediaDiagSummary === null
      ? 'is-idle'
      : mediaCriticalCount > 0
        ? 'is-err'
        : mediaTotalIssues > 0
          ? 'is-warn'
          : 'is-ok';
  const playbackDotClass = playbackQuery.error ? 'is-err' : 'is-ok';

  return (
    <section className="page overview-page">
      <header className="page-header overview-header">
        <div className="overview-header-copy">
          <h1 className="page-title">概览</h1>
          <p className="page-subtitle overview-subtitle">
            <span>查看服务器运行状态、待处理事项与后台扫描进度。</span>
            {health?.node_id && (
              <span className="overview-node-pill mono">{health.node_id}</span>
            )}
          </p>
        </div>
        <div className="page-actions">
          <button
            type="button"
            className="btn btn-ghost"
            onClick={() => void handleRefreshAll()}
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
          <button
            type="button"
            className="btn btn-primary"
            onClick={() => void handleScanAllLibraries()}
            disabled={scanAllProgress !== null || libraries.length === 0}
          >
            <AdminIcon name="scan" size={15} />
            <span>
              {scanAllProgress
                ? `正在提交 ${scanAllProgress.current}/${scanAllProgress.total}…`
                : '扫描所有媒体库'}
            </span>
          </button>
        </div>
      </header>

      {error && (
        <div className="alert alert-err" role="alert">
          {error}
        </div>
      )}

      {scanNotice && (
        <div
          className={`alert alert-${scanNotice.tone} overview-notice`}
          role={scanNotice.tone === 'err' ? 'alert' : 'status'}
        >
          <AdminIcon name={scanNotice.tone === 'ok' ? 'check' : 'alert'} size={16} />
          <span className="overview-notice-text">{scanNotice.message}</span>
          <button
            type="button"
            className="overview-inline-link"
            onClick={() => handleJumpToSection('libraries')}
          >
            <span>查看媒体库与任务</span>
            <AdminIcon name="chevronRight" size={14} />
          </button>
          <button
            type="button"
            className="overview-notice-close"
            aria-label="关闭提示"
            onClick={() => setScanNotice(null)}
          >
            <AdminIcon name="close" size={14} />
          </button>
        </div>
      )}

      <section className="panel overview-strip-panel" aria-label="服务状态">
        {initialLoading && !health ? (
          <div className="overview-status-strip" aria-busy="true" aria-label="正在加载服务状态">
            {[0, 1, 2, 3, 4].map((idx) => (
              <div key={idx} className="overview-status-slot overview-status-slot--skeleton">
                <div className="skeleton-bar skeleton-bar--sm" />
                <div className="skeleton-bar skeleton-bar--md" />
                <div className="skeleton-bar skeleton-bar--sm" />
              </div>
            ))}
          </div>
        ) : (
          <div className="overview-status-strip">
            <button
              type="button"
              className="overview-status-slot"
              onClick={() => void handleRefreshAll()}
            >
              <span className={`status-dot overview-slot-dot ${serverDotClass}`} />
              <span className="overview-slot-body">
                <span className="overview-slot-label">服务器状态</span>
                <strong className="overview-slot-value">{serverStatusText}</strong>
                <span className="overview-slot-note">{serverSummaryText}</span>
              </span>
            </button>

            <button
              type="button"
              className="overview-status-slot"
              onClick={() => handleJumpToSection('libraries')}
            >
              <span className={`status-dot overview-slot-dot ${libraryDotClass}`} />
              <span className="overview-slot-body">
                <span className="overview-slot-label">媒体库</span>
                <strong className="overview-slot-value">
                  {libraries.length} 个媒体库 · {formatCountZh(totalLibraryItems)} 部内容
                </strong>
                <span className="overview-slot-note">
                  {libraries.length > 0 ? '管理目录配置与内容扫描' : '尚未添加媒体库'}
                </span>
              </span>
            </button>

            <button
              type="button"
              className="overview-status-slot"
              onClick={() => handleJumpToSection('libraries')}
            >
              <span className={`status-dot overview-slot-dot ${jobsDotClass}`} />
              <span className="overview-slot-body">
                <span className="overview-slot-label">后台任务</span>
                <strong className="overview-slot-value">
                  {jobsInFlight > 0 ? `${jobsInFlight} 个进行中` : '空闲'}
                </strong>
                <span className="overview-slot-note">
                  {jobsInFlight > 0 || jobsFailed > 0
                    ? `${jobsRunning} 运行 · ${jobsQueued} 排队${jobsFailed > 0 ? ` · ${jobsFailed} 失败` : ''}`
                    : '暂无排队或异常任务'}
                </span>
              </span>
            </button>

            <button
              type="button"
              className="overview-status-slot"
              onClick={() =>
                handleJumpToDiagnostics(
                  mediaDiagSummary
                    ? pickPrimaryDiagnosticsCategory(mediaDiagSummary)
                    : undefined,
                )
              }
            >
              <span className={`status-dot overview-slot-dot ${mediaHealthDotClass}`} />
              <span className="overview-slot-body">
                <span className="overview-slot-label">媒体健康</span>
                <strong className="overview-slot-value">
                  {diagQuery.error
                    ? '检查失败'
                    : mediaDiagSummary === null
                      ? '检查中…'
                      : mediaTotalIssues > 0
                        ? `${formatCountZh(mediaTotalIssues)} 项待处理`
                        : '全部正常'}
                </strong>
                <span className="overview-slot-note">
                  {diagQuery.error
                    ? '点击进入媒体健康排查'
                    : mediaCriticalCount > 0
                      ? `含 ${mediaCriticalCount} 项缺失或探针失败`
                      : mediaTotalIssues > 0
                        ? '建议补全元数据或清理重复项'
                        : '文件、探测与元数据状态正常'}
                </span>
              </span>
            </button>

            <button
              type="button"
              className="overview-status-slot"
              onClick={() => handleJumpToSection('playback')}
            >
              <span className={`status-dot overview-slot-dot ${playbackDotClass}`} />
              <span className="overview-slot-body">
                <span className="overview-slot-label">播放服务</span>
                <strong className="overview-slot-value">
                  {playbackQuery.error
                    ? '检查失败'
                    : `运行正常 · ${streams.length} 路活跃`}
                </strong>
                <span className="overview-slot-note">
                  {streams.length > 0
                    ? `${playingStreams} 路播放中 · ${pausedStreams} 路已暂停`
                    : '当前暂无活跃播放会话'}
                </span>
              </span>
            </button>
          </div>
        )}
      </section>

      <div className="overview-columns">
        <section className="panel overview-list-panel" aria-label="待处理">
          <div className="overview-panel-head">
            <h2 className="panel-title">待处理</h2>
            <span className="overview-panel-count mono">
              {pendingItems.length > 0
                ? `${criticalPendingCount > 0 ? `${criticalPendingCount} 项严重 · ` : ''}${pendingItems.length} 项`
                : '0 项'}
            </span>
          </div>

          {pendingItems.length === 0 ? (
            <div className="overview-empty-ok" role="status">
              <span className="overview-empty-ok-icon" aria-hidden="true">
                <AdminIcon name="check" size={22} />
              </span>
              <div className="overview-empty-ok-copy">
                <strong>一切正常，暂无待处理事项</strong>
                <p>服务健康、媒体文件、探测结果、元数据与后台任务均无异常。</p>
              </div>
            </div>
          ) : (
            <div className="overview-pending-list">
              {pendingItems.map((item) => (
                <div key={item.id} className="overview-pending-row">
                  <span
                    className={`status-dot overview-pending-dot ${
                      item.severity === 'err' ? 'is-err' : 'is-warn'
                    }`}
                    aria-hidden="true"
                  />
                  <div className="overview-pending-main">
                    <div className="overview-pending-title-row">
                      <strong className="overview-pending-title">{item.title}</strong>
                      <span className="overview-chip">{item.categoryLabel}</span>
                    </div>
                    <p className="overview-pending-desc">{item.description}</p>
                  </div>
                  <div className="overview-pending-actions">
                    <span
                      className={`badge ${
                        item.severity === 'err' ? 'badge-err' : 'badge-warn'
                      }`}
                    >
                      {item.countLabel}
                    </span>
                    <button
                      type="button"
                      className="btn btn-ghost btn-sm"
                      onClick={() => handlePendingAction(item)}
                    >
                      <span>{item.actionLabel}</span>
                      <AdminIcon name="chevronRight" size={14} />
                    </button>
                  </div>
                </div>
              ))}
            </div>
          )}
        </section>

        <div className="overview-side-col">
          <section className="panel overview-list-panel" aria-label="最近扫描">
            <div className="overview-panel-head">
              <h2 className="panel-title">最近扫描</h2>
              <button
                type="button"
                className="overview-head-link"
                onClick={() => handleJumpToSection('libraries')}
              >
                <span>媒体库</span>
                <AdminIcon name="chevronRight" size={14} />
              </button>
            </div>

            {recentScans.length === 0 ? (
              <div className="overview-muted-line">
                <span>尚未添加媒体库</span>
                <button
                  type="button"
                  className="btn btn-ghost btn-sm"
                  onClick={() => handleJumpToSection('libraries')}
                >
                  去配置
                </button>
              </div>
            ) : (
              <div className="overview-scan-list">
                {recentScans.map((entry) => {
                  const isScanningThis = scanningLibraryIds.has(entry.library.id);
                  const whenLabel = entry.timestamp
                    ? formatRelativeTimeZh(entry.timestamp)
                    : '从未扫描';
                  return (
                    <div key={entry.library.id} className="overview-scan-row">
                      <span className="overview-lib-tile" aria-hidden="true">
                        <AdminIcon name="libraries" size={15} />
                      </span>
                      <div className="overview-scan-copy">
                        <div className="overview-scan-name-row">
                          <strong className="overview-scan-name">{entry.library.name}</strong>
                          <span className={`badge ${scanStatusBadgeClass(entry.stateBucket)}`}>
                            {entry.statusLabel}
                          </span>
                        </div>
                        <span className="overview-scan-meta">
                          {whenLabel} · {entry.detail}
                        </span>
                      </div>
                      <button
                        type="button"
                        className="btn btn-ghost btn-sm overview-scan-btn"
                        disabled={isScanningThis || scanAllProgress !== null}
                        onClick={() =>
                          void handleScanSingleLibrary(entry.library.id, entry.library.name)
                        }
                      >
                        {isScanningThis ? '提交中…' : '扫描'}
                      </button>
                    </div>
                  );
                })}
              </div>
            )}
            <p className="overview-panel-note">
              按各媒体库最近一次扫描任务展示状态；扫描失败时，已有条目保持不变。
            </p>
          </section>

          <section className="panel overview-list-panel" aria-label="正在进行">
            <div className="overview-panel-head">
              <h2 className="panel-title">正在进行</h2>
              <button
                type="button"
                className="overview-head-link"
                onClick={() => handleJumpToSection('libraries')}
              >
                <span>任务队列</span>
                <AdminIcon name="chevronRight" size={14} />
              </button>
            </div>

            {activeJobs.length === 0 ? (
              <p className="overview-muted-line">当前没有正在进行的后台任务</p>
            ) : (
              <div className="overview-running-list">
                {activeJobs.slice(0, 6).map((job) => {
                  const bucket = normalizeOverviewJobState(job.state);
                  const isRunning = bucket === 'running';
                  const libId = extractOverviewJobLibraryId(job);
                  const rawKey = job.resource_key?.trim() ?? '';
                  const formattedKey = rawKey
                    ? rawKey
                        .replace(/^library:(\d+)(?::.*)?$/i, '媒体库 #$1')
                        .replace(/^item:(\d+)(?::.*)?$/i, '条目 #$1')
                        .replace(/^asset:(\d+)(?::.*)?$/i, '文件 #$1')
                    : `任务 #${job.id}`;
                  const targetName =
                    (libId !== null ? libraryNameById.get(libId) : undefined) ??
                    formattedKey;

                  return (
                    <div key={job.id} className="overview-running-row">
                      <div className="overview-running-top">
                        <span
                          className={`status-dot ${isRunning ? 'is-acc' : 'is-warn'}`}
                          aria-hidden="true"
                        />
                        <div className="overview-running-copy">
                          <strong className="overview-running-title">
                            {formatJobKindLabel(job.kind)}
                          </strong>
                          <span className="overview-running-target">{targetName}</span>
                        </div>
                        <span
                          className={`badge ${isRunning ? 'badge-acc' : 'badge-warn'}`}
                        >
                          {formatJobStateLabel(job.state)}
                        </span>
                      </div>
                      <div
                        className={`overview-meter ${
                          isRunning ? 'is-running' : 'is-queued'
                        }`}
                        aria-hidden="true"
                      >
                        <i />
                      </div>
                    </div>
                  );
                })}
              </div>
            )}
          </section>
        </div>
      </div>

      <OverviewMetricsPanel
        client={client}
        health={health}
        realtimeStatus={realtimeStatus}
        refreshedAt={refreshedAt}
        refreshRef={metricsRefreshRef}
      />
    </section>
  );
}
