import { useCallback, useEffect, useState } from 'react';
import { AdminApiError, formatDurationMs } from '../api/adminClient';
import type { ActiveStream, AdminClient } from '../api/adminClient';

export interface PlaybackPageProps {
  client: AdminClient;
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

export function PlaybackPage({ client, onUnauthorized }: PlaybackPageProps) {
  const [streams, setStreams] = useState<ActiveStream[]>([]);
  const [autoRefresh, setAutoRefresh] = useState(true);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [lastUpdated, setLastUpdated] = useState<string | null>(null);

  const loadStreams = useCallback(async () => {
    setLoading(true);
    setError(null);
    try {
      const res = await client.listActivePlayback();
      setStreams(res.streams);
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
    void loadStreams();
  }, [loadStreams]);

  useEffect(() => {
    if (!autoRefresh) {
      return undefined;
    }
    const timer = window.setInterval(() => {
      void loadStreams();
    }, 5000);
    return () => window.clearInterval(timer);
  }, [autoRefresh, loadStreams]);

  return (
    <section className="page">
      <header className="page-header">
        <div>
          <h1 className="page-title">Active Playback Observation</h1>
          <p className="page-subtitle">
            Read-only cluster-wide live stream snapshot from <code>GET /admin/v1/playback/active</code>. All positions are canonical milliseconds.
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
            onClick={() => void loadStreams()}
            disabled={loading}
          >
            {loading ? 'Refreshing...' : 'Refresh'}
          </button>
        </div>
      </header>

      {error && <div className="alert alert-err" role="alert">{error}</div>}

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
                </tr>
              </thead>
              <tbody>
                {streams.map((stream) => (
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
