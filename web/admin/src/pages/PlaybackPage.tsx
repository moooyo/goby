import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { AdminApiError } from '../api/adminClient';
import { formatBitrate, formatDurationMs } from '../lib/format';
import type {
  ActiveStream,
  AdminClient,
  PlaybackDecisionTrace,
  PlaybackDiagnosticsResponse,
} from '../api/adminClient';
import { ConfirmDialog } from '../components/ConfirmDialog';
import { useToast } from '../components/ToastStack';
import type { AdminRealtimeStatus } from '../lib/events';
import {
  countStreamsByTier,
  filterActiveStreams,
  filterDecisionTraces,
  formatUserDisplay,
  PLAYBACK_TIER_FILTERS,
  type PlaybackTierFilter,
} from '../playbackFilters';
import { formatAdminHash } from '../router';

export interface PlaybackPageProps {
  client: AdminClient;
  realtimeTick?: number;
  realtimeStatus?: AdminRealtimeStatus;
  onInspectItem?: (itemId: number) => void;
  onUnauthorized: () => void;
}

function streamId(stream: ActiveStream): number {
  return stream.playback_id ? Number(stream.playback_id) : stream.session_id;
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

function formatTraceMediaSummary(trace: PlaybackDecisionTrace): string {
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
    dstParts.push('SDR tonemap');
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
  realtimeTick = 0,
  realtimeStatus = 'disconnected',
  onInspectItem,
  onUnauthorized,
}: PlaybackPageProps) {
  const { pushToast } = useToast();
  const [streams, setStreams] = useState<ActiveStream[]>([]);
  const [diagnostics, setDiagnostics] = useState<PlaybackDiagnosticsResponse | null>(null);
  const [diagError, setDiagError] = useState<string | null>(null);
  const [userNames, setUserNames] = useState<ReadonlyMap<number, string>>(() => new Map());
  const [autoRefresh, setAutoRefresh] = useState(true);
  const [initialLoading, setInitialLoading] = useState(true);
  const [manualRefreshing, setManualRefreshing] = useState(false);
  const [pendingStopStream, setPendingStopStream] = useState<ActiveStream | null>(null);
  const [stoppingSessionId, setStoppingSessionId] = useState<number | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [lastUpdated, setLastUpdated] = useState<string | null>(null);
  const [tierFilter, setTierFilter] = useState<PlaybackTierFilter>('all');
  const [searchQuery, setSearchQuery] = useState('');
  const [diagTierFilter, setDiagTierFilter] = useState<string | null>(null);
  const [diagReasonFilter, setDiagReasonFilter] = useState<string | null>(null);
  const hasLoadedRef = useRef(false);

  const tierCounts = useMemo(() => countStreamsByTier(streams), [streams]);
  const filteredStreams = useMemo(
    () => filterActiveStreams(streams, tierFilter, searchQuery, userNames),
    [streams, tierFilter, searchQuery, userNames],
  );

  // Best-effort non-blocking user directory lookup for human-readable user display.
  useEffect(() => {
    let active = true;
    void client
      .listUsers({ limit: 200 })
      .then((res) => {
        if (!active) {
          return;
        }
        const next = new Map<number, string>();
        for (const u of res.users ?? []) {
          if (u.id > 0 && u.username) {
            next.set(u.id, u.username);
          }
        }
        setUserNames(next);
      })
      .catch((err: unknown) => {
        if (!active) {
          return;
        }
        if (err instanceof AdminApiError && err.status === 401) {
          onUnauthorized();
        }
      });
    return () => {
      active = false;
    };
  }, [client, onUnauthorized]);

  const loadPlaybackData = useCallback(
    async (opts: { silent?: boolean } = {}) => {
      const silent = opts.silent ?? false;
      if (!silent) {
        if (hasLoadedRef.current) {
          setManualRefreshing(true);
        } else {
          setInitialLoading(true);
        }
        setError(null);
      }
      try {
        const [activeSettled, diagSettled] = await Promise.allSettled([
          client.listActivePlayback(),
          client.getPlaybackDiagnostics(50),
        ]);

        if ([activeSettled, diagSettled].some((result) =>
          result.status === 'rejected' && result.reason instanceof AdminApiError && result.reason.status === 401,
        )) {
          onUnauthorized();
          return;
        }

        if (activeSettled.status === 'fulfilled') {
          hasLoadedRef.current = true;
          setStreams(activeSettled.value.streams);
          setError(null);
        } else {
          setError(
            activeSettled.reason instanceof Error
              ? activeSettled.reason.message
              : 'Failed to load active playback streams.',
          );
        }

        if (diagSettled.status === 'fulfilled') {
          setDiagnostics(diagSettled.value);
          setDiagError(null);
        } else {
          setDiagError(
            diagSettled.reason instanceof Error
              ? diagSettled.reason.message
              : 'Failed to load playback diagnostics.',
          );
        }

        if (activeSettled.status === 'fulfilled' || diagSettled.status === 'fulfilled') {
          setLastUpdated(new Date().toLocaleTimeString());
        }
      } finally {
        setInitialLoading(false);
        setManualRefreshing(false);
      }
    },
    [client, onUnauthorized],
  );

  useEffect(() => {
    void loadPlaybackData({ silent: false });
  }, [loadPlaybackData]);

  useEffect(() => {
    if (realtimeTick > 0) {
      void loadPlaybackData({ silent: true });
    }
  }, [realtimeTick, loadPlaybackData]);

  const pollIntervalMs = realtimeStatus === 'connected' ? 15_000 : 5_000;

  useEffect(() => {
    if (!autoRefresh) {
      return undefined;
    }
    const timer = window.setInterval(() => {
      if (!document.hidden) {
        void loadPlaybackData({ silent: true });
      }
    }, pollIntervalMs);
    return () => window.clearInterval(timer);
  }, [autoRefresh, pollIntervalMs, loadPlaybackData]);

  async function executeStopStream(stream: ActiveStream) {
    setStoppingSessionId(streamId(stream));
    setError(null);
    try {
      await client.stopActiveStream(streamId(stream));
      setStreams((prev) => prev.filter((s) => streamId(s) !== streamId(stream)));
      const msg = `Stopped active stream for session #${streamId(stream)} (item #${stream.item_id}).`;
      pushToast('ok', msg);
      setPendingStopStream(null);
      void loadPlaybackData({ silent: true });
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to stop active stream.';
      setError(msg);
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
        title={`Inspect metadata for item #${itemId}`}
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

  const tierEntries = Object.entries(diagnostics?.summary.by_tier ?? {}).sort(
    ([, a], [, b]) => b - a,
  );
  const reasonEntries = Object.entries(diagnostics?.summary.by_reason ?? {}).sort(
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
      <header className="page-header">
        <div>
          <h1 className="page-title">Active Playback &amp; Diagnostics</h1>
          <p className="page-subtitle">
            Observe active live streams from <code>GET /admin/v1/playback/active</code>, stop active sessions, and inspect planning decisions from <code>GET /admin/v1/playback/diagnostics</code>.
          </p>
        </div>
        <div className="page-actions">
          <label className="checkbox-row" htmlFor="playback-auto-refresh">
            <input
              id="playback-auto-refresh"
              type="checkbox"
              checked={autoRefresh}
              onChange={(e) => setAutoRefresh(e.target.checked)}
            />
            <span>Auto-refresh ({realtimeStatus === 'connected' ? '15s' : '5s'})</span>
          </label>
          <button
            type="button"
            className="btn btn-primary"
            onClick={() => void loadPlaybackData({ silent: false })}
            disabled={refreshBusy}
          >
            {refreshBusy ? 'Refreshing...' : 'Refresh'}
          </button>
        </div>
      </header>

      {error && <div className="alert alert-err" role="alert">{error}</div>}

      <div className="panel">
        <div className="panel-header">
          <div>
            <h2 className="panel-title">
              Live Streams ({filteredStreams.length}
              {filteredStreams.length !== streams.length ? ` / ${streams.length}` : ''})
            </h2>
            <p className="panel-subtitle">
              {lastUpdated ? `Last observed at ${lastUpdated}` : 'Waiting for initial fetch'}
            </p>
          </div>
          {streams.length > 0 && (
            <div className="playback-filter-controls">
              <input
                type="search"
                className="input playback-search-input"
                placeholder="Filter session, user, item, tier..."
                aria-label="Filter active streams"
                value={searchQuery}
                onChange={(e) => setSearchQuery(e.target.value)}
              />
            </div>
          )}
        </div>

        {streams.length > 0 && (
          <div className="playback-tier-pills" role="group" aria-label="Filter streams by delivery tier">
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
          <div className="table-wrap" aria-busy="true" aria-label="Loading active playback streams">
            <table className="data-table">
              <thead>
                <tr>
                  <th>Playback / Login</th>
                  <th>User</th>
                  <th>Item / Asset</th>
                  <th>Delivery Tier</th>
                  <th>State</th>
                  <th>Position</th>
                  <th>Updated</th>
                  <th>Actions</th>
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
          <div className="empty-state">
            No playback streams currently active on this server.
          </div>
        ) : filteredStreams.length === 0 ? (
          <div className="empty-state">
            No live streams match the active filter.
          </div>
        ) : (
          <div className="table-wrap">
            <table className="data-table">
              <thead>
                <tr>
                  <th>Playback / Login</th>
                  <th>User</th>
                  <th>Item / Asset</th>
                  <th>Delivery Tier</th>
                  <th>State</th>
                  <th>Position</th>
                  <th>Updated</th>
                  <th>Actions</th>
                </tr>
              </thead>
              <tbody>
                {filteredStreams.map((stream) => {
                  const stopping = stoppingSessionId === streamId(stream);
                  return (
                    <tr key={streamId(stream)}>
                      <td className="mono">
                        {streamId(stream)}
                        {stream.playback_id && <div className="muted-mono">Login #{stream.session_id} · Plan {stream.plan_revision}</div>}
                      </td>
                      <td className="mono">{formatUserDisplay(stream.user_id, userNames)}</td>
                      <td>
                        {renderItemLink(stream.item_id)}{' '}
                        <span className="muted-mono">#{stream.asset_id}</span>
                      </td>
                      <td>
                        <span className={`badge ${tierBadgeClass(stream.tier)}`}>
                          {stream.tier || 'unknown'}
                        </span>
                      </td>
                      <td>
                        <span className={`badge ${stream.paused ? 'badge-warn' : 'badge-ok'}`}>
                          {stream.state ?? (stream.paused ? 'paused' : 'playing')}
                        </span>
                      </td>
                      <td className="mono" title={`${stream.position_ms.toLocaleString()} ms`}>
                        {formatDurationMs(stream.position_ms)}
                      </td>
                      <td className="mono">{formatUnixSeconds(stream.updated_at)}</td>
                      <td>
                        <button
                          type="button"
                          className="btn btn-danger btn-sm"
                          disabled={stopping}
                          onClick={() => setPendingStopStream(stream)}
                        >
                          {stopping ? 'Stopping...' : 'Stop Stream'}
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
            <h2 className="panel-title">Playback Diagnostics</h2>
            <p className="panel-subtitle">
              Cumulative tier distribution, fallback/transcode reasons, and recent planning decisions from <code>GET /admin/v1/playback/diagnostics</code>. Click any tier or reason chip to filter recent decisions.
            </p>
          </div>
        </div>

        {diagError && (
          <div className="alert alert-warn" role="alert">
            Unable to refresh playback diagnostics: {diagError}
          </div>
        )}

        <div className="kpi-grid">
          <div className="kpi-card">
            <div className="kpi-label">Total Plans</div>
            <div className="kpi-value">{diagnostics?.summary.total_plans ?? 0}</div>
            <div className="kpi-detail">Recorded on this server since startup</div>
          </div>

          <div className="kpi-card">
            <div className="kpi-label">Delivery Tier Counts</div>
            <div className="tag-row diag-chip-list" role="group" aria-label="Filter recent decisions by tier">
              {tierEntries.length === 0 ? (
                <span className="muted-mono">No plans recorded yet</span>
              ) : (
                tierEntries.map(([tier, count]) => {
                  const active = diagTierFilter === tier;
                  return (
                    <button
                      key={tier}
                      type="button"
                      className={`badge ${tierBadgeClass(tier)} badge-interactive chip-filter${active ? ' is-active' : ''}`}
                      aria-pressed={active}
                      onClick={() => setDiagTierFilter((prev) => (prev === tier ? null : tier))}
                    >
                      {tier}: {count}
                    </button>
                  );
                })
              )}
            </div>
          </div>

          <div className="kpi-card">
            <div className="kpi-label">Fallback / Transcode Reasons</div>
            <div className="tag-row diag-chip-list" role="group" aria-label="Filter recent decisions by fallback reason">
              {reasonEntries.length === 0 ? (
                <span className="muted-mono">Zero transcode fallbacks recorded</span>
              ) : (
                reasonEntries.map(([reason, count]) => {
                  const active = diagReasonFilter === reason;
                  return (
                    <button
                      key={reason}
                      type="button"
                      className={`badge badge-warn badge-interactive chip-filter${active ? ' is-active' : ''}`}
                      aria-pressed={active}
                      onClick={() =>
                        setDiagReasonFilter((prev) => (prev === reason ? null : reason))
                      }
                    >
                      {reason}: {count}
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
              Showing {filteredDecisions.length} of {recentDecisions.length} recent decision(s)
              {diagTierFilter ? ` · tier: ${diagTierFilter}` : ''}
              {diagReasonFilter ? ` · reason: ${diagReasonFilter}` : ''}
            </span>
            <button
              type="button"
              className="btn btn-ghost btn-sm"
              onClick={() => {
                setDiagTierFilter(null);
                setDiagReasonFilter(null);
              }}
            >
              Clear filter
            </button>
          </div>
        )}

        {initialLoading && !diagnostics ? (
          <div className="table-wrap" aria-busy="true" aria-label="Loading recent planning decisions">
            <table className="data-table">
              <thead>
                <tr>
                  <th>Time</th>
                  <th>Protocol</th>
                  <th>Item / Asset</th>
                  <th>User / Session</th>
                  <th>Tier</th>
                  <th>Pipeline</th>
                  <th>Subtitles</th>
                  <th>Fallback Reason</th>
                  <th>Plan Time</th>
                </tr>
              </thead>
              <tbody>
                {[0, 1, 2].map((row) => (
                  <tr key={row} className="skeleton-row">
                    {Array.from({ length: 9 }).map((_, col) => (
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
          <div className="empty-state">
            No recent playback planning decisions recorded yet.
          </div>
        ) : filteredDecisions.length === 0 ? (
          <div className="empty-state">
            No recent playback planning decisions match the active filter.
          </div>
        ) : (
          <div className="table-wrap">
            <table className="data-table">
              <thead>
                <tr>
                  <th>Time</th>
                  <th>Protocol</th>
                  <th>Item / Asset</th>
                  <th>User / Session</th>
                  <th>Tier</th>
                  <th>Pipeline</th>
                  <th>Subtitles</th>
                  <th>Fallback Reason</th>
                  <th>Plan Time</th>
                </tr>
              </thead>
              <tbody>
                {filteredDecisions.map((trace, idx) => (
                  <tr key={`${trace.timestamp}-${trace.session_id}-${trace.item_id}-${idx}`}>
                    <td className="mono">{formatTraceTime(trace.timestamp)}</td>
                    <td>
                      <span className="badge badge-neutral">{trace.protocol || 'native'}</span>
                    </td>
                    <td className="mono">
                      {renderItemLink(trace.item_id)} / #{trace.asset_id}
                      {trace.shadow_tier && <div className="muted-mono">Candidate: #{trace.shadow_asset_id ?? trace.asset_id} · {trace.shadow_tier}</div>}
                    </td>
                    <td className="mono">
                      {formatUserDisplay(trace.user_id, userNames)} / #{trace.session_id}
                      {trace.playback_id && <div className="muted-mono">Viewing {trace.playback_id} · Intent {trace.intent_revision ?? '—'}</div>}
                    </td>
                    <td>
                      <span className={`badge ${tierBadgeClass(trace.tier)}`}>
                        {trace.tier}
                      </span>
                    </td>
                    <td className="mono">
                      {formatTraceMediaSummary(trace)}
                      {trace.playback_id && <div className="muted-mono">
                        Observed here: video {trace.observed_video_route ?? '—'} · audio {trace.observed_audio_route ?? '—'}
                        {trace.presented ? ' · Presentation reported' : ''}
                      </div>}
                      {trace.video_action && <div className="muted-mono">
                        Video: {trace.video_action} · Audio: {trace.audio_action ?? 'none'}
                        {trace.has_sub_window ? ' · Window' : ''}
                        {trace.tier !== 'direct_play' && trace.grid_duration_ms ? ` · ${trace.grid_duration_ms} ms` : ''}
                      </div>}
                    </td>
                    <td className="mono">{trace.subtitle_delivery || 'none'}</td>
                    <td>
                      {trace.transcode_reason ? (
                        <span className="badge badge-warn">{trace.transcode_reason}</span>
                      ) : (
                        <span className="muted-mono">—</span>
                      )}
                    </td>
                    <td className="mono">{formatPlanDuration(trace.plan_duration_us)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </div>

      <ConfirmDialog
        open={pendingStopStream !== null}
        title={`Stop Active Stream (Session #${pendingStopStream ? streamId(pendingStopStream) : ''})?`}
        description={
          pendingStopStream && (
            <>
              This will cancel any active transcode scheduler work and clear live playback for
              session <code>#{streamId(pendingStopStream)}</code> (user{' '}
              <code>{formatUserDisplay(pendingStopStream.user_id, userNames)}</code>, item{' '}
              <code>#{pendingStopStream.item_id}</code>).
            </>
          )
        }
        confirmLabel="Stop Stream"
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
