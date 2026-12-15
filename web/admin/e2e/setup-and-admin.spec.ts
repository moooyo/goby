import { expect, test } from '@playwright/test';

const ADMIN_URL = (process.env.GOBY_ADMIN_URL || 'http://127.0.0.1:18081').replace(/\/+$/, '');
const ADMIN_USER = process.env.GOBY_E2E_ADMIN_USER || 'admin';
const ADMIN_PASS = process.env.GOBY_E2E_ADMIN_PASS || 'admin-e2e-pass';
const CONSUMER_USER = process.env.GOBY_E2E_USER || 'alice';
const CONSUMER_PASS = process.env.GOBY_E2E_PASS || 'alice-e2e-pass';

test.describe('Goby Admin first-run setup & control plane', () => {
  test('bootstraps fresh single-instance server via Setup Wizard, verifies scan, Overview, and user creation', async ({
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

    // 2. Automatically signs in and navigates to Libraries when an initial library was registered.
    await expect(page.getByRole('heading', { name: 'Libraries & Scan Jobs' })).toBeVisible();
    await expect(page.locator('.session-name')).toHaveText(ADMIN_USER);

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
    await expect(page.locator('.toast-stack .toast-item.toast-ok').last()).toContainText(/scan/i);

    // 3. Verify Server Overview reports healthy single-instance telemetry.
    await page.getByRole('button', { name: /^Overview/i }).click();
    await expect(page.getByRole('heading', { name: 'Server Overview' })).toBeVisible();
    await expect(page.locator('.kpi-card').first()).toContainText('ok');

    // 4. Create consumer user alice with library grant via Users "+ New User" panel.
    await page.getByRole('button', { name: /Users & RBAC/i }).click();
    await expect(page.getByRole('heading', { name: /Users, RBAC Policies & Sessions/i })).toBeVisible();

    await page.getByRole('button', { name: /\+ New User/i }).click();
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

    await expect(page.locator('.toast-stack .toast-item.toast-ok').last()).toContainText(
      `Created user "${CONSUMER_USER}"`,
    );
    await expect(page.locator('tbody tr', { hasText: CONSUMER_USER })).toBeVisible();

    // 5. Confirm zero legacy Emby requests were ever issued.
    expect(legacyRequests).toEqual([]);
  });
});
