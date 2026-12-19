import { expect, test } from '@playwright/test';

const playbackURL = '/media/v1/assets/7/direct?ticket=synthetic-ticket';
const detail = {
  id: 1, title: 'Synthetic Movie', sort_title: 'synthetic movie', library_id: 1, kind: 'movie',
  user_state: { watched: false, favorite: false, position_ms: 0 },
  versions: [{ id: 5, is_default: true, primary_asset_id: 7, duration_ms: 100_000, assets: [{ id: 7, status: 'ready' }] }],
};

test('requires authorization and explicit confirmation before handing off an original-file link', async ({ page }) => {
  let allowDownload = false;
  let requests = 0;
  await page.route('**/api/v1/**', async (route) => {
    const { pathname, searchParams } = new URL(route.request().url());
    switch (pathname) {
      case '/api/v1/auth/me': return route.fulfill({ json: { session_id: 1, user: { id: 1, username: 'viewer', role: 'user', allow_download: allowDownload } } });
      case '/api/v1/home': return route.fulfill({ json: { views: [], latest: [], resume: [], next_up: [] } });
      case '/api/v1/items/1': return route.fulfill({ json: detail });
      case '/api/v1/items/1/recommendations': return route.fulfill({ json: { items: [], total: 0 } });
      case '/api/v1/items/1/download':
        requests++;
        expect(searchParams.get('asset_id')).toBe('7');
        return route.fulfill({ json: { playback_url: playbackURL, expires_in_ms: 60_000 } });
      default: return route.fulfill({ status: 404 });
    }
  });
  await page.goto('/#/item/1');
  await expect(page.getByRole('heading', { name: detail.title, exact: true })).toBeVisible();
  const playerPicker = page.getByRole('button', { name: /^播放器：/ });
  await playerPicker.click();
  await expect(page.getByRole('menuitemradio', { name: /内置播放器/ })).toHaveCount(1);
  await expect(page.getByRole('menuitemradio', { name: /mpv/ })).toHaveCount(0);
  await expect(page.getByRole('button', { name: '复制串流链接' })).toHaveCount(0);
  await page.keyboard.press('Escape');
  expect(requests).toBe(0);

  allowDownload = true;
  await page.reload();
  await playerPicker.click();
  await expect(page.getByRole('button', { name: '复制串流链接' })).toBeVisible();
  await page.getByRole('menuitemradio', { name: /mpv/ }).click();
  expect(requests).toBe(0);
  const open = page.getByRole('button', { name: 'mpv · 播放', exact: true });
  await open.click();
  const dialog = page.getByRole('dialog', { name: '外部播放' });
  const url = new URL(playbackURL, page.url()).href;
  await expect(dialog.getByLabel('临时播放链接')).toHaveValue(url);
  await expect(dialog.getByRole('link', { name: '在应用中打开' })).toHaveAttribute('href', /^mpv:\/\//);
  await dialog.getByLabel('打开方式').selectOption('manual');
  await expect(dialog.getByRole('link', { name: '在应用中打开' })).toHaveCount(0);
  await expect(page).toHaveURL(/#\/item\/1$/);
  expect(requests).toBe(1);
  await page.keyboard.press('Escape');
  await expect(dialog).toHaveCount(0);
  await expect(open).toBeFocused();
});
