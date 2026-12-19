import { useEffect, useState } from 'react';
import type { FormEvent } from 'react';
import { parseManualSessionId } from './usersHelpers';

export interface UserManualRevokePanelProps {
  revoking: boolean;
  resetNonce: number;
  onRequestRevoke: (sessionId: number) => void;
}

export function UserManualRevokePanel({
  revoking,
  resetNonce,
  onRequestRevoke,
}: UserManualRevokePanelProps) {
  const [sessionIdInput, setSessionIdInput] = useState('');
  const [formError, setFormError] = useState<string | null>(null);

  useEffect(() => {
    if (resetNonce > 0) {
      setSessionIdInput('');
      setFormError(null);
    }
  }, [resetNonce]);

  function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const sessionId = parseManualSessionId(sessionIdInput);
    if (sessionId === null) {
      setFormError('请输入有效的正整数会话编号。');
      return;
    }
    setFormError(null);
    onRequestRevoke(sessionId);
  }

  return (
    <details className="panel collapsible-panel users-manual-revoke">
      <summary className="collapsible-summary">
        <span className="users-collapsible-title">按会话编号手动注销</span>
      </summary>

      <div className="collapsible-body">
        <p className="field-help" style={{ margin: '0 0 12px' }}>
          若已知特定登录会话的数字编号，可在此直接将其注销并使关联的播放凭据立即失效。
        </p>

        {formError && (
          <div className="alert alert-err" role="alert" style={{ marginBottom: 12 }}>
            {formError}
          </div>
        )}

        <form className="inline-form" onSubmit={handleSubmit}>
          <div className="field field-grow">
            <label htmlFor="revoke-session-id">会话编号</label>
            <input
              id="revoke-session-id"
              type="number"
              min={1}
              step={1}
              placeholder="例如 42"
              value={sessionIdInput}
              onChange={(e) => setSessionIdInput(e.target.value)}
              required
            />
          </div>
          <button type="submit" className="btn btn-danger btn-sm" disabled={revoking}>
            {revoking ? '注销中…' : '注销会话'}
          </button>
        </form>
      </div>
    </details>
  );
}
