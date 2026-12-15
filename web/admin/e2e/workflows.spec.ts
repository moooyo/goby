import { expect, test } from '@playwright/test';
import type { Page } from '@playwright/test';

const ADMIN_URL = (process.env.GOBY_ADMIN_URL || 'http://127.0.0.1:4173').replace(/\/+$/, '');

async function installHermeticAdminMocks(page: Page) {
  const pageErrors: string[] = [];
  const consoleErrors: string[] = [];
  const rescrapeCalls: number[] = [];
  const scanCalls: number[] = [];
  const editionCalls: unknown[] = [];
  let editionState = {
    id: 1001,
    item_id: 42,
    label: '4K Remux',
    edition_key: '',
    edition_revision: 0,
    can_undo_edition: false,
    is_default: true,
    assets: [],
  };

  page.on('pageerror', (err) => pageErrors.push(err.message));
  page.on('console', (msg) => {
    if (msg.type() === 'error') {
      consoleErrors.push(msg.text());
    }
  });

  const libraries = [
    { id: 1, name: 'Movies', kind: 'movie', storage_uri: '/media/movies', item_count: 120 },
    { id: 2, name: 'TV Shows', kind: 'tv', storage_uri: '/media/tv', item_count: 45 },
  ];

  const users = [
    {
      id: 1,
      username: 'admin',
      role: 'admin',
      disabled: false,
      max_bitrate_bps: 0,
      max_active_sessions: 0,
      allow_transcode: true,
      allow_download: true,
      policy_version: 1,
      created_at: '2026-12-01T00:00:00Z',
      updated_at: '2026-12-01T00:00:00Z',
    },
    {
      id: 7,
      username: 'alice',
      role: 'user',
      disabled: false,
      max_bitrate_bps: 20_000_000,
      max_active_sessions: 2,
      allow_transcode: true,
      allow_download: false,
      policy_version: 1,
      created_at: '2026-12-02T00:00:00Z',
      updated_at: '2026-12-02T00:00:00Z',
    },
  ];

  const jobs = [
    {
      id: 501,
      kind: 'library_scan',
      resource_key: 'library:1',
      priority: 10,
      state: 'running',
      attempts: 1,
      max_attempts: 3,
      payload: { library_id: 1 },
      created_at: '2026-12-15T10:00:00Z',
      updated_at: '2026-12-15T10:01:00Z',
    },
    {
      id: 502,
      kind: 'probe_asset',
      resource_key: 'asset:901',
      priority: 5,
      state: 'failed',
      attempts: 3,
      max_attempts: 3,
      last_error: 'rust probe failed on /media/movies/broken-hdr10.mkv: moov atom not found (exit=1)',
      payload: { library_id: 1, asset_id: 901 },
      created_at: '2026-12-15T09:50:00Z',
      updated_at: '2026-12-15T09:55:00Z',
    },
    {
      id: 503,
      kind: 'library_scan',
      resource_key: 'library:2',
      priority: 10,
      state: 'done',
      attempts: 1,
      max_attempts: 3,
      payload: { library_id: 2 },
      created_at: '2026-12-15T09:00:00Z',
      updated_at: '2026-12-15T09:05:00Z',
    },
  ];

  const metricsText = [
    'goby_segcache_hits_total 850',
    'goby_segcache_misses_total 150',
    'goby_segcache_used_bytes 67108864',
    'goby_segcache_max_bytes 268435456',
    'goby_segcache_entries 128',
    'goby_jobs_running 1',
    'goby_jobs_queued 0',
    'goby_jobs_failed 1',
    'goby_scheduler_used_slots 1',
    'goby_scheduler_max_slots 4',
    'goby_scheduler_active_streams 1',
    'goby_scheduler_pool_busy_rejects_total 0',
    'goby_search_ready 1',
    'goby_search_last_seq 412',
    'goby_search_restarts_total 0',
    'goby_pg_pool_acquired_conns{pool="foreground"} 2',
    'goby_pg_pool_max_conns{pool="foreground"} 24',
    'goby_pg_pool_acquired_conns{pool="background"} 1',
    'goby_pg_pool_max_conns{pool="background"} 12',
    'goby_go_goroutines 64',
    'goby_go_heap_alloc_bytes 33554432',
  ].join('\n');

  await page.route('**/*', async (route) => {
    const req = route.request();
    const url = new URL(req.url());
    const path = url.pathname;
    const method = req.method();

    if (path === '/favicon.ico') {
      return route.fulfill({ status: 204 });
    }
    if (path === '/api/v1/events') {
      return route.fulfill({ status: 200, contentType: 'text/event-stream', body: ': ok\n\n' });
    }
    if (!path.startsWith('/admin/v1/') && !path.startsWith('/api/v1/') && path !== '/healthz') {
      await route.continue();
      return;
    }

    const json = (status: number, body: unknown) =>
      route.fulfill({
        status,
        contentType: 'application/json',
        body: JSON.stringify(body),
      });

    if (path === '/healthz') {
      return json(200, { status: 'ok', node_id: 'goby-main' });
    }
    if (path === '/admin/v1/setup/status') {
      return json(200, { initialized: true });
    }
    if (path === '/api/v1/auth/login' && method === 'POST') {
      return json(200, {
        access_token: 'mem-only-test-token',
        session_id: 1,
        user: users[0],
      });
    }
    if (path === '/api/v1/auth/logout' && method === 'POST') {
      return route.fulfill({ status: 204 });
    }
    if (path === '/admin/v1/metrics') {
      return route.fulfill({ status: 200, contentType: 'text/plain', body: metricsText });
    }
    if (path === '/admin/v1/libraries' && method === 'GET') {
      return json(200, { libraries });
    }
    if (path === '/admin/v1/libraries' && method === 'POST') {
      const body = req.postDataJSON() as { name: string; kind: string; storage_uri: string };
      const created = { id: libraries.length + 1, item_count: 0, ...body };
      libraries.push(created);
      return json(201, created);
    }
    const scanMatch = path.match(/^\/admin\/v1\/libraries\/(\d+)\/scan$/);
    if (scanMatch && method === 'POST') {
      const libId = Number(scanMatch[1]);
      scanCalls.push(libId);
      return json(202, { job_id: 700 + libId, library_id: libId, enqueued: true });
    }
    if (path === '/admin/v1/jobs' && method === 'GET') {
      const state = url.searchParams.get('state') || '';
      const kind = url.searchParams.get('kind') || '';
      const filtered = jobs.filter(
        (j) => (!state || j.state === state) && (!kind || j.kind === kind),
      );
      return json(200, { jobs: filtered });
    }
    if (path === '/admin/v1/users' && method === 'GET') {
      const q = (url.searchParams.get('q') || '').toLowerCase();
      const limit = Math.max(1, Number(url.searchParams.get('limit') || '50'));
      const cursor = Number(url.searchParams.get('cursor') || '0');
      const matched = users.filter((u) => !q || u.username.toLowerCase().includes(q));
      const slice = matched.slice(cursor, cursor + limit);
      const hasMore = cursor + limit < matched.length;
      return json(200, {
        users: slice,
        has_more: hasMore,
        next_cursor: hasMore ? String(cursor + limit) : '',
      });
    }
    if (path === '/admin/v1/users' && method === 'POST') {
      const body = req.postDataJSON() as { username: string; role: string };
      const created = {
        id: 20,
        username: body.username,
        role: body.role || 'user',
        disabled: false,
        max_bitrate_bps: 0,
        max_active_sessions: 0,
        allow_transcode: true,
        allow_download: false,
        policy_version: 1,
        created_at: '2026-12-15T10:00:00Z',
        updated_at: '2026-12-15T10:00:00Z',
      };
      users.push(created);
      return json(201, created);
    }
    if (path === '/api/v1/search' && method === 'GET') {
      const q = (url.searchParams.get('q') || '').toLowerCase();
      const catalog = [
        { id: 42, title: 'The Matrix', kind: 'movie', release_year: 1999 },
        { id: 43, title: 'The Matrix Reloaded', kind: 'movie', release_year: 2003 },
      ];
      return json(200, {
        items: catalog.filter((c) => c.title.toLowerCase().includes(q)),
        total: catalog.length,
      });
    }
    if (path === '/admin/v1/metadata/providers') {
      return json(200, { providers: ['tmdb'] });
    }
    if (path === '/admin/v1/items/42/metadata' && method === 'GET') {
      return json(200, {
        item_id: 42,
        locked_fields: ['title'],
        metadata: {
          format: 'goby.meta.v1',
          version: 1,
          kind: 'movie',
          title: 'The Matrix',
          release_year: 1999,
          overview: 'Welcome to the real world.',
          genres: ['Sci-Fi', 'Action'],
        },
      });
    }
    if (path === '/api/v1/items/42' && method === 'GET') {
      return json(200, {
        id: 42,
        title: 'The Matrix',
        kind: 'movie',
        release_year: 1999,
        versions: [editionState],
      });
    }
    if (path === '/admin/v1/items/42/edition' && method === 'PUT') {
      const body = req.postDataJSON() as {
        version_id: number;
        edition_revision: number;
        edition_key?: string;
        undo?: boolean;
      };
      editionCalls.push(body);
      if (body.undo) {
        editionState = {
          ...editionState,
          edition_key: '',
          edition_revision: editionState.edition_revision + 1,
          can_undo_edition: false,
        };
      } else {
        editionState = {
          ...editionState,
          edition_key: body.edition_key ?? '',
          edition_revision: editionState.edition_revision + 1,
          can_undo_edition: true,
        };
      }
      return json(200, {
        version_id: editionState.id,
        edition_key: editionState.edition_key,
        edition_revision: editionState.edition_revision,
        can_undo_edition: editionState.can_undo_edition,
      });
    }
    if (path === '/admin/v1/playback/active') {
      return json(200, {
        streams: [
          {
            session_id: 10,
            playback_id: 9001,
            plan_revision: 1,
            user_id: 7,
            item_id: 42,
            asset_id: 801,
            tier: 'window_transcode',
            position_ms: 125_000,
            paused: false,
            node_id: 'goby-main',
            updated_at: 1797330000,
          },
        ],
      });
    }
    if (path === '/admin/v1/playback/diagnostics') {
      return json(200, {
        summary: {
          total_plans: 2,
          by_tier: { direct_play: 1, window_transcode: 1 },
          by_reason: { video_incompatible_or_bitrate: 1 },
        },
        recent: [
          {
            timestamp: '2026-12-15T10:02:00Z',
            protocol: 'native',
            item_id: 42,
            asset_id: 801,
            user_id: 7,
            session_id: 10,
            tier: 'window_transcode',
            source_video_codec: 'hevc',
            target_video_codec: 'h264',
            transcode_reason: 'video_incompatible_or_bitrate',
            plan_duration_us: 640,
          },
          {
            timestamp: '2026-12-15T10:01:00Z',
            protocol: 'native',
            item_id: 43,
            asset_id: 802,
            user_id: 1,
            session_id: 11,
            tier: 'direct_play',
            source_video_codec: 'h264',
            plan_duration_us: 120,
          },
        ],
      });
    }
    if (path === '/admin/v1/diagnostics/media' && method === 'GET') {
      const cat = url.searchParams.get('category') || 'unmatched';
      const summary = {
        unmatched_items: 2,
        missing_artwork_items: 0,
        probe_failed_assets: 1,
        probe_pending_assets: 0,
        missing_assets: 0,
        duplicate_groups: 0,
        orphan_assets: 3,
      };
      if (cat === 'probe_failed') {
        return json(200, {
          category: 'probe_failed',
          total: 1,
          limit: 50,
          offset: 0,
          summary,
          items: [
            {
              item_id: 42,
              asset_id: 901,
              library_id: 1,
              library_name: 'Movies',
              kind: 'movie',
              title: 'Broken HDR10',
              rel_path: 'broken-hdr10.mkv',
              probe_state: 'failed',
              probe_source: 'rust',
              file_size: 4096,
              issues: ['probe_failed'],
            },
          ],
          duplicates: [],
        });
      }
      return json(200, {
        category: cat,
        total: 2,
        limit: 50,
        offset: 0,
        summary,
        items: [
          {
            item_id: 42,
            library_id: 1,
            library_name: 'Movies',
            kind: 'movie',
            title: 'Unmatched Film A',
            rel_path: 'a.mkv',
            external_id_count: 0,
            has_poster: false,
            has_overview: false,
            issues: ['unmatched'],
          },
          {
            item_id: 43,
            library_id: 1,
            library_name: 'Movies',
            kind: 'movie',
            title: 'Unmatched Film B',
            rel_path: 'b.mkv',
            external_id_count: 0,
            has_poster: false,
            has_overview: false,
            issues: ['unmatched'],
          },
        ],
        duplicates: [],
      });
    }
    const rescrapeMatch = path.match(/^\/admin\/v1\/items\/(\d+)\/rescrape$/);
    if (rescrapeMatch && method === 'POST') {
      rescrapeCalls.push(Number(rescrapeMatch[1]));
      return json(202, { job_id: 800 + Number(rescrapeMatch[1]), enqueued: true });
    }

    return json(404, { error: { code: 'not_found', message: `Unmocked ${method} ${path}` } });
  });

  return { pageErrors, consoleErrors, rescrapeCalls, scanCalls, editionCalls, users };
}

async function signIn(page: Page) {
  await page.goto(ADMIN_URL);
  await page.locator('#admin-username').fill('admin');
  await page.locator('#admin-password').fill('admin-pass');
  await page.getByRole('button', { name: /Sign in/i }).click();
  await expect(page.getByRole('heading', { name: 'Server Overview' })).toBeVisible();
}

test('admin Wave 1+2 workflows pass end-to-end on desktop and mobile', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 });
  const mocks = await installHermeticAdminMocks(page);
  await signIn(page);

  // 1. Server Overview: single-instance KPIs, Media Engine summary, collapsed OpenMetrics.
  await expect(page.getByRole('heading', { name: 'Server Overview' })).toBeVisible();
  await expect(page.getByRole('heading', { name: /Media Engine & Runtime/i })).toBeVisible();
  await expect(page.getByText('1 / 4 slots')).toBeVisible();
  await expect(page.getByText('FG 2/24 · BG 1/12')).toBeVisible();

  const metricsDetails = page.locator('details.collapsible-panel');
  await expect(metricsDetails).not.toHaveAttribute('open', '');
  await metricsDetails.locator('summary').click();
  await expect(metricsDetails).toHaveAttribute('open', '');
  await expect(metricsDetails.locator('pre.code-viewer')).toContainText('goby_search_ready 1');

  // 2. CommandPalette: live catalog search -> deep-link to Metadata #42.
  await page.getByTestId('open-command-palette').click();
  const cmdk = page.getByTestId('admin-command-palette');
  await expect(cmdk).toBeVisible();
  await cmdk.getByRole('textbox').fill('Matrix');
  const catalogOption = cmdk.getByRole('option', { name: /The Matrix.*Metadata #42/i });
  await expect(catalogOption).toBeVisible();
  await catalogOption.click();
  await expect(page.getByRole('heading', { name: /Canonical Metadata/i })).toBeVisible();

  // 3. Metadata 4-tab workspace & instant debounced search.
  const metaTabs = page.locator('.admin-subtabs [role="tab"]');
  await expect(metaTabs).toHaveCount(4);
  await metaTabs.nth(1).click();
  await metaTabs.nth(2).click();
  await expect(page.getByText('4K Remux', { exact: true }).first()).toBeVisible();
  await metaTabs.nth(3).click();

  await page.locator('#meta-search-query').fill('Reloaded');
  await expect(page.locator('.search-result-item', { hasText: 'The Matrix Reloaded' })).toBeVisible();

  // 4. CommandPalette failed-jobs shortcut -> Libraries -> Background Jobs filtered to failed.
  await page.getByTestId('open-command-palette').click();
  await cmdk.getByRole('textbox').fill('failed background');
  await cmdk.getByRole('option', { name: /Inspect Failed Background Jobs/i }).click();
  await expect(page.getByRole('heading', { name: /Libraries & Scan Jobs/i })).toBeVisible();
  await expect(page.locator('tbody tr', { hasText: '#502' })).toBeVisible();

  // Switch back to Libraries tab, check per-library status badges, Scan All & + Add Library drawer.
  await page.locator('.admin-subtabs [role="tab"]').first().click();
  const moviesRow = page.locator('tbody tr', { hasText: 'Movies' }).first();
  await expect(moviesRow).toContainText('Scanning');
  await expect(moviesRow).toContainText('1 failed');

  await page.getByRole('button', { name: /^Scan All$/i }).click();
  expect(mocks.scanCalls).toEqual([1, 2]);
  await expect(page.locator('.alert-ok')).toHaveCount(0);

  await page.getByRole('button', { name: /\+ Add Library/i }).click();
  await page.locator('#create-library-name').fill('Documentaries');
  await page.locator('#create-library-path').fill('/media/docs');
  await page.getByRole('button', { name: /^Add library$/i }).click();
  await expect(page.locator('tbody tr', { hasText: 'Documentaries' })).toBeVisible();
  await expect(page.locator('.alert-ok')).toHaveCount(0);

  // 5. Users: + New User drawer & collapsed manual revoke panel.
  await page.getByRole('button', { name: /Users & RBAC/i }).click();
  await expect(page.locator('details.collapsible-panel')).not.toHaveAttribute('open', '');
  await page.getByRole('button', { name: /\+ New User/i }).click();
  await page.locator('#create-username').fill('charlie');
  await page.locator('#create-password').fill('charlie-secret-99');
  await page.getByRole('button', { name: /^Create User$/i }).click();
  await expect(page.locator('tbody tr', { hasText: 'charlie' })).toBeVisible();
  await expect(page.locator('.alert-ok')).toHaveCount(0);

  // 6. Active Playback: usernames, no Node column, clickable diagnostic filter chips.
  await page.getByRole('button', { name: /Active Playback/i }).click();
  await expect(page.locator('th', { hasText: /^Node$/ })).toHaveCount(0);
  await expect(page.locator('tbody tr', { hasText: 'alice (#7)' }).first()).toBeVisible();
  await page.locator('button.chip-filter', { hasText: /direct_play/i }).click();
  await expect(page.getByRole('button', { name: /Clear filter/i })).toBeVisible();
  await page.getByRole('button', { name: /Clear filter/i }).click();

  // 7. Media Health: orphan guidance, batch rescrape, and expandable probe error.
  await page.getByRole('button', { name: /Media Health/i }).click();
  await expect(page.getByText(/3 orphan asset/i).first()).toBeVisible();
  await page.locator('thead input[type="checkbox"]').check();
  await page.getByRole('button', { name: /Batch Rescrape Selected \(2\)/i }).click();
  await expect.poll(() => mocks.rescrapeCalls.length).toBe(2);
  expect(mocks.rescrapeCalls.sort()).toEqual([42, 43]);

  await page.locator('.diag-tab-card', { hasText: /Probe Failed/i }).click();
  const brokenRow = page.locator('tbody tr', { hasText: 'Broken HDR10' }).first();
  await expect(brokenRow).toBeVisible();
  await brokenRow.getByRole('button', { name: /^Details$/i }).click();
  await expect(page.locator('pre.code-viewer')).toContainText('moov atom not found');

  // 8. Mobile 375x812 zero horizontal overflow across all 6 pages.
  await page.setViewportSize({ width: 375, height: 812 });
  for (const hash of [
    '#/overview',
    '#/users',
    '#/libraries',
    '#/metadata',
    '#/diagnostics',
    '#/playback',
  ]) {
    await page.goto(`${ADMIN_URL}/${hash}`);
    await page.waitForTimeout(100);
    const overflow = await page.evaluate(
      () => document.documentElement.scrollWidth - document.documentElement.clientWidth,
    );
    expect(overflow, `horizontal overflow on ${hash}`).toBeLessThanOrEqual(1);
  }

  expect(mocks.pageErrors).toEqual([]);
  expect(mocks.consoleErrors).toEqual([]);
});

test('edition matching persists and undoes at saved revision inside Versions & Graph tab', async ({
  page,
}) => {
  const mocks = await installHermeticAdminMocks(page);
  await signIn(page);
  await page.goto(`${ADMIN_URL}/#/metadata/42`);

  const metaTabs = page.locator('.admin-subtabs [role="tab"]');
  await expect(metaTabs).toHaveCount(4);
  await metaTabs.nth(2).click();

  const field = page.getByLabel('Edition group');
  await field.fill('Theatrical');
  await page.getByRole('button', { name: 'Save edition' }).click();
  const undo = page.getByRole('button', { name: 'Undo edition change' });
  await expect(undo).toBeEnabled();
  await undo.click();
  await expect(field).toHaveValue('');

  expect(mocks.editionCalls).toEqual([
    { version_id: 1001, edition_revision: 0, edition_key: 'Theatrical' },
    { version_id: 1001, edition_revision: 1, undo: true },
  ]);
  expect(mocks.pageErrors).toEqual([]);
});

test('users cursor pagination resets to page 1 when username prefix changes', async ({ page }) => {
  const mocks = await installHermeticAdminMocks(page);
  for (let id = 100; id < 155; id++) {
    mocks.users.push({ ...mocks.users[1], id, username: `viewer-${id}` });
  }
  await signIn(page);
  await page.getByRole('button', { name: /Users & RBAC/i }).click();

  const nav = page.getByRole('navigation', { name: 'Users pagination' });
  await expect(nav).toContainText('Page 1 · Showing 50');
  await nav.getByRole('button', { name: 'Next' }).click();
  await expect(nav).toContainText('Page 2 · Showing 7');
  await expect(page.getByText('viewer-154', { exact: true })).toBeVisible();

  await page.getByLabel('Search Username').fill('viewer-14');
  await expect(nav).toContainText('Page 1 · Showing 10');
  await expect(nav.getByRole('button', { name: 'Next' })).toBeDisabled();
  await expect(page.getByText('viewer-154', { exact: true })).toHaveCount(0);
  expect(mocks.pageErrors).toEqual([]);
});
