import { useId, useRef, type ReactNode } from 'react';
import { useModalFocusTrap } from '@goby/shared/modalFocusTrap';
import { Icon } from '../../components/Icons';
import {
  cleanDanmakuKeywords, DANMAKU_AREAS, DANMAKU_DENSITIES, DANMAKU_FONT_SIZES, DANMAKU_KEYWORD_LIMIT,
  DANMAKU_OPACITIES, DANMAKU_SPEEDS, DEFAULT_DANMAKU_APPEARANCE, type DanmakuAppearance,
} from '../../lib/danmaku/appearance.ts';
import type { DanmakuTarget } from '../../lib/danmaku/source.ts';
import { blurOnPointerClick } from './types.ts';
import type { useDanmaku } from './useDanmaku.ts';

type Danmaku = ReturnType<typeof useDanmaku>;
const DENSITY_LABELS = { low: '疏', normal: '适中', high: '密' } as const;
const DANMAKU_PRIVACY_NOTICE = '开启后，浏览器会向外部弹幕服务发送片名及可用的剧集信息';

function SegmentedRow<T extends string | number>({
  label,
  value,
  options,
  format,
  onChange,
}: {
  label: string;
  value: T;
  options: readonly T[];
  format: (choice: T) => string;
  onChange: (choice: T) => void;
}) {
  return (
    <div className="danmaku-row" role="group" aria-label={label}>
      <span className="danmaku-row__label">{label}</span>
      <div className="danmaku-segmented">
        {options.map((choice) => {
          const active = choice === value;
          return (
            <button
              key={String(choice)}
              type="button"
              className={`danmaku-segmented__btn ${active ? 'is-active' : ''}`}
              aria-pressed={active}
              onClick={(e) => {
                blurOnPointerClick(e);
                onChange(choice);
              }}
            >
              {format(choice)}
            </button>
          );
        })}
      </div>
    </div>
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

export function DanmakuTrigger({
  enabled,
  open,
  onToggle,
}: {
  enabled: boolean;
  open: boolean;
  onToggle: () => void;
}) {
  return (
    <button
      type="button"
      className={`player-pill player-desktop ${enabled ? 'is-selected' : ''} ${open ? 'is-open' : ''}`}
      data-testid="danmaku-trigger-btn"
      title="弹幕（D）"
      aria-label="弹幕"
      aria-expanded={open}
      onClick={(e) => {
        blurOnPointerClick(e);
        onToggle();
      }}
    >
      <Icon name="danmaku" size={22} />
      <span className="player-control-label">弹幕</span>
    </button>
  );
}

export function DanmakuPanel({
  danmaku,
  target,
  metadataError,
  onClose,
  onRetryMetadata,
  onOptIn,
  offsetSec,
  onOffset,
  appearance,
  onAppearance,
}: {
  danmaku: Danmaku;
  target: DanmakuTarget | null;
  metadataError: boolean;
  onClose: () => void;
  onRetryMetadata: () => void;
  onOptIn: () => void;
  offsetSec: number;
  onOffset: (seconds: number) => void;
  appearance: DanmakuAppearance;
  onAppearance: (appearance: DanmakuAppearance) => void;
}) {
  const panelId = useId();
  const panelRef = useRef<HTMLElement>(null);
  const keywordInput = useRef<HTMLTextAreaElement>(null);
  const { enabled, setEnabled, status, candidates, selected, comments, select, search, retry } = danmaku;

  useModalFocusTrap({ active: true, containerRef: panelRef });

  const message = !target
    ? (metadataError ? '无法读取剧集信息' : '正在读取媒体信息…')
    : {
        idle: '',
        searching: '正在查找弹幕…',
        matching: '请选择匹配的片源',
        loading: '正在载入弹幕…',
        ready: `已载入 ${comments.length.toLocaleString('zh-CN')} 条`,
        empty: selected ? '暂无弹幕' : '未找到匹配，可手动搜索',
        error: '无法载入弹幕',
      }[status];

  const keywordCount = appearance.blockedKeywords ? appearance.blockedKeywords.split('\n').length : 0;
  const speedIdx = Math.max(0, DANMAKU_SPEEDS.indexOf(appearance.speed));

  const update = <K extends keyof DanmakuAppearance>(key: K, value: DanmakuAppearance[K]) =>
    onAppearance({ ...appearance, [key]: value });

  return (
    <section
      ref={panelRef}
      tabIndex={-1}
      id={panelId}
      className="player-panel danmaku-panel"
      role="dialog"
      aria-modal="true"
      aria-labelledby={`${panelId}-title`}
      data-testid="danmaku-panel"
      onClick={(e) => e.stopPropagation()}
      onPointerDown={(e) => e.stopPropagation()}
    >
      <div className="player-panel-heading">
        <span id={`${panelId}-title`}>弹幕</span>
        <button
          type="button"
          className="player-icon"
          aria-label="关闭弹幕设置"
          title="关闭"
          onClick={(e) => {
            blurOnPointerClick(e);
            onClose();
          }}
        >
          <Icon name="close" size={14} />
        </button>
      </div>

      <div className="danmaku-panel__body">
        <div className="danmaku-consent">
          <label className="danmaku-switch">
            <span>显示弹幕</span>
            <input
              type="checkbox"
              role="switch"
              checked={enabled}
              onChange={(event) => {
                const next = event.currentTarget.checked;
                if (next) onOptIn();
                setEnabled(next);
              }}
              aria-describedby={!enabled ? `${panelId}-privacy` : undefined}
            />
            <span className="danmaku-switch__track" aria-hidden="true" />
          </label>
          {!enabled && (
            <p id={`${panelId}-privacy`} className="danmaku-hint">
              {DANMAKU_PRIVACY_NOTICE}
            </p>
          )}
        </div>

        {enabled && (
          <div className="danmaku-source">
            <div className="danmaku-source__status">
              <p role="status" data-status={status}>{message}</p>
              {(metadataError || status === 'error') && (
                <button
                  type="button"
                  className="danmaku-pill-btn"
                  onClick={metadataError ? onRetryMetadata : retry}
                >
                  重试
                </button>
              )}
            </div>

            {candidates.length > 0 && (
              <div className="danmaku-candidates" role="listbox" aria-label="匹配片源">
                {candidates.map((candidate) => {
                  const isSelected = selected?.episodeId === candidate.episodeId;
                  return (
                    <button
                      key={candidate.episodeId}
                      type="button"
                      className="player-option danmaku-candidate"
                      role="option"
                      aria-selected={isSelected}
                      onClick={(e) => {
                        blurOnPointerClick(e);
                        select(candidate.episodeId);
                      }}
                    >
                      <span>
                        {candidate.animeTitle}
                        {candidate.episodeTitle && <small>{candidate.episodeTitle}</small>}
                      </span>
                      {isSelected && <Icon name="check" size={18} />}
                    </button>
                  );
                })}
              </div>
            )}

            {status === 'ready' && (
              <div className="danmaku-offset" role="group" aria-label="弹幕时间偏移">
                <span className="danmaku-row__label">
                  时间偏移 <output>{offsetSec > 0 ? '+' : ''}{offsetSec} 秒</output>
                </span>
                <div className="danmaku-offset__actions">
                  <button
                    type="button"
                    className="danmaku-pill-btn"
                    disabled={offsetSec <= -120}
                    onClick={() => onOffset(offsetSec - 0.5)}
                  >
                    −0.5
                  </button>
                  <button
                    type="button"
                    className="danmaku-pill-btn"
                    disabled={offsetSec === 0}
                    onClick={() => onOffset(0)}
                  >
                    归零
                  </button>
                  <button
                    type="button"
                    className="danmaku-pill-btn"
                    disabled={offsetSec >= 120}
                    onClick={() => onOffset(offsetSec + 0.5)}
                  >
                    +0.5
                  </button>
                </div>
              </div>
            )}

            {target && (
              <DanmakuDisclosure title="手动搜索">
                <form
                  key={target.key}
                  className="danmaku-search"
                  onSubmit={(event) => {
                    event.preventDefault();
                    const fields = new FormData(event.currentTarget);
                    const episode = fields.get('episode');
                    search(String(fields.get('title') ?? ''), episode ? Number(episode) : undefined);
                  }}
                >
                  <label className="danmaku-input">
                    片名
                    <input name="title" type="search" defaultValue={target.title} required maxLength={180} />
                  </label>
                  {target.kind === 'episode' && (
                    <label className="danmaku-input danmaku-search__episode">
                      集数
                      <input name="episode" type="number" min="1" step="1" defaultValue={target.episodeNumber} />
                    </label>
                  )}
                  <button type="submit" className="danmaku-primary-btn">搜索</button>
                </form>
              </DanmakuDisclosure>
            )}
          </div>
        )}

        <div className="danmaku-settings" role="group" aria-label="弹幕外观">
          <div className="danmaku-settings__heading">
            <h3>外观</h3>
            <button
              type="button"
              className="danmaku-reset"
              onClick={() => {
                if (keywordInput.current) keywordInput.current.value = '';
                onAppearance({ ...DEFAULT_DANMAKU_APPEARANCE });
              }}
            >
              恢复默认
            </button>
          </div>

          <SegmentedRow
            label="显示范围"
            value={appearance.area}
            options={DANMAKU_AREAS}
            format={(v) => `${v}%`}
            onChange={(v) => update('area', v)}
          />
          <SegmentedRow
            label="密度"
            value={appearance.density}
            options={DANMAKU_DENSITIES}
            format={(v) => DENSITY_LABELS[v]}
            onChange={(v) => update('density', v)}
          />
          <SegmentedRow
            label="字号"
            value={appearance.fontSize}
            options={DANMAKU_FONT_SIZES}
            format={(v) => `${Math.round(v * 100)}%`}
            onChange={(v) => update('fontSize', v)}
          />
          <SegmentedRow
            label="不透明度"
            value={appearance.opacity}
            options={DANMAKU_OPACITIES}
            format={(v) => `${v}%`}
            onChange={(v) => update('opacity', v)}
          />

          <div className="danmaku-row" role="group" aria-label="滚动速度">
            <span className="danmaku-row__label">滚动速度</span>
            <div className="danmaku-stepper">
              <button
                type="button"
                className="danmaku-stepper__btn"
                aria-label="减慢弹幕速度"
                disabled={speedIdx <= 0}
                onClick={(e) => {
                  blurOnPointerClick(e);
                  if (speedIdx > 0) update('speed', DANMAKU_SPEEDS[speedIdx - 1]!);
                }}
              >
                −
              </button>
              <span className="danmaku-stepper__value">{appearance.speed}×</span>
              <button
                type="button"
                className="danmaku-stepper__btn"
                aria-label="加快弹幕速度"
                disabled={speedIdx >= DANMAKU_SPEEDS.length - 1}
                onClick={(e) => {
                  blurOnPointerClick(e);
                  if (speedIdx < DANMAKU_SPEEDS.length - 1) update('speed', DANMAKU_SPEEDS[speedIdx + 1]!);
                }}
              >
                +
              </button>
            </div>
          </div>

          <div className="danmaku-modes" role="group" aria-label="弹幕类型">
            {([
              ['showScrolling', '滚动'],
              ['showTop', '顶部'],
              ['showBottom', '底部'],
            ] as const).map(([key, label]) => (
              <label key={key} className="danmaku-mode">
                <input
                  type="checkbox"
                  checked={appearance[key]}
                  onChange={(event) => update(key, event.currentTarget.checked)}
                />
                <span>{label}</span>
              </label>
            ))}
          </div>
        </div>

        <DanmakuDisclosure title="关键词屏蔽" summary={keywordCount ? `${keywordCount} 条` : undefined}>
          <form
            className="danmaku-keywords"
            onSubmit={(event) => {
              event.preventDefault();
              const field = keywordInput.current;
              if (!field) return;
              const blockedKeywords = cleanDanmakuKeywords(field.value);
              field.value = blockedKeywords;
              update('blockedKeywords', blockedKeywords);
            }}
          >
            <textarea
              ref={keywordInput}
              rows={2}
              maxLength={DANMAKU_KEYWORD_LIMIT}
              defaultValue={appearance.blockedKeywords}
              aria-label="屏蔽关键词"
              aria-describedby={`${panelId}-keyword-hint`}
            />
            <div className="danmaku-keywords__footer">
              <p id={`${panelId}-keyword-hint`} className="danmaku-hint">每行一个词，不区分大小写</p>
              <button type="submit" className="danmaku-primary-btn">应用</button>
            </div>
          </form>
        </DanmakuDisclosure>
      </div>
    </section>
  );
}
