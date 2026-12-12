import { useCallback, useEffect, useState } from 'react';
import { AdminApiError, formatBitrate, formatDurationMs } from '../api/adminClient';
import type {
  ActiveStream,
  AdminClient,
  PlaybackDecisionTrace,
  PlaybackDiagnosticsResponse,
} from '../api/adminClient';

export interface PlaybackPageProps {
  client: AdminClient;
  realtimeTick?: number;
  onUnauthorized: () => void;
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

export function PlaybackPage({ client, realtimeTick = 0, onUnauthorized }: PlaybackPageProps) {
  const [streams, setStreams] = useState<ActiveStream[]>([]);
  const [diagnostics, setDiagnostics] = useState<PlaybackDiagnosticsResponse | null>(null);
  const [autoRefresh, setAutoRefresh] = useState(true);
  const [loading, setLoading] = useState(true);
  const [stoppingSessionId, setStoppingSessionId] = useState<number | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);
  const [lastUpdated, setLastUpdated] = useState<string | null>(null);

  const loadPlaybackData = useCallback(async () => {
    setLoading(true);
    setError(null);
    try {
      const [activeRes, diagRes] = await Promise.all([
        client.listActivePlayback(),
        client.getPlaybackDiagnostics(50).catch(() => null),
      ]);
      setStreams(activeRes.streams);
      if (diagRes !== null) {
        setDiagnostics(diagRes);
      }
      setLastUpdated(new Date().toLocaleTimeString());
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      setError(err instanceof Error ? err.message : 'Failed to load active playback streams.');
    } finally {
      setLoading(false);
    }
  }, [client, onUnauthorized]);

  useEffect(() => {
    void loadPlaybackData();
  }, [loadPlaybackData, realtimeTick]);

  useEffect(() => {
    if (!autoRefresh) {
      return undefined;
    }
    const timer = window.setInterval(() => {
      void loadPlaybackData();
    }, 5000);
    return () => window.clearInterval(timer);
  }, [autoRefresh, loadPlaybackData]);

  async function handleStopStream(stream: ActiveStream) {
    setStoppingSessionId(stream.session_id);
    setError(null);
    setNotice(null);
    try {
      await client.stopActiveStream(stream.session_id);
      setStreams((prev) => prev.filter((s) => s.session_id !== stream.session_id));
      setNotice(
        `Stopped active stream for session #${stream.session_id} (item #${stream.item_id}).`,
      );
      void loadPlaybackData();
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      setError(err instanceof Error ? err.message : 'Failed to stop active stream.');
    } finally {
      setStoppingSessionId(null);
    }
  }

  const tierEntries = Object.entries(diagnostics?.summary.by_tier ?? {}).sort(
    ([, a], [, b]) => b - a,
  );
  const reasonEntries = Object.entries(diagnostics?.summary.by_reason ?? {}).sort(
    ([, a], [, b]) => b - a,
  );
  const recentDecisions = diagnostics?.recent ?? [];

  return (
    <section className="page">
      <header className="page-header">
        <div>
          <h1 className="page-title">Active Playback & Diagnostics</h1>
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
            onClick={() => void loadPlaybackData()}
            disabled={loading}
          >
            {loading ? 'Refreshing...' : 'Refresh'}
          </button>
        </div>
      </header>

      {error && <div className="alert alert-err" role="alert">{error}</div>}
      {notice && <div className="alert alert-ok" role="status">{notice}</div>}

      <div className="panel">
        <div className="panel-header">
          <div>
            <h2 className="panel-title">Live Streams ({streams.length})</h2>
            <p className="panel-subtitle">
              {lastUpdated ? `Last observed at ${lastUpdated}` : 'Waiting for initial fetch'}
            </p>
          </div>
        </div>

        {streams.length === 0 ? (
          <div className="empty-state">
            {loading ? 'Loading active playback streams...' : 'No active playback streams across the cluster.'}
          </div>
        ) : (
          <div className="table-wrap">
            <table className="data-table">
              <thead>
                <tr>
                  <th>Session ID</th>
                  <th>User ID</th>
                  <th>Item ID</th>
                  <th>Asset ID</th>
                  <th>Delivery Tier</th>
                  <th>State</th>
                  <th>Position (mm:ss)</th>
                  <th>Position (ms)</th>
                  <th>Node ID</th>
                  <th>Updated</th>
                  <th>Actions</th>
                </tr>
              </thead>
              <tbody>
                {streams.map((stream) => {
                  const stopping = stoppingSessionId === stream.session_id;
                  return (
                    <tr key={stream.session_id}>
                      <td className="mono">{stream.session_id}</td>
                      <td className="mono">{stream.user_id}</td>
                      <td className="mono">{stream.item_id}</td>
                      <td className="mono">{stream.asset_id}</td>
                      <td>
                        <span className={`badge ${tierBadgeClass(stream.tier)}`}>
                          {stream.tier || 'unknown'}
                        </span>
                      </td>
                      <td>
                        <span className={`badge ${stream.paused ? 'badge-warn' : 'badge-ok'}`}>
                          {stream.paused ? 'paused' : 'playing'}
                        </span>
                      </td>
                      <td className="mono">{formatDurationMs(stream.position_ms)}</td>
                      <td className="mono">{stream.position_ms.toLocaleString()} ms</td>
                      <td className="mono">{stream.node_id}</td>
                      <td className="mono">{formatUnixSeconds(stream.updated_at)}</td>
                      <td>
                        <button
                          type="button"
                          className="btn btn-danger btn-sm"
                          disabled={stopping}
                          onClick={() => void handleStopStream(stream)}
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
                      #{trace.item_id} / #{trace.asset_id}
                    </td>
                    <td className="mono">
                      #{trace.user_id} / #{trace.session_id}
                    </td>
                    <td>
                      <span className={`badge ${tierBadgeClass(trace.tier)}`}>
                        {trace.tier}
                      </span>
                    </td>
                    <td className="mono">{formatTraceMediaSummary(trace)}</td>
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
    </section>
  );
}
