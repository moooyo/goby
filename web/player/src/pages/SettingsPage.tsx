import { useCallback, useEffect, useMemo, useRef, useState, type CSSProperties, type FormEvent } from 'react';
import { api, type ItemSummary, type PlayerAuthSession, type UserSessionItem } from '../lib/api.ts';
import {
  DEFAULT_LOCAL_PLAYBACK_PREFS,
  DEFAULT_USER_PREFS,
  loadLocalPlaybackPrefs,
  normalizeDisplayLanguageCode,
  parseUserPrefs,
  saveLocalPlaybackPrefs,
  toUiPrefsPatch,
  type SubtitleStyle,
  type UserPlaybackPrefs,
} from '../lib/preferences.ts';
import {
  DANMAKU_AREAS,
  DANMAKU_DENSITIES,
  DANMAKU_DENSITY_LABELS,
  DANMAKU_FONT_SIZE_LABELS,
  DANMAKU_FONT_SIZES,
  DANMAKU_OPACITIES,
  DANMAKU_SPEEDS,
  loadDanmakuAppearance,
  loadDanmakuAutoEnable,
  parseDanmakuKeywordList,
  saveDanmakuAppearance,
  saveDanmakuAutoEnable,
  type DanmakuAppearance,
} from '../lib/danmaku/appearance.ts';
import { loadAmbientLightEnabled, saveAmbientLightEnabled } from '../lib/ambientLight.ts';
import { DanmakuKeywordTags } from '../components/DanmakuKeywordTags.tsx';
import { effectiveDownloads } from '../lib/downloadMeter.ts';
import {
  availableExternalPlayers,
  externalPlaybackPlatform,
  readExternalPlayer,
  setExternalPlayer,
  type ExternalPlayerId,
} from '../lib/externalPlayback.ts';
import { setBackgroundMotion, useBackgroundMotion } from '../lib/backgroundMotion.ts';
import {
  backgroundSource,
  heroRotation,
  stagePreviewLabels,
  stagePreviewPriority,
  type StagePreviewKind,
} from '../lib/stagePreferences.ts';
import { Icon } from '../components/Icons';
import { PasskeySection } from './PasskeySection';
import { RecentViewing } from './RecentViewing';
import { ViewingStatistics } from './ViewingStatistics';
import './settings-profile.css';

interface SettingsPageProps {
  session: PlayerAuthSession;
  onOpenRecentItem: (item: ItemSummary, series?: ItemSummary) => void;
  onPlayRecentItem: (item: ItemSummary) => void;
  onBack?: () => void;
  onNotify: (message: string) => void;
  onLogout: () => void | Promise<void>;
  onSwitchUser?: () => void | Promise<void>;
}

interface SegmentOption<T extends string | number> {
  readonly value: T;
  readonly label: string;
  readonly disabled?: boolean;
}

function SegmentedControl<T extends string | number>({
  label,
  options,
  value,
  onChange,
}: {
  label: string;
  options: readonly SegmentOption<T>[];
  value: T;
  onChange: (next: T) => void;
}) {
  return (
    <div className="settings-segments" role="group" aria-label={label}>
      {options.map((opt) => {
        const active = opt.value === value;
        return (
          <button
            key={String(opt.value)}
            type="button"
            className={active ? 'is-active' : undefined}
            aria-pressed={active}
            disabled={opt.disabled}
            onClick={() => {
              if (!active) onChange(opt.value);
            }}
          >
            {opt.label}
          </button>
        );
      })}
    </div>
  );
}

function SwitchRow({
  label,
  description,
  checked,
  onToggle,
}: {
  label: string;
  description?: string;
  checked: boolean;
  onToggle: (next: boolean) => void;
}) {
  return (
    <button
      type="button"
      className="settings-row settings-toggle-row"
      role="switch"
      aria-checked={checked}
      onClick={() => onToggle(!checked)}
    >
      <span className="settings-row-label">
        <span>{label}</span>
        {description && <span className="settings-row-description">{description}</span>}
      </span>
      <span className={`settings-switch${checked ? ' is-on' : ''}`} aria-hidden="true">
        <i />
      </span>
    </button>
  );
}

const PLATFORM_LABELS: Readonly<Record<ReturnType<typeof externalPlaybackPlatform>, string>> = {
  mac: 'macOS',
  windows: 'Windows',
  linux: 'Linux',
  ios: 'iOS',
  android: 'Android',
};

const QUALITY_OPTIONS: readonly SegmentOption<string>[] = [
  { value: 'auto', label: '原画' },
  { value: 'rung:1080p-8m', label: '1080p' },
  { value: 'rung:720p-3m', label: '720p' },
  { value: 'rung:480p-1500k', label: '480p' },
];

const AUDIO_BASE_OPTIONS: readonly SegmentOption<string>[] = [
  { value: '', label: '原声' },
  { value: 'zho', label: '国语' },
  { value: 'eng', label: '英文' },
  { value: 'jpn', label: '日语' },
];

const SUBTITLE_BASE_OPTIONS: readonly SegmentOption<string>[] = [
  { value: '', label: '自动' },
  { value: 'off', label: '关闭' },
  { value: 'zho', label: '简体' },
  { value: 'zh-tw', label: '繁体' },
  { value: 'eng', label: '英文' },
  { value: 'jpn', label: '日语' },
];

const EXTRA_LANGUAGE_LABELS: Readonly<Record<string, string>> = {
  eng: '英文',
  zho: '中文',
  'zh-tw': '繁体',
  jpn: '日语',
  kor: '韩语',
  spa: '西班牙语',
  fra: '法语',
  deu: '德语',
};

const PLAYBACK_TOGGLES = [
  { key: 'auto_play_next', label: '自动播放下一集' },
  { key: 'auto_skip_intro', label: '自动跳过片头' },
  { key: 'auto_skip_credits', label: '自动跳过片尾' },
] as const;

const SUBTITLE_SIZE_OPTIONS: readonly SegmentOption<number>[] = [
  { value: 0.82, label: '小' },
  { value: 1, label: '标准' },
  { value: 1.2, label: '大' },
  { value: 1.42, label: '特大' },
];

const SUBTITLE_STYLE_OPTIONS: readonly SegmentOption<SubtitleStyle>[] = [
  { value: 'shadow', label: '阴影' },
  { value: 'outline', label: '描边' },
  { value: 'background', label: '底框' },
];

const STILL_SOURCE_OPTIONS: readonly SegmentOption<'backdrop' | 'poster'>[] = [
  { value: 'backdrop', label: '优先剧照' },
  { value: 'poster', label: '优先海报' },
];

const PLAYER_BADGES: Readonly<Record<Exclude<ExternalPlayerId, 'manual'>, { bg: string; glyph: string }>> = {
  vlc: { bg: '#e8730c', glyph: 'V' },
  iina: { bg: '#5552d6', glyph: 'I' },
  infuse: { bg: '#e0560f', glyph: 'In' },
  potplayer: { bg: '#d49b1a', glyph: 'P' },
  mpv: { bg: '#6b3fa0', glyph: 'm' },
  mx: { bg: '#2674d8', glyph: 'MX' },
  dandanplay: { bg: '#0a8aa8', glyph: '弹' },
};

function nearestSubtitleSize(scale: number): number {
  let best = SUBTITLE_SIZE_OPTIONS[1]!.value;
  let bestDiff = Math.abs(scale - best);
  for (const opt of SUBTITLE_SIZE_OPTIONS) {
    const diff = Math.abs(scale - opt.value);
    if (diff < bestDiff) {
      best = opt.value;
      bestDiff = diff;
    }
  }
  return best;
}

function withCustomLanguageOption(
  base: readonly SegmentOption<string>[],
  current: string,
): readonly SegmentOption<string>[] {
  const normalized = normalizeDisplayLanguageCode(current);
  if (!normalized || base.some((opt) => opt.value === normalized)) return base;
  return [...base, { value: normalized, label: EXTRA_LANGUAGE_LABELS[normalized] ?? normalized }];
}

function formatRelativeSessionTime(iso: string): string {
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return iso;
  const now = new Date();
  const diffMs = now.getTime() - date.getTime();
  if (diffMs < 2 * 60_000) return '刚刚';
  if (diffMs < 60 * 60_000) return `${Math.floor(diffMs / 60_000)} 分钟前`;
  const hh = String(date.getHours()).padStart(2, '0');
  const mm = String(date.getMinutes()).padStart(2, '0');
  const startOfToday = new Date(now.getFullYear(), now.getMonth(), now.getDate()).getTime();
  const startOfDate = new Date(date.getFullYear(), date.getMonth(), date.getDate()).getTime();
  const dayDiff = Math.round((startOfToday - startOfDate) / 86_400_000);
  if (dayDiff === 0) return `今天 ${hh}:${mm}`;
  if (dayDiff === 1) return `昨天 ${hh}:${mm}`;
  const month = date.getMonth() + 1;
  const day = date.getDate();
  if (date.getFullYear() === now.getFullYear()) {
    return `${month} 月 ${day} 日`;
  }
  return `${date.getFullYear()} 年 ${month} 月 ${day} 日`;
}

const PREVIEW_SCROLL_SAMPLES: readonly { text: string; color: string; lane: number; offsetPct: number }[] = [
  { text: '这个镜头好美', color: '#ffffff', lane: 0, offsetPct: 12 },
  { text: '第二季终于来了！', color: '#8ee6ff', lane: 0, offsetPct: 62 },
  { text: '配乐绝了', color: '#ffffff', lane: 1, offsetPct: 36 },
  { text: '细思极恐', color: '#fde24f', lane: 2, offsetPct: 18 },
  { text: '前方高能', color: '#ff9a8b', lane: 2, offsetPct: 70 },
  { text: '二刷发现好多细节', color: '#ffffff', lane: 3, offsetPct: 48 },
  { text: '空镜好治愈', color: '#b9f27c', lane: 4, offsetPct: 24 },
  { text: '原来是这样', color: '#ffffff', lane: 5, offsetPct: 54 },
];

function DanmakuAppearanceSection() {
  const [appearance, setAppearance] = useState<DanmakuAppearance>(() => loadDanmakuAppearance());
  const [autoEnable, setAutoEnable] = useState<boolean>(() => loadDanmakuAutoEnable());

  function updateAppearance(patch: Partial<DanmakuAppearance>) {
    setAppearance((prev) => {
      const next = { ...prev, ...patch };
      saveDanmakuAppearance(next);
      return next;
    });
  }

  function handleToggleAutoEnable(next: boolean) {
    setAutoEnable(next);
    saveDanmakuAutoEnable(next);
  }

  const areaOptions = useMemo<readonly SegmentOption<DanmakuAppearance['area']>[]>(
    () => DANMAKU_AREAS.map((v) => ({ value: v, label: `${v}%` })),
    [],
  );
  const speedOptions = useMemo<readonly SegmentOption<DanmakuAppearance['speed']>[]>(
    () => DANMAKU_SPEEDS.map((v) => ({ value: v, label: `${v}×` })),
    [],
  );
  const opacityOptions = useMemo<readonly SegmentOption<DanmakuAppearance['opacity']>[]>(
    () => DANMAKU_OPACITIES.map((v) => ({ value: v, label: `${v}%` })),
    [],
  );
  const fontSizeOptions = useMemo<readonly SegmentOption<DanmakuAppearance['fontSize']>[]>(
    () => DANMAKU_FONT_SIZES.map((v) => ({ value: v, label: DANMAKU_FONT_SIZE_LABELS[v] })),
    [],
  );
  const densityOptions = useMemo<readonly SegmentOption<DanmakuAppearance['density']>[]>(
    () => DANMAKU_DENSITIES.map((v) => ({ value: v, label: DANMAKU_DENSITY_LABELS[v] })),
    [],
  );

  const blockedList = useMemo(
    () => parseDanmakuKeywordList(appearance.blockedKeywords).map((w) => w.toLowerCase()),
    [appearance.blockedKeywords],
  );
  const isBlocked = (text: string) => {
    if (!blockedList.length) return false;
    const lower = text.toLowerCase();
    return blockedList.some((word) => lower.includes(word));
  };

  const previewFontPx = Math.round(18 * appearance.fontSize);
  const previewLineHeightPx = Math.round(previewFontPx * 1.45);
  const maxLanesByDensity = appearance.density === 'low' ? 2 : appearance.density === 'high' ? 6 : 4;
  const maxAreaPx = Math.round((260 * appearance.area) / 100);
  const maxVisibleLanes = Math.max(
    1,
    Math.min(
      maxLanesByDensity,
      Math.floor((maxAreaPx - (appearance.showTop ? previewLineHeightPx : 0)) / previewLineHeightPx),
    ),
  );
  const scrollDurationSec = Math.max(3, 9 / appearance.speed);

  const previewScrollItems = useMemo(() => {
    if (!appearance.showScrolling) return [];
    return PREVIEW_SCROLL_SAMPLES.filter(
      (item) => item.lane < maxVisibleLanes && !isBlocked(item.text),
    );
  }, [appearance.showScrolling, maxVisibleLanes, blockedList]);

  const showPreviewTop = appearance.showTop && !isBlocked('打卡 12.21 · 第二季首播');
  const showPreviewBottom = appearance.showBottom && !isBlocked('这句台词好戳');

  return (
    <section className="settings-section" aria-labelledby="settings-danmaku-title">
      <h2 id="settings-danmaku-title">弹幕</h2>
      <div className="settings-card settings-card--danmaku">
        <div
          className="settings-dm-preview"
          style={
            {
              '--dm-op': String(appearance.opacity / 100),
              '--dm-size': `${previewFontPx}px`,
            } as CSSProperties
          }
          aria-hidden="true"
        >
          <div className="settings-dm-area" style={{ height: `${appearance.area}%` }}>
            <em>显示范围 {appearance.area}%</em>
          </div>
          <div className="settings-dm-layer">
            {showPreviewTop && (
              <span
                className="settings-dm-item is-fixed"
                style={{ top: 8, color: '#fde24f' }}
              >
                打卡 12.21 · 第二季首播
              </span>
            )}
            {previewScrollItems.map((item) => {
              const top = (appearance.showTop ? previewLineHeightPx : 0) + item.lane * previewLineHeightPx + 8;
              const delay = -((item.offsetPct / 100) * scrollDurationSec);
              return (
                <span
                  key={`${item.lane}-${item.text}`}
                  className="settings-dm-item"
                  style={
                    {
                      top,
                      color: item.color,
                      '--d': `${scrollDurationSec.toFixed(2)}s`,
                      '--dl': `${delay.toFixed(2)}s`,
                    } as CSSProperties
                  }
                >
                  {item.text}
                </span>
              );
            })}
            {showPreviewBottom && (
              <span
                className="settings-dm-item is-fixed"
                style={{ bottom: 14, top: 'auto', color: '#8ee6ff' }}
              >
                这句台词好戳
              </span>
            )}
          </div>
        </div>

        <SwitchRow
          label="进入播放时自动开启弹幕"
          description="开启即同意把片名和集数发送到弹弹play 匹配弹幕；只在本机生效"
          checked={autoEnable}
          onToggle={handleToggleAutoEnable}
        />

        <div className="settings-row">
          <span className="settings-row-label">显示范围</span>
          <SegmentedControl
            label="显示范围"
            options={areaOptions}
            value={appearance.area}
            onChange={(area) => updateAppearance({ area })}
          />
        </div>
        <div className="settings-row">
          <span className="settings-row-label">不透明度</span>
          <SegmentedControl
            label="不透明度"
            options={opacityOptions}
            value={appearance.opacity}
            onChange={(opacity) => updateAppearance({ opacity })}
          />
        </div>
        <div className="settings-row">
          <span className="settings-row-label">字号</span>
          <SegmentedControl
            label="弹幕字号"
            options={fontSizeOptions}
            value={appearance.fontSize}
            onChange={(fontSize) => updateAppearance({ fontSize })}
          />
        </div>
        <div className="settings-row">
          <span className="settings-row-label">密度</span>
          <SegmentedControl
            label="弹幕密度"
            options={densityOptions}
            value={appearance.density}
            onChange={(density) => updateAppearance({ density })}
          />
        </div>
        <div className="settings-row">
          <span className="settings-row-label">滚动速度</span>
          <SegmentedControl
            label="滚动速度"
            options={speedOptions}
            value={appearance.speed}
            onChange={(speed) => updateAppearance({ speed })}
          />
        </div>
        <div className="settings-row">
          <span className="settings-row-label">显示的弹幕</span>
          <div className="settings-chips" role="group" aria-label="显示的弹幕">
            <button
              type="button"
              className={appearance.showScrolling ? 'is-active' : undefined}
              aria-pressed={appearance.showScrolling}
              onClick={() => updateAppearance({ showScrolling: !appearance.showScrolling })}
            >
              <i aria-hidden="true">
                {appearance.showScrolling && <Icon name="check" size={11} strokeWidth={3} />}
              </i>
              <span>滚动</span>
            </button>
            <button
              type="button"
              className={appearance.showTop ? 'is-active' : undefined}
              aria-pressed={appearance.showTop}
              onClick={() => updateAppearance({ showTop: !appearance.showTop })}
            >
              <i aria-hidden="true">
                {appearance.showTop && <Icon name="check" size={11} strokeWidth={3} />}
              </i>
              <span>顶部</span>
            </button>
            <button
              type="button"
              className={appearance.showBottom ? 'is-active' : undefined}
              aria-pressed={appearance.showBottom}
              onClick={() => updateAppearance({ showBottom: !appearance.showBottom })}
            >
              <i aria-hidden="true">
                {appearance.showBottom && <Icon name="check" size={11} strokeWidth={3} />}
              </i>
              <span>底部</span>
            </button>
          </div>
        </div>
        <div className="settings-row settings-keywords-row">
          <label className="settings-row-label" htmlFor="settings-danmaku-keywords">
            <span>屏蔽词</span>
            <span className="settings-row-description">只影响本机显示；回车添加</span>
          </label>
          <div className="settings-keywords-editor">
            <DanmakuKeywordTags
              inputId="settings-danmaku-keywords"
              value={appearance.blockedKeywords}
              onChange={(blockedKeywords) => updateAppearance({ blockedKeywords })}
            />
          </div>
        </div>
      </div>
    </section>
  );
}

function InterfaceSettingsSection() {
  const motionEnabled = useBackgroundMotion();
  const rotation = heroRotation.useValue();
  const source = backgroundSource.useValue();
  const priority = stagePreviewPriority.useValue().split(',') as StagePreviewKind[];
  const [priorityStatus, setPriorityStatus] = useState('');
  const [ambientEnabled, setAmbientEnabled] = useState<boolean>(() => loadAmbientLightEnabled());

  function handleToggleAmbient(next: boolean) {
    setAmbientEnabled(next);
    saveAmbientLightEnabled(next);
  }

  function moveSource(index: number, step: number) {
    const next = index + step;
    if (next < 0 || next >= priority.length) return;
    const copy = [...priority];
    const [kind] = copy.splice(index, 1);
    copy.splice(next, 0, kind!);
    stagePreviewPriority.setValue(copy.join(','));
    setPriorityStatus(`${stagePreviewLabels[kind!]}移至第 ${next + 1} 位`);
  }

  return (
    <section className="settings-section" aria-labelledby="settings-interface-title">
      <h2 id="settings-interface-title">界面</h2>
      <div className="settings-card">
        <SwitchRow
          label="首页精选自动轮播"
          checked={rotation}
          onToggle={(next) => heroRotation.setValue(next)}
        />
        <SwitchRow
          label="动态背景"
          checked={motionEnabled}
          onToggle={(next) => setBackgroundMotion(next)}
        />
        <div className="settings-row settings-stage-priority">
          <span className="settings-row-label" id="settings-stage-priority-title">
            背景素材优先级
          </span>
          <ol className="settings-background-order" aria-labelledby="settings-stage-priority-title">
            {priority.map((kind, index) => (
              <li key={kind}>
                <span className="settings-background-position" aria-hidden="true">
                  {index + 1}
                </span>
                <span className="settings-background-name">{stagePreviewLabels[kind]}</span>
                <span className="settings-background-actions">
                  <button
                    type="button"
                    aria-label={`提高${stagePreviewLabels[kind]}优先级`}
                    disabled={index === 0}
                    onClick={() => moveSource(index, -1)}
                  >
                    <Icon name="chevronUp" size={17} />
                  </button>
                  <button
                    type="button"
                    aria-label={`降低${stagePreviewLabels[kind]}优先级`}
                    disabled={index === priority.length - 1}
                    onClick={() => moveSource(index, 1)}
                  >
                    <Icon name="chevronDown" size={17} />
                  </button>
                </span>
              </li>
            ))}
            <li className="settings-background-fallback">
              <span className="settings-background-position" aria-hidden="true">
                {priority.length + 1}
              </span>
              <span className="settings-background-name">剧照</span>
              <span>始终保留</span>
            </li>
          </ol>
          <span className="sr-only" role="status">
            {priorityStatus}
          </span>
        </div>
        <div className="settings-row">
          <span className="settings-row-label">静态背景</span>
          <SegmentedControl
            label="静态背景"
            options={STILL_SOURCE_OPTIONS}
            value={source}
            onChange={(next) => backgroundSource.setValue(next)}
          />
        </div>
        <SwitchRow
          label="播放器环境光"
          description="用画面的颜色填充黑边，画面以外不再是纯黑"
          checked={ambientEnabled}
          onToggle={handleToggleAmbient}
        />
      </div>
    </section>
  );
}

export function SettingsPage({
  session,
  onOpenRecentItem,
  onPlayRecentItem,
  onNotify,
  onLogout,
  onSwitchUser,
}: SettingsPageProps) {
  const initialPrefs = useMemo(
    () => parseUserPrefs(session.user.ui_prefs as Record<string, unknown> | undefined),
    [session.user.ui_prefs],
  );
  const [prefs, setPrefs] = useState<UserPlaybackPrefs>(initialPrefs);
  const prefsRef = useRef<UserPlaybackPrefs>(initialPrefs);
  const lastSavedRef = useRef<UserPlaybackPrefs>(initialPrefs);
  const pendingPatchRef = useRef<Partial<UserPlaybackPrefs>>({});
  const debounceTimerRef = useRef<number | null>(null);
  const saveSeqRef = useRef(0);
  const settledSeqRef = useRef(0);
  const mountedRef = useRef(true);
  const onNotifyRef = useRef(onNotify);
  onNotifyRef.current = onNotify;

  const [qualityCap, setQualityCap] = useState<string>(() => loadLocalPlaybackPrefs().qualityCap);
  const platform = useMemo(() => externalPlaybackPlatform(), []);
  const externalPlayers = useMemo(
    () => availableExternalPlayers(platform).filter(({ id }) => id !== 'manual'),
    [platform],
  );
  const [defaultPlayer, setDefaultPlayer] = useState<ExternalPlayerId>(() => readExternalPlayer(platform));

  const [resetting, setResetting] = useState(false);
  const [signingOut, setSigningOut] = useState(false);
  const [parallelLimit, setParallelLimit] = useState<number | null>(null);

  const [sessions, setSessions] = useState<UserSessionItem[]>([]);
  const [sessionsLoading, setSessionsLoading] = useState(true);
  const [revokingId, setRevokingId] = useState<number | null>(null);

  const [currentPassword, setCurrentPassword] = useState('');
  const [newPassword, setNewPassword] = useState('');
  const [confirmPassword, setConfirmPassword] = useState('');
  const [pwSaving, setPwSaving] = useState(false);
  const [pwError, setPwError] = useState('');
  const pwSavingRef = useRef(false);

  useEffect(() => {
    lastSavedRef.current = initialPrefs;
    const hasPendingEdits =
      debounceTimerRef.current !== null ||
      Object.keys(pendingPatchRef.current).length > 0 ||
      settledSeqRef.current < saveSeqRef.current;
    if (hasPendingEdits) {
      return;
    }
    setPrefs(initialPrefs);
    prefsRef.current = initialPrefs;
  }, [initialPrefs]);

  const ownerUserId = session.user.id;
  const flushPrefsPatch = useCallback(() => {
    const patch = pendingPatchRef.current;
    pendingPatchRef.current = {};
    const activeSession = api.getSession();
    if (
      Object.keys(patch).length === 0 ||
      !activeSession ||
      activeSession.user.id !== ownerUserId
    ) {
      return;
    }

    const seq = ++saveSeqRef.current;
    const optimisticSnapshot = prefsRef.current;
    void api
      .updatePreferences(toUiPrefsPatch(patch))
      .then(() => {
        if (seq > settledSeqRef.current) {
          settledSeqRef.current = seq;
        }
        if (seq === saveSeqRef.current) {
          lastSavedRef.current = optimisticSnapshot;
        }
      })
      .catch((err) => {
        if (seq > settledSeqRef.current) {
          settledSeqRef.current = seq;
        }
        const hasPendingDebounced =
          debounceTimerRef.current !== null ||
          Object.keys(pendingPatchRef.current).length > 0;
        if (mountedRef.current && seq === saveSeqRef.current && !hasPendingDebounced) {
          prefsRef.current = lastSavedRef.current;
          setPrefs(lastSavedRef.current);
        }
        onNotifyRef.current(err instanceof Error ? err.message : '无法保存偏好。');
      });
  }, [ownerUserId]);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      if (debounceTimerRef.current !== null) {
        window.clearTimeout(debounceTimerRef.current);
        debounceTimerRef.current = null;
      }
      flushPrefsPatch();
    };
  }, [flushPrefsPatch]);

  useEffect(() => {
    const controller = new AbortController();
    void api
      .getPlaybackCapabilities(controller.signal)
      .then((caps) => {
        if (!controller.signal.aborted) setParallelLimit(effectiveDownloads(4, caps.parallel_limit));
      })
      .catch(() => {
        if (!controller.signal.aborted) setParallelLimit(1);
      });
    return () => controller.abort();
  }, [session.sessionId]);

  useEffect(() => {
    const controller = new AbortController();
    setSessionsLoading(true);
    api
      .listOwnSessions(controller.signal)
      .then((res) => {
        if (!controller.signal.aborted && mountedRef.current) {
          setSessions(res.sessions ?? []);
        }
      })
      .catch(() => {
        if (!controller.signal.aborted && mountedRef.current) {
          onNotifyRef.current('无法载入已登录设备。');
        }
      })
      .finally(() => {
        if (!controller.signal.aborted && mountedRef.current) {
          setSessionsLoading(false);
        }
      });
    return () => controller.abort();
  }, [session.sessionId]);

  function updatePrefs(patch: Partial<UserPlaybackPrefs>, debounceMs = 0) {
    const next = { ...prefsRef.current, ...patch };
    prefsRef.current = next;
    setPrefs(next);
    pendingPatchRef.current = { ...pendingPatchRef.current, ...patch };

    if (debounceTimerRef.current !== null) {
      window.clearTimeout(debounceTimerRef.current);
      debounceTimerRef.current = null;
    }

    if (debounceMs > 0) {
      debounceTimerRef.current = window.setTimeout(() => {
        debounceTimerRef.current = null;
        flushPrefsPatch();
      }, debounceMs);
    } else {
      flushPrefsPatch();
    }
  }

  function handleQualityChange(nextCap: string) {
    const saved = saveLocalPlaybackPrefs({ qualityCap: nextCap });
    setQualityCap(saved.qualityCap);
  }

  function handlePlayerSelect(id: ExternalPlayerId) {
    setDefaultPlayer(id);
    setExternalPlayer(id);
  }

  async function handleResetPreferences() {
    if (resetting) return;
    if (debounceTimerRef.current !== null) {
      window.clearTimeout(debounceTimerRef.current);
      debounceTimerRef.current = null;
    }
    pendingPatchRef.current = {};

    const previousPrefs = lastSavedRef.current;
    const previousQuality = qualityCap;
    const defaults = { ...DEFAULT_USER_PREFS };

    prefsRef.current = defaults;
    setPrefs(defaults);
    setQualityCap(saveLocalPlaybackPrefs({ qualityCap: DEFAULT_LOCAL_PLAYBACK_PREFS.qualityCap }).qualityCap);

    const seq = ++saveSeqRef.current;
    setResetting(true);
    try {
      await api.updatePreferences(toUiPrefsPatch(defaults));
      if (seq === saveSeqRef.current) {
        lastSavedRef.current = defaults;
      }
      onNotifyRef.current('已恢复默认偏好。');
    } catch (err) {
      if (mountedRef.current && seq === saveSeqRef.current) {
        prefsRef.current = previousPrefs;
        setPrefs(previousPrefs);
        setQualityCap(saveLocalPlaybackPrefs({ qualityCap: previousQuality }).qualityCap);
      }
      onNotifyRef.current(err instanceof Error ? err.message : '无法恢复默认偏好。');
    } finally {
      if (seq > settledSeqRef.current) {
        settledSeqRef.current = seq;
      }
      if (mountedRef.current) {
        setResetting(false);
      }
    }
  }

  async function handleRevokeSession(target: UserSessionItem) {
    if (revokingId !== null) return;
    setRevokingId(target.id);
    try {
      await api.revokeOwnSession(target.id);
      if (mountedRef.current) {
        setSessions((prev) => prev.filter((s) => s.id !== target.id));
      }
      onNotifyRef.current('已让该设备退出登录。');
    } catch (err) {
      onNotifyRef.current(err instanceof Error ? err.message : '无法让该设备退出登录。');
    } finally {
      if (mountedRef.current) {
        setRevokingId(null);
      }
    }
  }

  async function handleChangePassword(event: FormEvent) {
    event.preventDefault();
    if (pwSavingRef.current) return;
    setPwError('');
    if (!currentPassword) {
      setPwError('请输入当前密码。');
      return;
    }
    if (newPassword.length < 8) {
      setPwError('新密码至少需要 8 个字符。');
      return;
    }
    if (newPassword !== confirmPassword) {
      setPwError('两次输入的新密码不一致。');
      return;
    }
    pwSavingRef.current = true;
    setPwSaving(true);
    try {
      await api.changePassword(currentPassword, newPassword);
      if (mountedRef.current) {
        setCurrentPassword('');
        setNewPassword('');
        setConfirmPassword('');
      }
      onNotifyRef.current('密码已更新，其他设备已退出登录。');
    } catch (err) {
      if (err instanceof Error && err.name === 'AbortError') {
        return;
      }
      const msg = err instanceof Error ? err.message : '无法修改密码。';
      if (mountedRef.current) {
        setPwError(msg);
      } else {
        onNotifyRef.current(msg);
      }
    } finally {
      pwSavingRef.current = false;
      if (mountedRef.current) {
        setPwSaving(false);
      }
    }
  }

  async function handleSignOut() {
    if (signingOut) return;
    setSigningOut(true);
    try {
      await onLogout();
    } catch (err) {
      onNotify(err instanceof Error ? err.message : '无法退出登录。');
    } finally {
      setSigningOut(false);
    }
  }

  async function handleSwitchUser() {
    if (signingOut) return;
    setSigningOut(true);
    try {
      await (onSwitchUser ?? onLogout)();
    } catch (err) {
      onNotify(err instanceof Error ? err.message : '无法切换用户。');
    } finally {
      setSigningOut(false);
    }
  }

  const host = typeof window !== 'undefined' ? window.location.host : '';
  const platformLabel = PLATFORM_LABELS[platform];
  const serverMeta = host ? `${host} · ${platformLabel}` : platformLabel;

  const displayAudioLang = normalizeDisplayLanguageCode(prefs.preferred_audio_lang);
  const displaySubLang = normalizeDisplayLanguageCode(prefs.preferred_sub_lang);

  const audioOptions = useMemo(
    () => withCustomLanguageOption(AUDIO_BASE_OPTIONS, displayAudioLang),
    [displayAudioLang],
  );
  const subtitleOptions = useMemo(
    () => withCustomLanguageOption(SUBTITLE_BASE_OPTIONS, displaySubLang),
    [displaySubLang],
  );

  const parallelOptions = useMemo<readonly SegmentOption<number>[]>(() => {
    const cap = parallelLimit ?? 1;
    const locked = parallelLimit === null || parallelLimit === 1;
    const values = [1, 2, 3, 4].filter((n) => n === 1 || n <= Math.max(cap, 3));
    return values.map((n) => ({
      value: n,
      label: n === 1 ? '单段' : `${n} 路`,
      disabled: locked ? n > 1 : n > cap,
    }));
  }, [parallelLimit]);

  const effectiveParallel = effectiveDownloads(prefs.parallel_downloads, parallelLimit ?? 1);
  const parallelStatus = parallelLimit === null
    ? '正在读取服务器策略…'
    : parallelLimit === 1
      ? '服务器仅允许单路缓冲；你的偏好仍会保留。'
      : prefs.parallel_downloads > parallelLimit
        ? `服务器最多允许 ${parallelLimit} 路；已保留你的 ${prefs.parallel_downloads} 路偏好。`
        : null;

  const activeSubtitleSize = nearestSubtitleSize(prefs.subtitle_font_scale);
  const previewLineStyle = {
    '--preview-scale': String(prefs.subtitle_font_scale),
    '--preview-offset': String(prefs.subtitle_bottom_offset),
    '--preview-lightness': `${Math.round(prefs.subtitle_brightness * 100)}%`,
  } as CSSProperties;

  const allowDownload = Boolean(session.user.allow_download);

  return (
    <>
      <div className="settings-bg" aria-hidden="true" />
      <div className="settings-page">
        <header className="settings-profile" aria-label="个人中心">
          <div className="settings-identity">
            <span className="settings-avatar" aria-hidden="true">
              {(Array.from(session.user.username || '用')[0] || '用').toUpperCase()}
            </span>
            <div className="settings-user-copy">
              <h1>{session.user.username}</h1>
              <div className="settings-identity-meta">
                <span className="settings-role">
                  {session.user.role === 'admin' ? '管理员' : '用户'}
                </span>
                <span className="settings-server">
                  <i className="is-online" aria-hidden="true" />
                  {serverMeta}
                </span>
              </div>
            </div>
          </div>
          <ViewingStatistics key={`${session.user.id}:${session.sessionId}`} userId={session.user.id} />
        </header>

        <RecentViewing
          key={`${session.user.id}:${session.sessionId}`}
          userId={session.user.id}
          onOpenItem={onOpenRecentItem}
          onPlayItem={onPlayRecentItem}
        />

        <section className="settings-section" aria-labelledby="settings-playback-title">
          <div className="settings-section-head">
            <h2 id="settings-playback-title">播放</h2>
            <button
              type="button"
              className="settings-text-btn"
              disabled={resetting}
              onClick={() => void handleResetPreferences()}
            >
              {resetting ? '正在恢复…' : '恢复默认'}
            </button>
          </div>
          <div className="settings-card">
            <div className="settings-row">
              <span className="settings-row-label">默认画质</span>
              <SegmentedControl
                label="默认画质"
                options={QUALITY_OPTIONS}
                value={qualityCap}
                onChange={handleQualityChange}
              />
            </div>
            <div className="settings-row">
              <span className="settings-row-label">默认音轨</span>
              <SegmentedControl
                label="默认音轨"
                options={audioOptions}
                value={displayAudioLang}
                onChange={(preferred_audio_lang) => updatePrefs({ preferred_audio_lang })}
              />
            </div>
            <div className="settings-row">
              <span className="settings-row-label">默认字幕</span>
              <SegmentedControl
                label="默认字幕"
                options={subtitleOptions}
                value={displaySubLang}
                onChange={(preferred_sub_lang) => updatePrefs({ preferred_sub_lang })}
              />
            </div>
            <div className="settings-row">
              <span className="settings-row-label">
                <span>并行视频缓冲</span>
                {parallelStatus && (
                  <span className="settings-row-description" role="status">
                    {parallelStatus}
                  </span>
                )}
              </span>
              <SegmentedControl
                label="并行视频缓冲"
                options={parallelOptions}
                value={effectiveParallel}
                onChange={(parallel_downloads) => updatePrefs({ parallel_downloads })}
              />
            </div>
            {PLAYBACK_TOGGLES.map(({ key, label }) => (
              <SwitchRow
                key={key}
                label={label}
                checked={prefs[key]}
                onToggle={(next) => updatePrefs({ [key]: next })}
              />
            ))}
            {allowDownload && (
              <div className="settings-row">
                <span className="settings-row-label">默认播放器</span>
                <div className="settings-players" role="group" aria-label="默认播放器">
                  <button
                    type="button"
                    className={defaultPlayer === 'manual' ? 'is-active' : undefined}
                    aria-pressed={defaultPlayer === 'manual'}
                    onClick={() => handlePlayerSelect('manual')}
                  >
                    <i className="is-builtin" style={{ background: 'var(--accent)' }} aria-hidden="true">
                      G
                    </i>
                    内置播放器
                  </button>
                  {externalPlayers.map(({ id, label }) => {
                    const badge = PLAYER_BADGES[id as Exclude<ExternalPlayerId, 'manual'>];
                    const active = defaultPlayer === id;
                    return (
                      <button
                        key={id}
                        type="button"
                        className={active ? 'is-active' : undefined}
                        aria-pressed={active}
                        onClick={() => handlePlayerSelect(id)}
                      >
                        <i style={{ background: badge.bg }} aria-hidden="true">
                          {badge.glyph}
                        </i>
                        {label}
                      </button>
                    );
                  })}
                </div>
              </div>
            )}
          </div>
        </section>

        <section className="settings-section" aria-labelledby="settings-subtitles-title">
          <h2 id="settings-subtitles-title">字幕外观</h2>
          <div className="settings-card settings-card--subtitles">
            <div className="settings-subtitle-preview">
              <div
                className={`settings-preview-line ${prefs.subtitle_style}`}
                style={previewLineStyle}
              >
                <span>我们得在天亮之前离开这里。</span>
              </div>
            </div>
            <div className="settings-row">
              <span className="settings-row-label">字号</span>
              <SegmentedControl
                label="字幕字号"
                options={SUBTITLE_SIZE_OPTIONS}
                value={activeSubtitleSize}
                onChange={(subtitle_font_scale) => updatePrefs({ subtitle_font_scale })}
              />
            </div>
            <div className="settings-row">
              <span className="settings-row-label">样式</span>
              <SegmentedControl
                label="字幕样式"
                options={SUBTITLE_STYLE_OPTIONS}
                value={prefs.subtitle_style}
                onChange={(subtitle_style) => updatePrefs({ subtitle_style })}
              />
            </div>
            <label className="settings-row">
              <span className="settings-row-label">底部偏移</span>
              <span className="settings-slider">
                <input
                  type="range"
                  aria-label="底部偏移"
                  aria-valuetext={`${Math.round(prefs.subtitle_bottom_offset)}%`}
                  min={0}
                  max={16}
                  step={1}
                  value={prefs.subtitle_bottom_offset}
                  onChange={(event) =>
                    updatePrefs({ subtitle_bottom_offset: Number(event.currentTarget.value) }, 300)
                  }
                />
                <span aria-hidden="true">{`${Math.round(prefs.subtitle_bottom_offset)}%`}</span>
              </span>
            </label>
            <label className="settings-row">
              <span className="settings-row-label">HDR 字幕亮度</span>
              <span className="settings-slider">
                <input
                  type="range"
                  aria-label="HDR 字幕亮度"
                  aria-valuetext={`${Math.round(prefs.subtitle_brightness * 100)}%`}
                  min={0.5}
                  max={1}
                  step={0.05}
                  value={prefs.subtitle_brightness}
                  onChange={(event) =>
                    updatePrefs({ subtitle_brightness: Number(event.currentTarget.value) }, 300)
                  }
                />
                <span aria-hidden="true">{`${Math.round(prefs.subtitle_brightness * 100)}%`}</span>
              </span>
            </label>
          </div>
        </section>

        <DanmakuAppearanceSection />

        <InterfaceSettingsSection />

        <section className="settings-section" aria-labelledby="settings-account-title">
          <h2 id="settings-account-title">账户</h2>
          <div className="settings-account-actions">
            <button type="button" disabled={signingOut} onClick={() => void handleSwitchUser()}>
              <Icon name="switchUser" size={18} />
              切换用户
            </button>
            {session.user.role === 'admin' && (
              <a
                href="/admin/"
                target="_blank"
                rel="noopener noreferrer"
                title="在新标签页打开管理端"
              >
                <Icon name="externalLink" size={18} />
                管理后台
              </a>
            )}
            <button
              type="button"
              className="settings-logout"
              disabled={signingOut}
              onClick={() => void handleSignOut()}
            >
              <Icon name="logout" size={18} />
              {signingOut ? '正在退出…' : '退出登录'}
            </button>
          </div>
        </section>

        <section className="settings-section" aria-labelledby="settings-devices-title">
          <h2 id="settings-devices-title">已登录设备</h2>
          <div className="settings-card">
            {sessionsLoading ? (
              <p className="settings-empty" role="status">
                正在载入设备…
              </p>
            ) : sessions.length === 0 ? (
              <p className="settings-empty">没有已登录的设备</p>
            ) : (
              <ul className="settings-device-list">
                {sessions.map((device) => (
                  <li key={device.id} className="settings-row">
                    <div className="settings-device">
                      <span className="settings-device-icon" aria-hidden="true">
                        <Icon name="monitor" size={19} strokeWidth={1.8} />
                      </span>
                      <div className="settings-device-main">
                        <div className="settings-device-name">
                          <strong>{device.client_name || 'Goby 客户端'}</strong>
                          {device.is_current && <span className="settings-device-badge">当前设备</span>}
                        </div>
                        <div className="settings-device-meta">
                          <span>
                            {device.protocol === 'native'
                              ? '原生客户端'
                              : device.protocol === 'emby'
                                ? 'Emby 客户端'
                                : device.protocol}
                          </span>
                          <span aria-hidden="true">·</span>
                          <span>最近活跃 {formatRelativeSessionTime(device.last_seen_at)}</span>
                        </div>
                      </div>
                    </div>
                    {!device.is_current && (
                      <button
                        type="button"
                        className="settings-pill-btn"
                        disabled={revokingId !== null}
                        onClick={() => void handleRevokeSession(device)}
                      >
                        {revokingId === device.id ? '正在退出…' : '退出此设备'}
                      </button>
                    )}
                  </li>
                ))}
              </ul>
            )}
          </div>
        </section>

        <PasskeySection
          userId={session.user.id}
          defaultDeviceLabel={`${PLATFORM_LABELS[platform]} Passkey`}
          onNotify={onNotify}
        />

        <section className="settings-section" aria-labelledby="settings-password-title">
          <h2 id="settings-password-title">修改密码</h2>
          <div className="settings-card">
            <form onSubmit={handleChangePassword} aria-label="修改密码">
              <label className="settings-row">
                <span className="settings-row-label">当前密码</span>
                <input
                  type="password"
                  className="settings-input"
                  autoComplete="current-password"
                  value={currentPassword}
                  onChange={(event) => setCurrentPassword(event.currentTarget.value)}
                  disabled={pwSaving}
                  required
                />
              </label>
              <label className="settings-row">
                <span className="settings-row-label">新密码</span>
                <input
                  type="password"
                  className="settings-input"
                  autoComplete="new-password"
                  minLength={8}
                  placeholder="至少 8 个字符"
                  value={newPassword}
                  onChange={(event) => setNewPassword(event.currentTarget.value)}
                  disabled={pwSaving}
                  required
                />
              </label>
              <label className="settings-row">
                <span className="settings-row-label">确认新密码</span>
                <input
                  type="password"
                  className="settings-input"
                  autoComplete="new-password"
                  minLength={8}
                  value={confirmPassword}
                  onChange={(event) => setConfirmPassword(event.currentTarget.value)}
                  disabled={pwSaving}
                  required
                />
              </label>
              {pwError && (
                <p className="alert alert--error settings-password-error" role="alert">
                  {pwError}
                </p>
              )}
              <div className="settings-row settings-password-actions">
                <span className="settings-row-description">修改密码后，其他设备将退出登录。</span>
                <button type="submit" className="settings-pill-btn" disabled={pwSaving}>
                  {pwSaving ? '正在修改…' : '修改密码'}
                </button>
              </div>
            </form>
          </div>
        </section>
      </div>
    </>
  );
}
