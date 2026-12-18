import { useId, useRef, useState, type KeyboardEvent } from 'react';
import { Icon } from '../../components/Icons';
import './detail-playback-menu.css';

export interface DetailPlaybackOption {
  value: string;
  label: string;
  description?: string;
}

export function DetailPlaybackMenu({ label, value, options, onChange }: {
  label: string;
  value: string;
  options: readonly DetailPlaybackOption[];
  onChange: (value: string, trigger: HTMLButtonElement | null) => void;
}) {
  const id = useId();
  const trigger = useRef<HTMLButtonElement>(null);
  const menu = useRef<HTMLDivElement>(null);
  const [open, setOpen] = useState(false);
  const selected = options.find((option) => option.value === value) ?? options[0];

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
    const opensAbove = above >= Math.min(256, below);
    const width = Math.min(286, window.innerWidth - 24);
    popup.style.width = `${width}px`;
    popup.style.left = `${Math.max(12, Math.min(anchor.left, window.innerWidth - width - 12))}px`;
    popup.style.maxHeight = `${Math.max(44, Math.min(390, opensAbove ? above : below))}px`;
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
    const rows = [...event.currentTarget.querySelectorAll<HTMLButtonElement>('button')];
    if (!rows.length) return;
    event.preventDefault();
    const index = rows.indexOf(document.activeElement as HTMLButtonElement);
    const next = event.key === 'Home' ? 0 : event.key === 'End' ? rows.length - 1 :
      (index + (event.key === 'ArrowDown' ? 1 : rows.length - 1)) % rows.length;
    rows[next]?.focus();
  }

  return (
    <>
      <button ref={trigger} className="detail-tool detail-playback-trigger" aria-label={`${label}：${selected?.label ?? '自动选择'}`}
        type="button" aria-haspopup="menu" aria-expanded={open} aria-controls={id} onClick={toggle}>
        <span>{label}</span>
        <strong>{selected?.label ?? '自动选择'} <Icon name="arrowDown" size={13} /></strong>
      </button>
      <div id={id} ref={menu} className="detail-playback-menu" popover="auto" role="menu" aria-label={label}
        onToggle={(event) => setOpen(event.newState === 'open')} onKeyDown={moveFocus}>
        {options.map((option) => (
          <button type="button" key={option.value} role="menuitemradio" aria-checked={option.value === value}
            onClick={() => { close(); onChange(option.value, trigger.current); }}>
            <span>{option.label}{option.description && <small>{option.description}</small>}</span>
            {option.value === value && <Icon name="check" size={17} />}
          </button>
        ))}
      </div>
    </>
  );
}
