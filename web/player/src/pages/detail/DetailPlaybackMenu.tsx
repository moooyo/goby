import { useId, useRef, useState, type KeyboardEvent, type ReactNode } from 'react';
import { Icon } from '../../components/Icons';
import './detail-playback-menu.css';

export type PlayerBadgeId = 'goby' | 'vlc' | 'iina' | 'infuse' | 'mpv' | 'potplayer' | 'mx' | 'dandanplay';

export interface DetailPlaybackOption {
  value: string;
  label: string;
  selectedLabel?: string;
  description?: string;
  isDefault?: boolean;
  playerBadge?: PlayerBadgeId;
}

const PLAYER_BADGE_STYLE: Record<Exclude<PlayerBadgeId, 'goby'>, { bg: string; glyph: string }> = {
  vlc: { bg: '#e8730c', glyph: 'V' },
  iina: { bg: '#5552d6', glyph: 'I' },
  infuse: { bg: '#e0560f', glyph: 'In' },
  mpv: { bg: '#6b3fa0', glyph: 'm' },
  potplayer: { bg: '#c99312', glyph: 'P' },
  mx: { bg: '#1d72d8', glyph: 'MX' },
  dandanplay: { bg: '#0a8aa8', glyph: '弹' },
};

function PlayerBrandBadge({ id }: { id: PlayerBadgeId }) {
  if (id === 'goby') {
    return (
      <span className="detail-player-icon is-native" aria-hidden="true">
        <span>G</span>
      </span>
    );
  }
  const spec = PLAYER_BADGE_STYLE[id];
  if (id === 'vlc') {
    return (
      <span className="detail-player-icon" style={{ background: spec.bg }} aria-hidden="true">
        <svg width="17" height="17" viewBox="0 0 24 24" fill="none" aria-hidden="true">
          <path d="M12 3 6.5 19h11L12 3Z" fill="#fff" />
          <path d="M8.5 13h7M9.6 9.5h4.8" stroke="#e8730c" strokeWidth="2.1" strokeLinecap="round" />
          <rect x="4.5" y="18.5" width="15" height="2.4" rx="1.2" fill="#fff" />
        </svg>
      </span>
    );
  }
  if (id === 'mpv') {
    return (
      <span className="detail-player-icon" style={{ background: spec.bg }} aria-hidden="true">
        <svg width="17" height="17" viewBox="0 0 24 24" fill="none" aria-hidden="true">
          <circle cx="12" cy="12" r="8.5" stroke="#fff" strokeWidth="2" />
          <path d="M10 8.8v6.4L15.6 12 10 8.8Z" fill="#fff" />
        </svg>
      </span>
    );
  }
  if (id === 'infuse') {
    return (
      <span className="detail-player-icon" style={{ background: spec.bg }} aria-hidden="true">
        <svg width="16" height="16" viewBox="0 0 24 24" fill="none" aria-hidden="true">
          <path d="M6.5 5.5v13l12-6.5-12-6.5Z" fill="#fff" />
        </svg>
      </span>
    );
  }
  return (
    <span className="detail-player-icon" style={{ background: spec.bg }} aria-hidden="true">
      <span>{spec.glyph}</span>
    </span>
  );
}

export function DetailPlaybackMenu({ label, value, options, onChange, footer }: {
  label: string;
  value: string;
  options: readonly DetailPlaybackOption[];
  onChange: (value: string, trigger: HTMLButtonElement | null) => void;
  footer?: (closeMenu: () => void) => ReactNode;
}) {
  const id = useId();
  const trigger = useRef<HTMLButtonElement>(null);
  const menu = useRef<HTMLDivElement>(null);
  const [open, setOpen] = useState(false);
  const selected = options.find((option) => option.value === value) ?? options[0];
  const triggerValue = selected?.selectedLabel ?? selected?.label ?? '自动选择';

  function close() {
    menu.current?.hidePopover();
    trigger.current?.focus();
  }

  function toggle() {
    const popup = menu.current;
    const anchor = trigger.current?.getBoundingClientRect();
    if (!popup || !anchor) return;
    if (popup.matches(':popover-open')) {
      close();
      return;
    }
    const navigation = document.querySelector('.top-nav')?.getBoundingClientRect();
    const topLimit = Math.max(12, navigation && navigation.bottom < anchor.top ? navigation.bottom + 8 : 0);
    const bottomLimit = Math.min(window.innerHeight - 12, navigation && navigation.top > anchor.bottom ? navigation.top - 8 : window.innerHeight);
    const above = anchor.top - topLimit - 8;
    const below = bottomLimit - anchor.bottom - 8;
    const opensAbove = above >= Math.min(280, below);
    const width = Math.min(300, window.innerWidth - 24);
    popup.style.width = `${width}px`;
    popup.style.left = `${Math.max(12, Math.min(anchor.left, window.innerWidth - width - 12))}px`;
    popup.style.maxHeight = `${Math.max(88, Math.min(460, opensAbove ? above : below))}px`;
    popup.style.top = opensAbove ? 'auto' : `${anchor.bottom + 8}px`;
    popup.style.bottom = opensAbove ? `${window.innerHeight - anchor.top + 8}px` : 'auto';
    popup.showPopover();
    (popup.querySelector<HTMLElement>('[aria-checked="true"]') ?? popup.querySelector<HTMLElement>('button'))?.focus();
  }

  function moveFocus(event: KeyboardEvent<HTMLDivElement>) {
    if (event.key === 'Escape') {
      event.stopPropagation();
      event.preventDefault();
      close();
      return;
    }
    if (!['ArrowDown', 'ArrowUp', 'Home', 'End'].includes(event.key)) return;
    const rows = [...event.currentTarget.querySelectorAll<HTMLButtonElement>('button:not(:disabled)')];
    if (!rows.length) return;
    event.preventDefault();
    const index = rows.indexOf(document.activeElement as HTMLButtonElement);
    const next = event.key === 'Home' ? 0 : event.key === 'End' ? rows.length - 1 :
      (index + (event.key === 'ArrowDown' ? 1 : rows.length - 1)) % rows.length;
    rows[next]?.focus();
  }

  return (
    <div className="detail-menu-anchor">
      <button ref={trigger} className={`detail-setting detail-playback-trigger${open ? ' is-open' : ''}`}
        aria-label={`${label}：${triggerValue}`}
        type="button" aria-haspopup="menu" aria-expanded={open} aria-controls={id} onClick={toggle}>
        <span className="detail-setting-label">{label}</span>
        <span className="detail-setting-value">
          <span>{triggerValue}</span>
          <Icon name="chevronDown" size={15} />
        </span>
      </button>
      <div id={id} ref={menu} className="detail-playback-menu" popover="auto" role="menu" aria-label={label}
        onToggle={(event) => setOpen(event.newState === 'open')} onKeyDown={moveFocus}>
        <div className="detail-menu-heading">{label}</div>
        {options.map((option) => (
          <button type="button" key={option.value}
            className={`detail-menu-option${option.playerBadge ? ' has-icon' : ''}`}
            role="menuitemradio" aria-checked={option.value === value}
            onClick={() => { close(); onChange(option.value, trigger.current); }}>
            {option.playerBadge && <PlayerBrandBadge id={option.playerBadge} />}
            <span className="detail-option-copy">
              <span className="detail-option-title">
                <span>{option.label}</span>
                {option.isDefault && <small className="detail-menu-default">默认</small>}
              </span>
              {option.description && <span className="detail-option-description">{option.description}</span>}
            </span>
            {option.value === value && <span className="detail-menu-check" aria-hidden="true"><Icon name="check" size={16} /></span>}
          </button>
        ))}
        {footer && <div className="detail-menu-footer">{footer(close)}</div>}
      </div>
    </div>
  );
}
