import { useState } from 'react';
import { useToast } from '../../components/ToastStack';
import type { GeneratedCommand } from './recoveryHelpers';

export interface CommandBlockProps {
  item: GeneratedCommand;
}

export function CommandBlock({ item }: CommandBlockProps) {
  const { pushToast } = useToast();
  const [copied, setCopied] = useState(false);

  async function handleCopy() {
    try {
      if (typeof navigator !== 'undefined' && navigator.clipboard?.writeText) {
        await navigator.clipboard.writeText(item.command);
      } else {
        throw new Error('Clipboard API unavailable');
      }
      setCopied(true);
      pushToast('ok', `Copied "${item.title}" to clipboard.`);
      window.setTimeout(() => setCopied(false), 1800);
    } catch {
      pushToast('warn', 'Clipboard write unavailable. Select and copy the command manually.');
    }
  }

  return (
    <div className="recovery-cmd-card" data-testid={`command-block-${item.id}`}>
      <div className="recovery-cmd-header">
        <div>
          <div className="recovery-cmd-title">{item.title}</div>
          <div className="recovery-cmd-desc">{item.description}</div>
        </div>
        <button
          type="button"
          className="btn btn-ghost btn-sm"
          onClick={() => void handleCopy()}
          aria-label={`Copy ${item.title}`}
        >
          {copied ? 'Copied' : 'Copy CLI'}
        </button>
      </div>
      <pre className="recovery-cmd-pre">
        <code>{item.command}</code>
      </pre>
    </div>
  );
}
