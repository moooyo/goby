import { formatJobKind } from './librariesHelpers';
import type { ScanHistoryEntry } from './librariesHelpers';

export interface ScanHistoryPanelProps {
  history: ScanHistoryEntry[];
}

export function ScanHistoryPanel({ history }: ScanHistoryPanelProps) {
  return (
    <div className="panel">
      <div className="panel-header">
        <div>
          <h2 className="panel-title">本次会话扫描记录</h2>
          <p className="panel-subtitle">当前管理会话中手动发起的扫描任务回执</p>
        </div>
      </div>

      {history.length === 0 ? (
        <div className="empty-state">当前会话尚未发起过媒体库扫描。</div>
      ) : (
        <div className="table-wrap">
          <table className="data-table table--cards-mobile">
            <thead>
              <tr>
                <th>发起时间</th>
                <th>媒体库</th>
                <th>任务编号</th>
                <th>任务类型</th>
                <th>扫描范围</th>
                <th>强制刷新</th>
                <th>入队结果</th>
              </tr>
            </thead>
            <tbody>
              {history.map((entry, idx) => (
                <tr key={`${entry.job_id}-${idx}`}>
                  <td data-label="发起时间" className="mono">
                    {entry.requestedAt}
                  </td>
                  <td data-label="媒体库">
                    {entry.libraryName ? (
                      <>
                        <strong translate="no">{entry.libraryName}</strong>{' '}
                        <span className="muted-mono">#{entry.library_id}</span>
                      </>
                    ) : (
                      <span className="mono">#{entry.library_id}</span>
                    )}
                  </td>
                  <td data-label="任务编号" className="mono">
                    #{entry.job_id}
                  </td>
                  <td data-label="任务类型">{formatJobKind(entry.kind)}</td>
                  <td data-label="扫描范围" className="mono" translate="no">
                    {entry.prefix || '全库'}
                  </td>
                  <td data-label="强制刷新">{entry.force ? '是' : '否'}</td>
                  <td data-label="入队结果">
                    <span className={`badge ${entry.enqueued ? 'badge-ok' : 'badge-warn'}`}>
                      {entry.enqueued ? '已入队' : '已合并去重'}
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
