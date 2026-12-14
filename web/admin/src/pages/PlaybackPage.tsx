import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { AdminApiError, formatBitrate, formatDurationMs } from '../api/adminClient';
import type {
  ActiveStream,
  AdminClient,
  BufferingPolicy,
  PlaybackDecisionTrace,
  PlaybackDiagnosticsResponse,
} from '../api/adminClient';
import { ConfirmDialog } from '../components/ConfirmDialog';
import { useToast } from '../components/ToastStack';
import {
  countStreamsByTier,
  filterActiveStreams,
  PLAYBACK_TIER_FILTERS,
  type PlaybackTierFilter,
} from '../playbackFilters';
import { formatAdminHash } from '../router';

export interface PlaybackPageProps {
  client: AdminClient;
  realtimeTick?: number;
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
  onInspectItem,
  onUnauthorized,
}: PlaybackPageProps) {
  const { pushToast } = useToast();
  const [streams, setStreams] = useState<ActiveStream[]>([]);
  const [diagnostics, setDiagnostics] = useState<PlaybackDiagnosticsResponse | null>(null);
  const [diagError, setDiagError] = useState<string | null>(null);
  const [autoRefresh, setAutoRefresh] = useState(true);
  const [initialLoading, setInitialLoading] = useState(true);
  const [manualRefreshing, setManualRefreshing] = useState(false);
  const [pendingStopStream, setPendingStopStream] = useState<ActiveStream | null>(null);
  const [stoppingSessionId, setStoppingSessionId] = useState<number | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);
  const [lastUpdated, setLastUpdated] = useState<string | null>(null);
  const [tierFilter, setTierFilter] = useState<PlaybackTierFilter>('all');
  const [searchQuery, setSearchQuery] = useState('');
  const hasLoadedRef = useRef(false);
  const [policy, setPolicy] = useState<BufferingPolicy | null>(null);
  const [savingPolicy, setSavingPolicy] = useState(false);
  const [policyError, setPolicyError] = useState('');
  const policyRevision = useRef(0);

  async function savePolicy(change: Partial<BufferingPolicy>) {
    if (!policy || savingPolicy) return;
    setSavingPolicy(true);
    setPolicyError('');
    policyRevision.current++;
    try {
      const saved = await client.setBufferingPolicy({ ...policy, ...change });
      setPolicy(saved);
      pushToast('ok', saved.enabled ? `Up to ${saved.max_parallel_downloads} video downloads per playback.` : 'Single video download enforced.');
    } catch (err) {
      if (err instanceof AdminApiError && err.status === 401) onUnauthorized();
      else setPolicyError('Could not save the buffering policy. Refresh to check the current setting.');
    } finally {
      policyRevision.current++;
      setSavingPolicy(false);
    }
  }

  const tierCounts = useMemo(() => countStreamsByTier(streams), [streams]);
  const filteredStreams = useMemo(
    () => filterActiveStreams(streams, tierFilter, searchQuery),
    [streams, tierFilter, searchQuery],
  );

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
        const revision = policyRevision.current;
        const [activeSettled, diagSettled, policySettled] = await Promise.allSettled([
          client.listActivePlayback(),
          client.getPlaybackDiagnostics(50),
          client.getBufferingPolicy(),
        ]);

        if ([activeSettled, diagSettled, policySettled].some((result) =>
          result.status === 'rejected' && result.reason instanceof AdminApiError && result.reason.status === 401,
        )) {
          onUnauthorized();
          return;
        }

        // An in-flight refresh must not revert a newer administrative change.
        if (revision === policyRevision.current && revision % 2 === 0) {
          if (policySettled.status === 'fulfilled') {
            setPolicy(policySettled.value);
            setPolicyError('');
          } else {
            setPolicyError('Buffering policy unavailable. Refresh to try again.');
            setPolicy(null);
          }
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

  useEffect(() => {
    if (!autoRefresh) {
      return undefined;
    }
    const timer = window.setInterval(() => {
      void loadPlaybackData({ silent: true });
    }, 5000);
    return () => window.clearInterval(timer);
  }, [autoRefresh, loadPlaybackData]);

  async function executeStopStream(stream: ActiveStream) {
    setStoppingSessionId(streamId(stream));
    setError(null);
    setNotice(null);
    try {
      await client.stopActiveStream(streamId(stream));
      setStreams((prev) => prev.filter((s) => streamId(s) !== streamId(stream)));
      const msg = `Stopped active stream for session #${streamId(stream)} (item #${stream.item_id}).`;
      setNotice(msg);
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
  const refreshBusy = initialLoading || manualRefreshing;

  return (
    <section className="page">
      <header className="page-header">
        <div>
          <h1 className="page-title">Active Playback &amp; Diagnostics</h1>
          <p className="page-subtitle">
            Observe cluster-wide live streams from <code>GET /admin/v1/playback/active</code>, stop active sessions, and inspect planning decisions from <code>GET /admin/v1/playback/diagnostics</code>.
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
            <span>Auto-refresh (5s)</span>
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
      {notice && <div className="alert alert-ok" role="status">{notice}</div>}

      <section className="panel" aria-label="Video buffering policy">
        <div className="panel-header">
          <div>
            <h2 className="panel-title">Parallel video buffering</h2>
            <p className="panel-subtitle">
              Limit simultaneous video downloads per playback. Turning this off enforces one download
              without changing saved preferences. In-flight requests can finish.
            </p>
          </div>
          <div className="page-actions">
            <label className="checkbox-row">
              <input type="checkbox" role="switch" aria-label="Allow parallel video buffering"
                checked={policy?.enabled ?? false} disabled={!policy || savingPolicy}
                onChange={(event) => void savePolicy({ enabled: event.target.checked })} />
              <span>{savingPolicy ? 'Saving…' : !policy ? '—' : policy.enabled ? 'Allowed' : 'Single only'}</span>
            </label>
            <label className="checkbox-row">
              <span>Maximum downloads</span>
              <select className="input" value={policy?.max_parallel_downloads ?? ''}
                disabled={!policy?.enabled || savingPolicy}
                onChange={(event) => void savePolicy({ max_parallel_downloads: Number(event.target.value) })}>
                {!policy && <option value="">—</option>}
                {[2, 3, 4].map((n) => <option key={n} value={n}>{n}</option>)}
              </select>
            </label>
          </div>
        </div>
        {policyError && <div className="alert alert-err" role="alert">{policyError}</div>}
      </section>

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
                placeholder="Filter session, user, item, node..."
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

        {streams.length === 0 ? (
          <div className="empty-state">
            {initialLoading
              ? 'Loading active playback streams...'
              : 'No active playback streams across the cluster.'}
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
                  <th>Node</th>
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
                      <td className="mono">{stream.user_id}</td>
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
                      <td className="mono">{stream.node_id}</td>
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
              Cumulative tier distribution, fallback/transcode reasons, and recent planning decisions from <code>GET /admin/v1/playback/diagnostics</code>.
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
            <div className="kpi-detail">Recorded on this node since startup</div>
          </div>

          <div className="kpi-card">
            <div className="kpi-label">Delivery Tier Counts</div>
            <div className="tag-row diag-chip-list">
              {tierEntries.length === 0 ? (
                <span className="muted-mono">No plans recorded yet</span>
              ) : (
                tierEntries.map(([tier, count]) => (
                  <span key={tier} className={`badge ${tierBadgeClass(tier)}`}>
                    {tier}: {count}
                  </span>
                ))
              )}
            </div>
          </div>

          <div className="kpi-card">
            <div className="kpi-label">Fallback / Transcode Reasons</div>
            <div className="tag-row diag-chip-list">
              {reasonEntries.length === 0 ? (
                <span className="muted-mono">Zero transcode fallbacks recorded</span>
              ) : (
                reasonEntries.map(([reason, count]) => (
                  <span key={reason} className="badge badge-warn">
                    {reason}: {count}
                  </span>
                ))
              )}
            </div>
          </div>
        </div>

        {recentDecisions.length === 0 ? (
          <div className="empty-state">
            No recent playback planning decisions recorded yet.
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
                {recentDecisions.map((trace, idx) => (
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
                      #{trace.user_id} / #{trace.session_id}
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
              <code>#{pendingStopStream.user_id}</code>, item{' '}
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
