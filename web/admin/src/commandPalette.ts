import type { ItemSummary, LibrarySummary } from './api/adminClient';
import type { AdminSection, DiagnosticsRouteCategory } from './router';

export type CommandAction =
  | { readonly kind: 'section'; readonly section: AdminSection }
  | { readonly kind: 'diagnostics'; readonly category: DiagnosticsRouteCategory }
  | { readonly kind: 'metadata_item'; readonly itemId: number }
  | { readonly kind: 'scan_library'; readonly libraryId: number; readonly libraryName: string }
  | { readonly kind: 'open_failed_jobs' }
  | { readonly kind: 'toggle_theme' }
  | { readonly kind: 'logout' };

export type CommandPaletteGroup = '页面' | '媒体目录' | '媒体健康' | '快捷操作';

export interface CommandPaletteItem {
  readonly id: string;
  readonly label: string;
  readonly hint: string;
  readonly group: CommandPaletteGroup;
  readonly keywords: readonly string[];
  readonly action: CommandAction;
}

const LIBRARY_KIND_LABELS: Readonly<Record<string, string>> = {
  movie: '电影',
  tv: '剧集',
  music: '音乐',
  mixed: '混合媒体',
};

const ITEM_KIND_LABELS: Readonly<Record<string, string>> = {
  movie: '电影',
  series: '剧集',
  season: '季',
  episode: '单集',
  music: '音乐',
  album: '专辑',
  track: '曲目',
};

export function buildAdminCommands(
  theme: 'dark' | 'light',
  libraries: readonly Pick<LibrarySummary, 'id' | 'name' | 'kind'>[] = [],
): readonly CommandPaletteItem[] {
  const base: CommandPaletteItem[] = [
    {
      id: 'nav:overview',
      label: '概览',
      hint: '服务器运行状态、待处理事项与核心指标',
      group: '页面',
      keywords: [
        'gailan',
        'overview',
        'home',
        'dashboard',
        'server',
        'status',
        'metrics',
        '首页',
        '状态',
        '服务器',
        '监控',
      ],
      action: { kind: 'section', section: 'overview' },
    },
    {
      id: 'nav:libraries',
      label: '媒体库',
      hint: '媒体目录、扫描任务与 Webhook 接入',
      group: '页面',
      keywords: [
        'meitiku',
        'saomiao',
        'library',
        'libraries',
        'scan',
        'ingest',
        'jobs',
        'storage',
        'nas',
        '扫描',
        '目录',
        '存储',
        '任务',
        '计划',
      ],
      action: { kind: 'section', section: 'libraries' },
    },
    {
      id: 'nav:metadata',
      label: '元数据与版本',
      hint: '编辑条目标题、封面海报、在线提供方与版本信息',
      group: '页面',
      keywords: [
        'metadata',
        'tmdb',
        'artwork',
        'poster',
        'nfo',
        'backup',
        'export',
        'providers',
        '元数据',
        '在线提供方',
        '海报',
        '封面',
        '字幕',
        '版本',
      ],
      action: { kind: 'section', section: 'metadata' },
    },
    {
      id: 'nav:diagnostics',
      label: '媒体健康',
      hint: '未匹配条目、缺失文件、探测失败与重复项排查',
      group: '页面',
      keywords: [
        'zhenduan',
        'diagnostics',
        'health',
        'issues',
        'broken',
        '媒体分析',
        '诊断',
        '异常',
        '排查',
        '健康',
      ],
      action: { kind: 'section', section: 'diagnostics' },
    },
    {
      id: 'nav:users',
      label: '用户与权限',
      hint: '账户管理、访问策略、登录设备与会话',
      group: '页面',
      keywords: [
        'yonghu',
        'users',
        'user',
        'rbac',
        'account',
        'devices',
        'sessions',
        'login',
        'password',
        'policy',
        '用户',
        '账户',
        '设备',
        '会话',
        '登录',
        '权限',
        '密码',
      ],
      action: { kind: 'section', section: 'users' },
    },
    {
      id: 'nav:playback',
      label: '播放诊断',
      hint: '实时播放流、转码档位、硬件加速与中断控制',
      group: '页面',
      keywords: [
        'playback',
        'streams',
        'live',
        'watching',
        'remux',
        'transcode',
        'hardware',
        'stop',
        '播放',
        '转码',
        '硬件加速',
        '直连',
        '封装',
      ],
      action: { kind: 'section', section: 'playback' },
    },
    {
      id: 'diag:unmatched',
      label: '媒体健康：未匹配条目',
      hint: '缺少外部元数据 ID 的媒体条目',
      group: '媒体健康',
      keywords: ['unmatched', 'match', 'tmdb', 'identify', '未匹配', '识别', '元数据'],
      action: { kind: 'diagnostics', category: 'unmatched' },
    },
    {
      id: 'diag:missing_files',
      label: '媒体健康：缺失文件',
      hint: '存储路径已不存在或无法读取的媒体文件',
      group: '媒体健康',
      keywords: ['missing', 'deleted', 'offline', 'file', '缺失', '离线', '文件'],
      action: { kind: 'diagnostics', category: 'missing_files' },
    },
    {
      id: 'diag:probe_failed',
      label: '媒体健康：探测失败',
      hint: '媒体流信息解析失败的文件，支持重新探测',
      group: '媒体健康',
      keywords: ['probe', 'failed', 'corrupt', 'reprobe', '探测', '失败', '损坏'],
      action: { kind: 'diagnostics', category: 'probe_failed' },
    },
    {
      id: 'diag:duplicates',
      label: '媒体健康：重复条目',
      hint: '可疑重复电影或剧集分组检查与合并',
      group: '媒体健康',
      keywords: ['duplicate', 'merge', 'version', '重复', '合并', '多版本'],
      action: { kind: 'diagnostics', category: 'duplicates' },
    },
    {
      id: 'action:failed-jobs',
      label: '查看失败的后台任务',
      hint: '打开任务队列并筛选失败记录',
      group: '快捷操作',
      keywords: ['jobs', 'failed', 'error', 'queue', 'background', 'retry', '失败', '任务', '队列'],
      action: { kind: 'open_failed_jobs' },
    },
  ];

  for (const lib of libraries) {
    const kindLabel = LIBRARY_KIND_LABELS[lib.kind] ?? lib.kind;
    base.push({
      id: `action:scan:${lib.id}`,
      label: `扫描媒体库：${lib.name}`,
      hint: `为${kindLabel}媒体库 #${lib.id} 发起增量扫描`,
      group: '快捷操作',
      keywords: [
        'scan',
        'saomiao',
        'library',
        'refresh',
        'ingest',
        '扫描',
        '刷新',
        lib.name.toLowerCase(),
        lib.kind,
        kindLabel,
      ],
      action: { kind: 'scan_library', libraryId: lib.id, libraryName: lib.name },
    });
  }

  base.push(
    {
      id: 'action:theme',
      label: theme === 'dark' ? '切换到浅色主题' : '切换到深色主题',
      hint: '切换管理控制台外观主题',
      group: '快捷操作',
      keywords: ['theme', 'dark', 'light', 'appearance', 'color', '主题', '外观', '深色', '浅色'],
      action: { kind: 'toggle_theme' },
    },
    {
      id: 'action:logout',
      label: '退出登录',
      hint: '结束当前管理端会话并返回登录页',
      group: '快捷操作',
      keywords: ['logout', 'sign out', 'signout', 'exit', '退出', '登出', '注销'],
      action: { kind: 'logout' },
    },
  );

  return base;
}

export function buildCatalogSearchCommands(
  items: readonly Pick<ItemSummary, 'id' | 'title' | 'kind' | 'release_year'>[],
): CommandPaletteItem[] {
  return items.map((item) => {
    const kindLabel = ITEM_KIND_LABELS[item.kind] ?? item.kind;
    return {
      id: `catalog:${item.id}`,
      label: item.title,
      hint: `${kindLabel}${item.release_year ? ` · ${item.release_year}` : ''} · 条目 #${item.id}`,
      group: '媒体目录',
      keywords: [item.title.toLowerCase(), item.kind, kindLabel, String(item.id)],
      action: { kind: 'metadata_item', itemId: item.id },
    };
  });
}

export function filterAdminCommands(
  commands: readonly CommandPaletteItem[],
  query: string,
): CommandPaletteItem[] {
  const tokens = query
    .toLowerCase()
    .trim()
    .split(/\s+/)
    .filter(Boolean);
  if (tokens.length === 0) {
    return [...commands];
  }
  return commands.filter((cmd) => {
    const haystack = `${cmd.label} ${cmd.hint} ${cmd.group} ${cmd.keywords.join(' ')}`.toLowerCase();
    return tokens.every((tok) => haystack.includes(tok));
  });
}
