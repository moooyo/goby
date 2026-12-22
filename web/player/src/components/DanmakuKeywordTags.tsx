import { useState, type KeyboardEvent } from 'react';
import { Icon } from './Icons';
import { cleanDanmakuKeywords, DANMAKU_KEYWORD_LIMIT } from '../lib/danmaku/appearance.ts';

export interface DanmakuKeywordTagsProps {
  value: string;
  onChange: (next: string) => void;
  className?: string;
  placeholder?: string;
  ariaLabel?: string;
  inputId?: string;
}

export function parseDanmakuKeywordList(value: string): string[] {
  if (!value) return [];
  return cleanDanmakuKeywords(value)
    .split('\n')
    .filter(Boolean);
}

export function DanmakuKeywordTags({
  value,
  onChange,
  className = '',
  placeholder = '＋ 添加屏蔽词（回车确认）',
  ariaLabel = '添加屏蔽词',
  inputId,
}: DanmakuKeywordTagsProps) {
  const [draft, setDraft] = useState('');
  const words = parseDanmakuKeywordList(value);

  function addDraft() {
    const trimmed = draft.trim();
    if (!trimmed) return;
    const incoming = trimmed
      .split(/[\r\n,，]+/)
      .map((w) => w.trim())
      .filter(Boolean);
    if (!incoming.length) return;
    const existing = new Set(words.map((w) => w.toLowerCase()));
    const merged = [...words];
    for (const word of incoming) {
      if (!existing.has(word.toLowerCase())) {
        existing.add(word.toLowerCase());
        merged.push(word);
      }
    }
    const cleaned = cleanDanmakuKeywords(merged.join('\n'));
    if (cleaned.length <= DANMAKU_KEYWORD_LIMIT) {
      onChange(cleaned);
    }
    setDraft('');
  }

  function removeWord(target: string) {
    const next = words.filter((w) => w !== target);
    onChange(cleanDanmakuKeywords(next.join('\n')));
  }

  function handleKeyDown(event: KeyboardEvent<HTMLInputElement>) {
    event.stopPropagation();
    if (event.key === 'Enter') {
      event.preventDefault();
      addDraft();
    } else if (event.key === 'Backspace' && !draft && words.length > 0) {
      removeWord(words[words.length - 1]!);
    }
  }

  return (
    <div className={`danmaku-keyword-tags ${className}`.trim()}>
      {words.map((word) => (
        <span key={word} className="danmaku-keyword-tag">
          <span>{word}</span>
          <button
            type="button"
            aria-label={`移除屏蔽词 ${word}`}
            onClick={() => removeWord(word)}
          >
            <Icon name="close" size={11} strokeWidth={2.2} />
          </button>
        </span>
      ))}
      <input
        id={inputId}
        type="text"
        className="danmaku-keyword-add"
        value={draft}
        placeholder={placeholder}
        aria-label={ariaLabel}
        maxLength={120}
        onChange={(e) => setDraft(e.target.value)}
        onKeyDown={handleKeyDown}
        onBlur={addDraft}
      />
    </div>
  );
}
