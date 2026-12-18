import { useId, useRef, type ReactNode } from 'react';
import { Icon } from '../../components/Icons';
import {
  cleanDanmakuKeywords, DANMAKU_AREAS, DANMAKU_DENSITIES, DANMAKU_FONT_SIZES, DANMAKU_KEYWORD_LIMIT,
  DANMAKU_OPACITIES, DANMAKU_SPEEDS, DEFAULT_DANMAKU_APPEARANCE, type DanmakuAppearance,
} from '../../lib/danmaku/appearance.ts';
import type { DanmakuTarget } from '../../lib/danmaku/source.ts';
import type { useDanmaku } from './useDanmaku.ts';

type Danmaku = ReturnType<typeof useDanmaku>;
const DENSITY_LABELS = { low: '疏', normal: '适中', high: '密' } as const;
const DANMAKU_PRIVACY_NOTICE = '开启后，浏览器会向外部弹幕服务发送片名及可用的剧集信息。';

function Choice<T extends string | number>({ label, value, options, format, onChange }: {
  label: string;
  value: T;
  options: readonly T[];
  format: (choice: T) => string;
  onChange: (choice: T) => void;
}) {
  return (
    <label className="danmaku-choice">
      <span>{label}</span>
      <span className="danmaku-select">
        <select value={value} onChange={(event) => onChange(options[event.currentTarget.selectedIndex]!)}>
          {options.map((choice) => <option key={choice} value={choice}>{format(choice)}</option>)}
        </select>
        <Icon name="chevronRight" size={12} />
      </span>
    </label>
  );
}

function DanmakuDisclosure({ title, summary, children }: { title: string; summary?: string; children: ReactNode }) {
  return (
    <details className="danmaku-disclosure">
      <summary aria-label={title}>
        <span>{title}</span>
        {summary && <span className="danmaku-disclosure__value" aria-hidden="true">{summary}</span>}
        <Icon name="chevronRight" size={14} />
      </summary>
      <div className="danmaku-disclosure__content">{children}</div>
    </details>
  );
}

export function DanmakuControls({
  danmaku, target, metadataError, open, onOpen, onRetryMetadata, offsetSec, onOffset, appearance, onAppearance,
}: {
  danmaku: Danmaku;
  target: DanmakuTarget | null;
  metadataError: boolean;
  open: boolean;
  onOpen: (open: boolean) => void;
  onRetryMetadata: () => void;
  offsetSec: number;
  onOffset: (seconds: number) => void;
  appearance: DanmakuAppearance;
  onAppearance: (appearance: DanmakuAppearance) => void;
}) {
  const panelId = useId();
  const trigger = useRef<HTMLButtonElement>(null);
  const keywordInput = useRef<HTMLTextAreaElement>(null);
  const { enabled, setEnabled, status, candidates, selected, comments, select, search, retry } = danmaku;
  const message = !target ? (metadataError ? '无法读取剧集信息。' : '正在读取媒体信息…') : {
    idle: '',
    searching: '正在查找弹幕…',
    matching: '请选择匹配的片名和集数。',
    loading: '正在载入弹幕…',
    ready: `已载入 ${comments.length.toLocaleString('zh-CN')} 条弹幕`,
    empty: selected ? '该片源暂无弹幕。' : '未找到匹配，可尝试手动搜索。',
    error: '暂时无法载入弹幕。',
  }[status];
  const keywordCount = appearance.blockedKeywords ? appearance.blockedKeywords.split('\n').length : 0;
  const close = () => {
    onOpen(false);
    trigger.current?.focus();
  };
  const update = <K extends keyof DanmakuAppearance,>(key: K, value: DanmakuAppearance[K]) => onAppearance({ ...appearance, [key]: value });
  return (
    <div className="danmaku-controls" onKeyDown={(event) => {
      if (!open) return;
      if (event.key === 'Escape') {
        event.preventDefault();
        close();
      }
      event.stopPropagation();
    }}>
      <button
        type="button"
        ref={trigger}
        className={`player-pill${enabled ? ' is-active' : ''}`}
        aria-expanded={open}
        aria-controls={open ? panelId : undefined}
        onClick={() => onOpen(!open)}
      >弹幕</button>
      {open && (
        <section id={panelId} className="danmaku-panel" aria-labelledby={`${panelId}-title`}>
          <header className="danmaku-panel__header">
            <h2 id={`${panelId}-title`}>弹幕设置</h2>
            <button type="button" className="danmaku-icon-button" aria-label="关闭弹幕设置" onClick={close}><Icon name="close" size={16} /></button>
          </header>
          <div className="danmaku-panel__body">
            <div className="danmaku-consent">
              <label className="danmaku-switch">
                <span>显示弹幕</span>
                <input type="checkbox" role="switch" checked={enabled} onChange={(event) => setEnabled(event.currentTarget.checked)} aria-describedby={`${panelId}-privacy`} />
                <span className="danmaku-switch__track" aria-hidden="true" />
              </label>
              <p id={`${panelId}-privacy`} className="danmaku-hint">{DANMAKU_PRIVACY_NOTICE}</p>
            </div>
            {enabled && (
              <div className="danmaku-source">
                <div className="danmaku-source__status">
                  <p role="status" data-status={status}>{message}</p>
                  {(metadataError || status === 'error') && (
                    <button type="button" className="danmaku-action" onClick={metadataError ? onRetryMetadata : retry}>重试</button>
                  )}
                </div>
                {candidates.length > 0 && (
                  <label className="danmaku-choice danmaku-source__match">
                    <span>匹配片源</span>
                    <span className="danmaku-select">
                      <select value={selected?.episodeId ?? ''} onChange={(event) => select(Number(event.currentTarget.value))}>
                        <option value="" disabled>请选择</option>
                        {candidates.map((candidate) => (
                          <option key={candidate.episodeId} value={candidate.episodeId}>{candidate.animeTitle} · {candidate.episodeTitle}</option>
                        ))}
                      </select>
                      <Icon name="chevronRight" size={12} />
                    </span>
                  </label>
                )}
                {status === 'ready' && (
                  <div className="danmaku-offset" role="group" aria-label="弹幕时间偏移">
                    <span>时间偏移 <output>{offsetSec > 0 ? '+' : ''}{offsetSec} 秒</output></span>
                    <button type="button" className="danmaku-action" disabled={offsetSec <= -120} onClick={() => onOffset(offsetSec - 0.5)}>−0.5 秒</button>
                    <button type="button" className="danmaku-action" disabled={offsetSec >= 120} onClick={() => onOffset(offsetSec + 0.5)}>+0.5 秒</button>
                    <button type="button" className="danmaku-action" disabled={offsetSec === 0} onClick={() => onOffset(0)}>归零</button>
                  </div>
                )}
                {target && (
                  <DanmakuDisclosure title="手动搜索">
                    <form key={target.key} className="danmaku-search" onSubmit={(event) => {
                      event.preventDefault();
                      const fields = new FormData(event.currentTarget);
                      const episode = fields.get('episode');
                      search(String(fields.get('title') ?? ''), episode ? Number(episode) : undefined);
                    }}>
                      <label className="danmaku-input">片名<input name="title" type="search" defaultValue={target.title} required maxLength={180} /></label>
                      {target.kind === 'episode' && <label className="danmaku-input danmaku-search__episode">集数<input name="episode" type="number" min="1" step="1" defaultValue={target.episodeNumber} /></label>}
                      <button type="submit" className="danmaku-action danmaku-action--accent">搜索</button>
                    </form>
                  </DanmakuDisclosure>
                )}
              </div>
            )}
            <div className="danmaku-settings" role="group" aria-label="弹幕外观">
              <div className="danmaku-settings__heading">
                <h3>外观</h3>
                <button type="button" className="danmaku-reset" onClick={() => {
                  if (keywordInput.current) keywordInput.current.value = '';
                  onAppearance({ ...DEFAULT_DANMAKU_APPEARANCE });
                }}>恢复默认</button>
              </div>
              <div className="danmaku-settings__choices">
                <Choice label="显示范围" value={appearance.area} options={DANMAKU_AREAS} format={(v) => `${v}%`} onChange={(v) => update('area', v)} />
                <Choice label="滚动速度" value={appearance.speed} options={DANMAKU_SPEEDS} format={(v) => `${v}×`} onChange={(v) => update('speed', v)} />
                <Choice label="不透明度" value={appearance.opacity} options={DANMAKU_OPACITIES} format={(v) => `${v}%`} onChange={(v) => update('opacity', v)} />
                <Choice label="字号" value={appearance.fontSize} options={DANMAKU_FONT_SIZES} format={(v) => `${v * 100}%`} onChange={(v) => update('fontSize', v)} />
                <Choice label="密度" value={appearance.density} options={DANMAKU_DENSITIES} format={(v) => DENSITY_LABELS[v]} onChange={(v) => update('density', v)} />
              </div>
              <div className="danmaku-modes" role="group" aria-label="弹幕类型">
                {([
                  ['showScrolling', '滚动'], ['showTop', '顶部'], ['showBottom', '底部'],
                ] as const).map(([key, label]) => (
                  <label key={key} className="danmaku-mode">
                    <input type="checkbox" checked={appearance[key]} onChange={(event) => update(key, event.currentTarget.checked)} />
                    <span>{label}</span>
                  </label>
                ))}
              </div>
            </div>
            <DanmakuDisclosure title="关键词屏蔽" summary={keywordCount ? `${keywordCount} 条` : undefined}>
              <form className="danmaku-keywords" onSubmit={(event) => {
                event.preventDefault();
                const field = keywordInput.current;
                if (!field) return;
                const blockedKeywords = cleanDanmakuKeywords(field.value);
                field.value = blockedKeywords;
                update('blockedKeywords', blockedKeywords);
              }}>
                <textarea ref={keywordInput} rows={2} maxLength={DANMAKU_KEYWORD_LIMIT} defaultValue={appearance.blockedKeywords} aria-label="屏蔽关键词" aria-describedby={`${panelId}-keyword-hint`} />
                <div className="danmaku-keywords__footer">
                  <p id={`${panelId}-keyword-hint`} className="danmaku-hint">每行一个词，匹配时不区分大小写。</p>
                  <button type="submit" className="danmaku-action danmaku-action--accent">应用</button>
                </div>
              </form>
            </DanmakuDisclosure>
          </div>
        </section>
      )}
    </div>
  );
}
