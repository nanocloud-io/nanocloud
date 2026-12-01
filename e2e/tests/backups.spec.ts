import { test, expect } from '@playwright/test';
import { signIn } from './auth';

let api: Record<string, string>;

// A Mac classifies every folder as one that can leave the box, so the daemon
// refuses This disk and switches backups off. These run on Linux, in CI.
test.skip(process.platform === 'darwin', 'backups are off on a Mac: its folders all read as non-local');

test.beforeEach(async ({ context }) => {
  await context.route(
    url => url.hostname !== '127.0.0.1' && url.hostname !== 'localhost',
    route => route.abort()
  );
  api = await signIn(context);
});

test.describe('backups page', () => {
  for (const [name, size] of [
    ['desktop', { width: 1280, height: 800 }],
    ['a phone', { width: 360, height: 800 }],
  ] as const) {
    test(`says nothing is backed up yet, and is reachable from the nav, on ${name}`, async ({ page }) => {
      await page.setViewportSize(size);
      await page.goto('/');
      await page.getByRole('button', { name: 'Backups' }).first().click();

      await expect(page).toHaveURL(/#\/backups$/);
      await expect(page.getByRole('heading', { level: 1, name: 'Backups' })).toBeVisible();
      await expect(page.getByRole('heading', { name: 'Nothing is backed up yet' })).toBeVisible();

      const scrolls = await page.evaluate(() => document.documentElement.scrollWidth > document.documentElement.clientWidth);
      expect(scrolls, 'the page scrolls sideways').toBe(false);
    });
  }
});

test('a folder is tested, shows how far it protects, and is saved', async ({ page, context }) => {
  const name = 'e2e-second';

  try {
    await page.goto('/#/backups');
    await page.getByRole('region', { name: 'Destinations' }).waitFor();
    await page.getByRole('button', { name: 'Add destination' }).click();

    const dialog = page.getByRole('dialog', { name: 'Add a destination' });
    await dialog.getByRole('radio', { name: /A folder/ }).check({ force: true });
    await dialog.getByRole('button', { name: 'Next' }).click();
    await dialog.getByLabel('Name').fill(name);
    await dialog.getByLabel('Folder').fill('/tmp/nanocloud-e2e/backups-2');

    // Save waits for a passing test of this exact path.
    await expect(dialog.getByRole('button', { name: 'Save destination' })).toBeDisabled();
    await dialog.getByRole('button', { name: 'Test', exact: true }).click();
    await expect(dialog.getByText(/Same disk only|Second disk/)).toBeVisible();
    await dialog.getByRole('button', { name: 'Save destination' }).click();

    const row = page.getByRole('region', { name: 'Destinations' }).getByRole('listitem').filter({ hasText: name });
    await expect(row).toBeVisible();
    await expect(row).toContainText('/tmp/nanocloud-e2e/backups-2');
    await expect(row).toContainText(/Same disk only|Second disk/);
  } finally {
    // The suite shares one daemon; leave it as it was found.
    await context.request.delete(`/backups/destinations/${name}`, { headers: api });
  }
});

test('an API token can read backups but cannot change where they go', async ({ context, request }) => {
  const made = await context.request.post('/auth/tokens', { headers: api, data: { name: 'e2e-backups' } });
  expect(made.status(), await made.text()).toBeLessThan(300);
  const { token, id } = (await made.json()) as { token: string; id: string };

  try {
    // `request` carries no cookie, so the token is all the daemon has to go on.
    const bearer = { Authorization: `Bearer ${token}` };
    const read = await request.get('/backups', { headers: bearer });
    expect(read.status(), await read.text()).toBe(200);

    const add = await request.post('/backups/destinations', {
      headers: bearer,
      data: { name: 'from-a-token', type: 'folder', path: '/tmp/nanocloud-e2e/backups-token' },
    });
    expect(add.status()).toBe(403);
    expect(await add.text()).toContain('needs a browser session');
  } finally {
    await context.request.delete(`/auth/tokens/${id}`, { headers: api });
  }
});
