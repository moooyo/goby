import { useEffect, useState } from 'react';
import type { FormEvent } from 'react';

export interface UserManualRevokePanelProps {
  revoking: boolean;
  resetNonce: number;
  onRequestRevoke: (sessionId: number) => void;
  onError: (message: string) => void;
}

export function UserManualRevokePanel({
  revoking,
  resetNonce,
  onRequestRevoke,
  onError,
}: UserManualRevokePanelProps) {
  const [sessionIdInput, setSessionIdInput] = useState('');

  useEffect(() => {
    if (resetNonce > 0) {
      setSessionIdInput('');
    }
  }, [resetNonce]);

  function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const sessionId = Number.parseInt(sessionIdInput.trim(), 10);
    if (!Number.isSafeInteger(sessionId) || sessionId <= 0) {
      onError('Enter a valid positive integer session ID.');
      return;
    }
    onRequestRevoke(sessionId);
  }

  return (
    <div className="panel">
      <div className="panel-header">
        <div>
          <h2 className="panel-title">Revoke Session by ID</h2>
          <p className="panel-subtitle">
            Manual fallback for <code>DELETE /admin/v1/sessions/&#123;id&#125;</code>. Use the
            per-user Sessions panel above for one-click revocation.
          </p>
        </div>
      </div>

      <form className="form-stack" onSubmit={handleSubmit}>
        <div className="field">
          <label htmlFor="revoke-session-id">Session ID</label>
          <input
            id="revoke-session-id"
            type="number"
            min={1}
            step={1}
            placeholder="e.g. 42"
            value={sessionIdInput}
            onChange={(e) => setSessionIdInput(e.target.value)}
            required
          />
        </div>
        <button type="submit" className="btn btn-danger" disabled={revoking}>
          {revoking ? 'Revoking...' : 'Revoke Session'}
        </button>
      </form>
    </div>
  );
}
