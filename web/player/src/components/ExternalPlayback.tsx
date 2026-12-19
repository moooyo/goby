import { useEffect, useId, useImperativeHandle, useRef, useState, type Ref } from 'react';
import { api } from '../lib/api.ts';
import { availableExternalPlayers, externalPlaybackURL, readExternalPlayer, type ExternalPlayerId } from '../lib/externalPlayback.ts';
import { Icon } from './Icons';
import './external-playback.css';

export interface ExternalPlaybackHandle {
  open: (player: ExternalPlayerId, returnFocus: HTMLElement | null) => void;
}

export function ExternalPlayback({ itemId, assetId, ref }: { itemId: number; assetId: number; ref?: Ref<ExternalPlaybackHandle> }) {
  const dialog = useRef<HTMLDialogElement>(null);
  const trigger = useRef<HTMLElement | null>(null);
  const field = useRef<HTMLInputElement>(null);
  const request = useRef<AbortController | null>(null);
  const id = useId();
  const [player, setPlayer] = useState<ExternalPlayerId>(readExternalPlayer);
  const [link, setLink] = useState<{ url: string; expiresAt: number }>();
  const [busy, setBusy] = useState(false);
  const [notice, setNotice] = useState('');
  const launch = link ? externalPlaybackURL(player, link.url, window.location.origin) : null;

  useEffect(() => () => request.current?.abort(), []);

  useImperativeHandle(ref, () => ({
    open(nextPlayer, returnFocus) {
      trigger.current = returnFocus;
      setPlayer(nextPlayer);
      setNotice('');
      dialog.current?.showModal();
      void issue();
    },
  }));

  function reset() {
    request.current?.abort();
    request.current = null;
    setLink(undefined);
    setBusy(false);
    trigger.current?.focus();
  }

  async function issue() {
    request.current?.abort();
    const active = new AbortController();
    request.current = active;
    setBusy(true);
    setNotice('');
    setLink(undefined);
    try {
      const ticket = await api.getItemDownloadUrl(itemId, { asset_id: assetId }, active.signal);
      if (active.signal.aborted) return;
      if (!ticket.playback_url) throw new Error('The server did not issue an inline media link');
      const url = new URL(api.resolveMediaUrl(ticket.playback_url), window.location.origin);
      if (!/^\/media\/v1\/assets\/[1-9]\d*\/direct$/.test(url.pathname) || !url.searchParams.get('ticket')) throw new Error('Invalid inline media link');
      setLink({ url: url.href, expiresAt: Date.now() + ticket.expires_in_ms });
    } catch {
      if (!active.signal.aborted) setNotice('暂时无法生成原文件播放链接。');
    } finally {
      if (!active.signal.aborted) setBusy(false);
    }
  }

  function expired() {
    if (!link || Date.now() < link.expiresAt) return false;
    setLink(undefined);
    setNotice('链接已过期，请重新生成。');
    return true;
  }

  async function copy() {
    if (!link || expired()) return;
    try {
      await navigator.clipboard.writeText(link.url);
      setNotice('已复制临时链接。');
    } catch {
      field.current?.focus();
      field.current?.select();
      setNotice('链接已选中，可手动复制。');
    }
  }

  return (
    <dialog
      ref={dialog}
      className="external-playback"
      aria-labelledby={id}
      style={{ padding: 0 }}
      onClose={reset}
      onClick={(event) => {
        if (event.target === event.currentTarget) {
          event.currentTarget.close();
        }
      }}
    >
      <div className="external-playback__body" style={{ padding: 'clamp(16px, 4vw, 24px)' }}>
        <form method="dialog" className="external-playback__header">
          <h2 id={id}>外部播放</h2>
          <button type="submit" className="btn btn--ghost btn--icon" aria-label="关闭外部播放"><Icon name="close" /></button>
        </form>
        <p>使用短期有效的原文件链接。外部应用不会同步续播进度，请勿分享此链接。</p>
        <label className="external-playback__field">打开方式
          <select value={player} onChange={(event) => setPlayer(event.target.value as ExternalPlayerId)}>
            {availableExternalPlayers().map(({ id: key, label }) => <option key={key} value={key}>{label}</option>)}
          </select>
        </label>
        {link && <label className="external-playback__field">临时播放链接<input ref={field} readOnly value={link.url} /></label>}
        <div className="external-playback__actions">
          {launch && <a className="btn btn--primary" href={launch} rel="noreferrer" onClick={(event) => { if (expired()) event.preventDefault(); }}>在应用中打开</a>}
          {link && <button type="button" className="btn btn--ghost" onClick={() => void copy()}>复制链接</button>}
          <button type="button" className="btn btn--ghost" disabled={busy} onClick={() => void issue()}>{busy ? '正在生成…' : '重新生成链接'}</button>
        </div>
        {notice && <p role="status">{notice}</p>}
      </div>
    </dialog>
  );
}
