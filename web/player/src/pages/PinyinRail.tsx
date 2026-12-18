import { useRef, useState, type PointerEvent } from 'react';

const ALPHABET = [...'#ABCDEFGHIJKLMNOPQRSTUVWXYZ'];

export function PinyinRail({ letters, active, onJump }: {
  letters: readonly string[];
  active: string;
  onJump: (letter: string) => void;
}) {
  const [bubble, setBubble] = useState<{ letter: string; top: number }>();
  const pointer = useRef<number | null>(null);

  function letterAt(event: PointerEvent<HTMLElement>, nearest: boolean) {
    const rail = event.currentTarget;
    const buttons = rail.querySelectorAll<HTMLButtonElement>('button');
    const bounds = rail.getBoundingClientRect();
    const first = buttons[0]!.getBoundingClientRect();
    const last = buttons[buttons.length - 1]!.getBoundingClientRect();
    let index = Math.floor(buttons.length * (event.clientY - first.top) / (last.bottom - first.top));
    index = Math.max(0, Math.min(buttons.length - 1, index));
    if (!letters.includes(ALPHABET[index]!)) {
      if (!nearest) return undefined;
      const target = ALPHABET.slice(index + 1).find((letter) => letters.includes(letter))
        ?? ALPHABET.slice(0, index).reverse().find((letter) => letters.includes(letter));
      if (!target) return undefined;
      index = ALPHABET.indexOf(target);
    }
    const row = buttons[index]!.getBoundingClientRect();
    return { letter: ALPHABET[index]!, top: row.top + row.height / 2 - bounds.top };
  }

  function release(event: PointerEvent<HTMLElement>) {
    if (pointer.current !== event.pointerId) return;
    pointer.current = null;
    setBubble(undefined);
  }

  return (
    <nav className="pinyin-rail" aria-label="按首字母跳转"
      onPointerDown={(event) => {
        if (event.pointerType === 'mouse') return;
        pointer.current = event.pointerId;
        event.currentTarget.setPointerCapture(event.pointerId);
        setBubble(letterAt(event, true));
      }}
      onPointerMove={(event) => {
        if (pointer.current === event.pointerId) setBubble(letterAt(event, true));
        else if (event.pointerType === 'mouse') setBubble(letterAt(event, false));
      }}
      onPointerUp={(event) => {
        if (pointer.current !== event.pointerId) return;
        const target = letterAt(event, true);
        release(event);
        if (target) onJump(target.letter);
      }}
      onPointerCancel={release}
      onLostPointerCapture={release}
      onPointerLeave={() => { if (pointer.current === null) setBubble(undefined); }}>
      {ALPHABET.map((letter) => (
        <button type="button" key={letter} aria-pressed={active === letter} disabled={!letters.includes(letter)}
          aria-label={letter === '#' ? '跳转到数字和符号' : `跳转到 ${letter}`} onClick={() => onJump(letter)}>{letter}</button>
      ))}
      {bubble && <span className="pinyin-rail__bubble" style={{ top: bubble.top }} aria-hidden="true">{bubble.letter}</span>}
    </nav>
  );
}
