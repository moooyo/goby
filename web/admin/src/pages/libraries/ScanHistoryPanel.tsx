import type { ScanHistoryEntry } from './librariesHelpers';

export interface ScanHistoryPanelProps {
  history: ScanHistoryEntry[];
}

export function ScanHistoryPanel({ history }: ScanHistoryPanelProps) {
  return (
    <div className="panel">
      <div className="panel-header">
        <div>
          <h2 className="panel-title">Triggered Scan Log</h2>
          <p className="panel-subtitle">Jobs submitted during this administration session</p>
        </div>
      </div>

      {history.length === 0 ? (
        <div className="empty-state">No library scans have been triggered in this session.</div>
      ) : (
        <div className="table-wrap">
          <table className="data-table">
            <thead>
              <tr>
                <th>Time</th>
                <th>Library ID</th>
                <th>Job ID</th>
                <th>Kind</th>
                <th>Prefix</th>
                <th>Force</th>
                <th>Queue Result</th>
              </tr>
            </thead>
            <tbody>
              {history.map((entry, idx) => (
                <tr key={`${entry.job_id}-${idx}`}>
                  <td className="mono">{entry.requestedAt}</td>
                  <td className="mono">{entry.library_id}</td>
                  <td className="mono">#{entry.job_id}</td>
                  <td className="mono">{entry.kind}</td>
                  <td className="mono">{entry.prefix || '—'}</td>
                  <td>{entry.force ? 'Yes' : 'No'}</td>
                  <td>
                    <span className={`badge ${entry.enqueued ? 'badge-ok' : 'badge-warn'}`}>
                      {entry.enqueued ? 'enqueued' : 'deduplicated'}
                    </span>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </div>
  );
}
