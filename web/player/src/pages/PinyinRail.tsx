import { useRef, useState, type PointerEvent } from 'react';

const ALPHABET = [...'#ABCDEFGHIJKLMNOPQRSTUVWXYZ'];

function findNearestLetter(letter: string, available: ReadonlySet<string>): string | undefined {
  if (available.has(letter)) return letter;
  const index = ALPHABET.indexOf(letter);
  if (index < 0) return undefined;
  return (
    ALPHABET.slice(index + 1).find((candidate) => available.has(candidate)) ??
    ALPHABET.slice(0, index).reverse().find((candidate) => available.has(candidate))
  );
}

export function PinyinRail({
  letters,
  active,
  onJump,
}: {
  letters: readonly string[];
  active: string;
  onJump: (letter: string, smooth?: boolean) => void;
}) {
  const [bubble, setBubble] = useState<{ letter: string; top: number }>();
  const available = new Set(letters);
  const pointerIdRef = useRef<number | null>(null);
  const lastHitRef = useRef<{ letter: string; top: number } | undefined>(undefined);

  function letterAt(event: PointerEvent<HTMLElement>): { letter: string; top: number } | undefined {
    const rail = event.currentTarget;
    const buttons = rail.querySelectorAll<HTMLButtonElement>('button');
    if (buttons.length === 0) return undefined;
    const bounds = rail.getBoundingClientRect();
    const first = buttons[0]!.getBoundingClientRect();
    const last = buttons[buttons.length - 1]!.getBoundingClientRect();
    const span = Math.max(1, last.bottom - first.top);
    let index = Math.floor((buttons.length * (event.clientY - first.top)) / span);
    index = Math.max(0, Math.min(buttons.length - 1, index));
    const button = buttons[index]!;
    const row = button.getBoundingClientRect();
    return {
      letter: ALPHABET[index]!,
      top: row.top + row.height / 2 - bounds.top,
    };
  }

  function jumpTo(rawLetter: string) {
    const target = findNearestLetter(rawLetter, available);
    if (target) onJump(target, true);
  }

  function cancelDrag(event: PointerEvent<HTMLElement>) {
    if (pointerIdRef.current !== event.pointerId) return;
    pointerIdRef.current = null;
    lastHitRef.current = undefined;
    setBubble(undefined);
  }

  return (
    <nav
      className="pinyin-rail az-rail"
      aria-label="按首字母跳转"
      onPointerDown={(event) => {
        if (event.button !== 0 && event.pointerType === 'mouse') return;
        pointerIdRef.current = event.pointerId;
        try {
          event.currentTarget.setPointerCapture(event.pointerId);
        } catch {
          // Pointer capture may fail in synthetic test environments.
        }
        const hit = letterAt(event);
        lastHitRef.current = hit;
        if (hit) setBubble(hit);
      }}
      onPointerMove={(event) => {
        const hit = letterAt(event);
        if (!hit) return;
        if (pointerIdRef.current === event.pointerId) {
          lastHitRef.current = hit;
          setBubble((prev) => (prev?.letter === hit.letter && prev.top === hit.top ? prev : hit));
        } else if (event.pointerType === 'mouse') {
          setBubble((prev) => (prev?.letter === hit.letter && prev.top === hit.top ? prev : hit));
        }
      }}
      onPointerUp={(event) => {
        if (pointerIdRef.current !== event.pointerId) return;
        const hit = letterAt(event) ?? lastHitRef.current;
        pointerIdRef.current = null;
        lastHitRef.current = undefined;
        setBubble(undefined);
        if (hit) jumpTo(hit.letter);
      }}
      onPointerCancel={cancelDrag}
      onLostPointerCapture={cancelDrag}
      onPointerLeave={() => {
        if (pointerIdRef.current === null) {
          setBubble(undefined);
        }
      }}
    >
      {ALPHABET.map((letter) => {
        const hasItems = available.has(letter);
        const isCurrent = active === letter;
        const cls = [hasItems ? '' : 'is-off', isCurrent ? 'is-cur' : ''].filter(Boolean).join(' ');
        return (
          <button
            type="button"
            key={letter}
            className={cls || undefined}
            aria-pressed={isCurrent}
            aria-label={
              letter === '#'
                ? hasItems
                  ? '跳转到数字和符号'
                  : '数字和符号，没有片子'
                : hasItems
                  ? `跳转到 ${letter}`
                  : `${letter}，没有片子`
            }
            onClick={(event) => {
              // Pointer presses jump once on pointerup; handle keyboard activations here.
              if (event.detail === 0) {
                jumpTo(letter);
              }
            }}
          >
            {letter}
          </button>
        );
      })}
      {bubble && (
        <span className="pinyin-rail__bubble az-bubble" style={{ top: bubble.top }} aria-hidden="true">
          {bubble.letter}
        </span>
      )}
    </nav>
  );
}
