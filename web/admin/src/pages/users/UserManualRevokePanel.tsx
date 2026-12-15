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
      setFormError('Enter a valid positive integer session ID.');
      return;
    }
    setFormError(null);
    onRequestRevoke(sessionId);
  }

  return (
    <details className="panel collapsible-panel">
      <summary className="panel-title" style={{ cursor: 'pointer' }}>
        Advanced: Revoke session by numeric ID
      </summary>

      <p className="panel-subtitle">
        Manual fallback for <code>DELETE /admin/v1/sessions/&#123;id&#125;</code>. Use the per-user
        Sessions panel above for one-click revocation.
      </p>

      {formError && (
        <div className="alert alert-err" role="alert">
          {formError}
        </div>
      )}

      <form className="inline-form" onSubmit={handleSubmit}>
        <div className="field field-grow">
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
    </details>
  );
}
