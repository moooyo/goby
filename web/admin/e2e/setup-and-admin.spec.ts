import { expect, test } from '@playwright/test';

const ADMIN_URL = (process.env.GOBY_ADMIN_URL || 'http://127.0.0.1:18081').replace(/\/+$/, '');
const ADMIN_USER = process.env.GOBY_E2E_ADMIN_USER || 'admin';
const ADMIN_PASS = process.env.GOBY_E2E_ADMIN_PASS || 'admin-e2e-pass';
const CONSUMER_USER = process.env.GOBY_E2E_USER || 'alice';
const CONSUMER_PASS = process.env.GOBY_E2E_PASS || 'alice-e2e-pass';
const EXPECTED_WORKER_ID = process.env.GOBY_E2E_WORKER_ID || 'goby-worker-1';

test.describe('Goby Admin first-run setup & control plane', () => {
  test('bootstraps fresh server via Setup Wizard, verifies worker & library scan, and creates consumer user', async ({
    page,
  }) => {
    const legacyRequests: string[] = [];
    page.on('request', (req) => {
      const url = new URL(req.url());
      if (/^\/emby(?:\/|$)/i.test(url.pathname)) {
        legacyRequests.push(`${req.method()} ${url.pathname}`);
      }
    });

    // 1. Fresh uninitialized server automatically presents the First-Run Setup Wizard.
    await page.goto(ADMIN_URL);
    await expect(page.getByRole('heading', { name: /GOBY FIRST-RUN SETUP/i })).toBeVisible();

    await expect(page.locator('#setup-username')).toHaveValue('admin');
    await expect(page.locator('#setup-library-name')).toHaveValue('Movies');
    await expect(page.locator('#setup-library-kind')).toHaveValue('movie');
    await expect(page.locator('#setup-library-path')).toHaveValue('/media');

    await page.locator('#setup-username').fill(ADMIN_USER);
    await page.locator('#setup-password').fill(ADMIN_PASS);
    await page.locator('#setup-confirm-password').fill(ADMIN_PASS);

    const initResponsePromise = page.waitForResponse(
      (res) => res.url().includes('/admin/v1/setup/initialize') && res.request().method() === 'POST',
    );
    await page.getByRole('button', { name: /Complete setup & sign in/i }).click();
    const initResponse = await initResponsePromise;
    expect(initResponse.status()).toBe(201);

    // 2. Automatically signs into Overview dashboard with zero manual SQL or re-login.
    await expect(page.getByRole('heading', { name: 'Cluster Overview' })).toBeVisible();
    await expect(page.locator('.session-name')).toHaveText(ADMIN_USER);
    await expect(page.locator('.kpi-card').first()).toContainText('ok');

    // 3. Verify compute worker fleet reports goby-worker-1 online.
    await page.getByRole('button', { name: /Compute Workers/i }).click();
    await expect(page.getByRole('heading', { name: 'Compute Worker Fleet' })).toBeVisible();

    await expect(async () => {
      const workerRow = page.locator('tbody tr', { hasText: EXPECTED_WORKER_ID });
      if ((await workerRow.count()) === 0) {
        const refreshBtn = page.getByRole('button', { name: /^Refresh$/i });
        if (await refreshBtn.isEnabled()) {
          await refreshBtn.click();
        }
      }
      await expect(workerRow).toBeVisible();
      await expect(workerRow).toContainText('active');
    }).toPass({ timeout: 30_000, intervals: [500, 1000, 2000] });

    // 4. Verify Libraries page lists Movies and can trigger a scan job.
    await page.getByRole('button', { name: /^Libraries/i }).click();
    await expect(page.getByRole('heading', { name: 'Libraries & Scan Jobs' })).toBeVisible();

    const moviesRow = page.locator('tbody tr', { hasText: 'Movies' }).first();
    await expect(moviesRow).toBeVisible();
    await expect(moviesRow).toContainText('/media');
    const moviesLibraryId = (await moviesRow.locator('td').first().innerText()).trim();
    expect(Number.parseInt(moviesLibraryId, 10)).toBeGreaterThan(0);

    const scanResponsePromise = page.waitForResponse(
      (res) =>
        res.url().includes(`/admin/v1/libraries/${moviesLibraryId}/scan`) &&
        res.request().method() === 'POST',
    );
    await moviesRow.getByRole('button', { name: /^Scan$/i }).click();
    const scanResponse = await scanResponsePromise;
    expect(scanResponse.status()).toBe(202);
    await expect(page.locator('.alert-ok')).toContainText(/scan/i);

    // 5. Create consumer user alice with library grant 1 via Users page.
    await page.getByRole('button', { name: /Users & RBAC/i }).click();
    await expect(page.getByRole('heading', { name: /Users, RBAC Policies & Sessions/i })).toBeVisible();

    await page.locator('#create-username').fill(CONSUMER_USER);
    await page.locator('#create-password').fill(CONSUMER_PASS);
    await page.locator('#create-role').selectOption('user');
    await page.locator(`#create-lib-${moviesLibraryId}`).check();

    const createUserPromise = page.waitForResponse(
      (res) => res.url().includes('/admin/v1/users') && res.request().method() === 'POST',
    );
    await page.getByRole('button', { name: /^Create User$/i }).click();
    const createUserResponse = await createUserPromise;
    expect(createUserResponse.status()).toBe(201);

    await expect(page.locator('.alert-ok')).toContainText(`Created user "${CONSUMER_USER}"`);
    await expect(page.locator('tbody tr', { hasText: CONSUMER_USER })).toBeVisible();

    // 6. Confirm zero legacy Emby requests were ever issued.
    expect(legacyRequests).toEqual([]);
  });
});
