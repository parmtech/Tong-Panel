import { test, expect } from '@playwright/test';
import AxeBuilder from '@axe-core/playwright';
import { spawn } from 'node:child_process';
import { once } from 'node:events';
import { join } from 'node:path';
import { tmpdir } from 'node:os';
import { randomUUID } from 'node:crypto';

let child;
let fixture;

function hasExited(process) {
    return process.exitCode !== null || process.signalCode !== null;
}

function waitForExit(process, timeoutMs) {
    if (hasExited(process)) return Promise.resolve(true);
    return new Promise(resolve => {
        const timer = setTimeout(() => finish(false), timeoutMs);
        const exited = () => finish(true);
        const failed = () => {}; // A process error is not proof that it exited.
        function finish(value) {
            clearTimeout(timer);
            process.off('exit', exited);
            process.off('error', failed);
            resolve(value);
        }
        process.once('exit', exited);
        process.on('error', failed);
    });
}

async function stopChild(process) {
    // Failed spawn has no process to reap. Signal termination leaves exitCode
    // null, so signalCode must also be checked before waiting for another event.
    if (!process?.pid) return;
    if (hasExited(process)) {
        if (process.exitCode !== 0) throw new Error('Browser fixture failed');
        return;
    }
    const cleanExit = waitForExit(process, 7000);
    const ignorePipeError = () => {};
    // Retain the one-shot pipe error handler through stream close; EPIPE may
    // arrive just after the child's exit event during a concurrent shutdown.
    process.stdin?.once('error', ignorePipeError);
    try { process.stdin?.end(); } catch {} // A concurrent exit can close stdin.
    if (!await cleanExit) {
        try { process.kill('SIGKILL'); } catch {}
        if (!await waitForExit(process, 3000)) throw new Error('Browser fixture could not be reaped within bound');
        throw new Error('Browser fixture did not stop cleanly');
    }
    if (process.exitCode !== 0) throw new Error('Browser fixture failed');
}

async function stopFixture() {
    await stopChild(child);
}

test.beforeAll(async () => {
    const binary = process.env.TONG_UI_FIXTURE_BINARY;
    if (!binary) throw new Error('TONG_UI_FIXTURE_BINARY is required');
    const env = Object.fromEntries(Object.entries(process.env).filter(([key]) => !key.toUpperCase().startsWith('TONG_')));
    child = spawn(binary, ['-test.run=^TestJobsBrowserFixture$'], {
        env: { ...env, TONG_UI_BROWSER_FIXTURE: 'yes' },
        windowsHide: true,
        stdio: ['pipe', 'pipe', 'ignore'],
    });
    try {
        fixture = await new Promise((resolve, reject) => {
            let bytes = '';
            const timer = setTimeout(() => finish(new Error('Browser fixture readiness timed out')), 10000);
            function finish(error, value) {
                clearTimeout(timer);
                child.stdout.off('data', receive);
                child.off('error', failed);
                child.off('exit', exited);
                error ? reject(error) : resolve(value);
            }
            function failed() { finish(new Error('Browser fixture could not start')); }
            function exited() { finish(new Error('Browser fixture exited before readiness')); }
            function receive(chunk) {
                bytes += chunk.toString('utf8');
                if (bytes.length > 8192) return finish(new Error('Browser fixture handshake exceeded bound'));
                const newline = bytes.indexOf('\n');
                if (newline < 0) return;
                try { finish(null, JSON.parse(bytes.slice(0, newline))); }
                catch { finish(new Error('Browser fixture handshake was invalid')); }
            }
            child.stdout.on('data', receive);
            child.once('error', failed);
            child.once('exit', exited);
        });
        for (const key of ['Primary', 'Unconfigured', 'NoJobs', ...(fixture.Files ? ['Files'] : [])]) {
            const url = new URL(fixture[key]);
            if (url.protocol !== 'https:' || url.hostname !== '127.0.0.1') throw new Error('Browser fixture must stay on TLS loopback');
        }
    } catch (error) {
        await stopFixture();
        throw error;
    }
});

test.afterAll(stopFixture);

test('certificate snapshot uses real TLS session and stays read-only with truthful unavailable states', async ({ page }) => {
    const requests = [];
    page.on('request', request => {
        if (new URL(request.url()).pathname.endsWith('/preflight/acme-http01')) requests.push(request);
    });
    await open(page, 'auditor');
    await page.locator('#acme-preflight-id').fill('site-000');
    await page.locator('#acme-preflight-submit').focus();
    await page.keyboard.press('Enter');
    await expect(page.locator('#acme-preflight-status')).toHaveAttribute('data-state', 'available');
    await expect(page.locator('#acme-preflight-domains')).toHaveText('site-000.example.test');
    await expect(page.locator('#acme-preflight-status')).toContainText('Snapshot only');
    const axe = await new AxeBuilder({ page }).include('[aria-labelledby="acme-preflight-title"]').withTags(['wcag2a', 'wcag2aa']).analyze();
    expect(axe.violations.map(({ id }) => id)).toEqual([]);
    await page.locator('#acme-preflight-id').fill('site-001');
    await expect(page.locator('#acme-preflight-domains')).toBeHidden();
    await page.locator('#acme-preflight-submit').click();
    await expect(page.locator('#acme-preflight-status')).toContainText('Verify the site');
    await page.context().clearCookies();
    await page.locator('#acme-preflight-id').fill('site-000');
    await page.locator('#acme-preflight-submit').click();
    await expect(page.locator('#acme-preflight-status')).toContainText('secure browser session');
    await expect(page.locator('#acme-preflight-domains')).toBeHidden();
    expect(requests.length).toBe(3);
    expect(requests.every(request => request.method() === 'GET' && !request.headers().authorization)).toBe(true);
    expect(await page.evaluate(() => localStorage.length + sessionStorage.length)).toBe(0);
});

test('certificate snapshot keeps keyboard focus and loading announcements available', async ({ page }) => {
    await open(page, 'auditor');
    const snapshot = page.getByRole('region', { name: 'Certificate domain snapshot' });
    const input = snapshot.getByRole('textbox', { name: 'Site ID' });
    const submit = snapshot.getByRole('button', { name: 'Load domain snapshot' });
    const status = snapshot.getByRole('status');
    await expect(status).toHaveAttribute('aria-live', 'polite');
    await expect(status).toHaveAttribute('aria-atomic', 'true');

    await input.fill('site-000');
    await page.keyboard.press('Tab');
    await expect(submit).toBeFocused();
    const focusColor = await submit.evaluate(button => getComputedStyle(button).outlineColor);
    const verified = await holdBoundaryResponse(page, '/api/v1/sites/site-000/preflight/acme-http01');
    await page.keyboard.press('Enter');
    await verified.started();
    try {
        await expect(submit).toBeDisabled();
        await expect(status).toHaveText('Loading certificate domain snapshot…');
        expect(await status.evaluate(element => ({
            focused: document.activeElement === element,
            busyAncestor: element.closest('[aria-busy="true"]')?.id ?? null,
        }))).toEqual({ focused: true, busyAncestor: null });
        await expect(submit).toHaveAttribute('aria-busy', 'true');
        await expect(status).toHaveCSS('outline-style', 'solid');
        await expect(status).toHaveCSS('outline-width', '3px');
        await expect(status).toHaveCSS('outline-color', focusColor);
        await page.keyboard.press('Shift+Tab');
        await expect(input).toBeFocused();
    } finally {
        await verified.finish();
    }
    await expect(status).toHaveAttribute('data-state', 'available');
    await expect(input).toBeFocused();

    await input.fill('site-001');
    const pending = await holdBoundaryResponse(page, '/api/v1/sites/site-001/preflight/acme-http01');
    await page.keyboard.press('Enter');
    await pending.started();
    try {
        await expect(status).toHaveAttribute('data-state', 'loading');
        await expect(input).toBeFocused();
    } finally {
        await pending.finish();
    }
    await expect(status).toContainText('Verify the site');
    await expect(input).toBeFocused();
    await expect(submit).toBeEnabled();
});

// Hold fetch itself and deliberately ignore AbortSignal. Completion waits for a page
// task so assertions observe loader and submit-handler microtasks, not just delivery.
async function holdTenantRead(page, kind) {
    await page.evaluate(kind => {
        const fetch = window.fetch.bind(window);
        window.heldTenantRead = null;
        window.fetch = (input, options) => {
            const url = new URL(input instanceof Request ? input.url : input, location.href);
            const matches = kind === 'acme' ? url.pathname.endsWith('/preflight/acme-http01') : url.pathname === '/api/v1/sites';
            if (!matches) return fetch(input, options);
            return new Promise(resolve => { window.heldTenantRead = { resolve, signal: options.signal }; });
        };
    }, kind);
    return {
        started: () => page.waitForFunction(() => window.heldTenantRead !== null),
        async finish(data) {
            await page.evaluate(async data => {
                window.heldTenantRead.resolve(new Response(JSON.stringify(data), { headers: { 'Content-Type': 'application/json' } }));
                await new Promise(resolve => setTimeout(resolve, 0));
            }, data);
        },
        async expectAborted() { expect(await page.evaluate(() => window.heldTenantRead.signal.aborted)).toBe(true); },
    };
}
const oldACMESnapshot = { site_id: 'site-000', domains: ['old.example.test'], challenge: 'http-01', snapshot_only: true, execution_enabled: false };
const oldSitesSnapshot = { sites: [{ site_id: 'site-000', primary_domain: 'old.example.test', ownership_state: 'verified' }], next_after: '' };
async function startACME(page) {
    await page.locator('#acme-preflight-id').fill('site-000');
    await page.locator('#acme-preflight-submit').click();
}
async function expectClearedACME(page) {
    await expect(page.locator('#acme-preflight-domains')).toBeHidden();
    await expect(page.locator('#acme-preflight-domains')).toBeEmpty();
    await expect(page.locator('#acme-preflight-submit')).toBeEnabled();
    await expect(page.locator('#acme-preflight-submit')).not.toHaveAttribute('aria-busy', 'true');
}

for (const trigger of ['input', 'blur', 'hidden', 'pagehide']) {
    for (const state of ['loaded', 'pending']) {
        test(`certificate snapshot clears ${state} state after ${trigger} and handles late completion`, async ({ page }) => {
            await open(page);
            const held = await holdTenantRead(page, 'acme');
            await startACME(page); await held.started();
            if (state === 'loaded') {
                await held.finish(oldACMESnapshot);
                await expect(page.locator('#acme-preflight-domains')).toHaveText('old.example.test');
            }
            if (trigger === 'input') await page.locator('#acme-preflight-id').fill('site-001');
            else await page.evaluate(trigger => {
                if (trigger === 'blur') window.dispatchEvent(new Event('blur'));
                else if (trigger === 'pagehide') window.dispatchEvent(new Event('pagehide'));
                else {
                    Object.defineProperty(document, 'hidden', { configurable: true, value: true });
                    document.dispatchEvent(new Event('visibilitychange'));
                }
            }, trigger);
            if (state === 'pending') { await held.expectAborted(); await held.finish(oldACMESnapshot); }
            await expectClearedACME(page);
            await expect(page.locator('#acme-preflight-status')).toHaveText('No certificate domain snapshot loaded.');
            await expect(page.locator('#acme-preflight-status')).toHaveAttribute('data-state', '');
        });
    }
}

test('ACME records cleared state after native pagehide during same-origin navigation', async ({ page }) => {
    // This proves browser-delivered pagehide cleanup during navigation only; it does not assert BFCache restoration.
    await open(page);
    await startACME(page);
    await expect(page.locator('#acme-preflight-status')).toHaveAttribute('data-state', 'available');
    await expect(page.locator('#acme-preflight-domains')).toHaveText('site-000.example.test');

    const storageKey = '__tong_acme_native_pagehide_state';
    const awayURL = new URL('/__playwright-pagehide-away', fixture.Primary).href;
    const fulfillAway = route => route.fulfill({
        status: 200,
        contentType: 'text/html',
        body: '<!doctype html><html><head><title>Controlled navigation destination</title></head><body><main>Controlled navigation destination</main></body></html>',
    });
    await page.route(awayURL, fulfillAway);
    try {
        await page.evaluate(({ key, href }) => {
            sessionStorage.removeItem(key);
            const observePagehide = event => {
                const domains = document.querySelector('#acme-preflight-domains');
                const status = document.querySelector('#acme-preflight-status');
                const button = document.querySelector('#acme-preflight-submit');
                sessionStorage.setItem(key, JSON.stringify({
                    observed: true,
                    trusted: event.isTrusted,
                    domainsHidden: domains?.hidden,
                    domainsText: domains?.textContent,
                    statusText: status?.textContent,
                    statusState: status?.dataset.state,
                    buttonDisabled: button?.disabled,
                    buttonBusy: button?.getAttribute('aria-busy'),
                }));
            };
            window.__tongACMENativePagehideObserver = observePagehide;
            window.addEventListener('pagehide', observePagehide);

            const link = document.createElement('a');
            link.id = 'tong-acme-pagehide-navigation-away';
            link.href = href;
            link.textContent = 'Continue to controlled destination';
            document.body.append(link);
        }, { key: storageKey, href: awayURL });

        await page.locator('#tong-acme-pagehide-navigation-away').click();
        await expect(page).toHaveURL(awayURL);
        await expect(page.locator('main')).toHaveText('Controlled navigation destination');
        await page.goBack();
        await expect(page.locator('#jobs-panel')).toBeVisible();

        const recorded = await page.evaluate(key => {
            const value = sessionStorage.getItem(key);
            sessionStorage.removeItem(key);
            window.removeEventListener('pagehide', window.__tongACMENativePagehideObserver);
            delete window.__tongACMENativePagehideObserver;
            return value ? JSON.parse(value) : null;
        }, storageKey);
        expect(recorded).toEqual({
            observed: true,
            trusted: true,
            domainsHidden: true,
            domainsText: '',
            statusText: 'No certificate domain snapshot loaded.',
            statusState: '',
            buttonDisabled: false,
            buttonBusy: null,
        });
    } finally {
        await page.unroute(awayURL, fulfillAway);
    }
});

for (const outcome of ['success', '401', '403', '404']) {
    for (const state of ['loaded', 'pending']) {
        test(`Sites ${outcome} reload invalidates ${state} ACME state across sessions`, async ({ page }) => {
            await open(page);
            await loadSites(page);
            const held = await holdTenantRead(page, 'acme');
            await startACME(page); await held.started();
            if (state === 'loaded') {
                await held.finish(oldACMESnapshot);
                await expect(page.locator('#acme-preflight-domains')).toHaveText('old.example.test');
            }
            await page.context().clearCookies();
            if (outcome !== '401') await page.context().addCookies([{ name: '__Host-tong_session', value: fixture.Tokens.carol, url: fixture.Primary, secure: true, httpOnly: true, sameSite: 'Strict' }]);
            if (outcome === '403' || outcome === '404') await page.route('**/api/v1/sites?**', route => route.fulfill({ status: Number(outcome), contentType: 'application/json', body: '{}' }));
            await loadSites(page);
            await expect(page.locator('#sites-status')).toHaveAttribute('data-state', outcome === 'success' ? 'available' : 'unavailable');
            await expect(page.locator('#acme-preflight-id')).toHaveValue('');
            if (outcome === 'success') await expect(page.locator('#sites-list')).toContainText('other.example.test');
            else await expect(page.locator('#sites-list')).toBeEmpty();
            if (state === 'pending') { await held.expectAborted(); await held.finish(oldACMESnapshot); }
            await expectClearedACME(page);
            await expect(page.locator('#acme-preflight-status')).toHaveText('No certificate domain snapshot loaded.');
        });
    }
}

for (const status of [401, 403, 404]) {
    for (const state of ['loaded', 'pending']) {
        test(`Sites ${status} denial clears ${state} ACME begun during reload`, async ({ page }) => {
            await open(page);
            let release, started;
            const ready = new Promise(resolve => { started = resolve; });
            const heldSites = new Promise(resolve => { release = resolve; });
            await page.route('**/api/v1/sites?**', async route => {
                started(); await heldSites;
                await route.fulfill({ status, contentType: 'application/json', body: '{}' });
            });
            const held = await holdTenantRead(page, 'acme');
            try {
                await page.locator('#sites-load').click(); await ready;
                await startACME(page); await held.started();
                if (state === 'loaded') {
                    await held.finish(oldACMESnapshot);
                    await expect(page.locator('#acme-preflight-domains')).toHaveText('old.example.test');
                }
                release();
                await expect(page.locator('#sites-status')).toHaveAttribute('data-state', 'unavailable');
                if (state === 'pending') { await held.expectAborted(); await held.finish(oldACMESnapshot); }
                await expectClearedACME(page);
                await expect(page.locator('#acme-preflight-status')).toHaveText('No certificate domain snapshot loaded.');
            } finally { release(); }
        });
    }
}

for (const status of [401, 403, 404]) {
    for (const state of ['loaded', 'pending']) {
        test(`ACME ${status} denial invalidates ${state} Sites state and late responses`, async ({ page }) => {
            await open(page);
            const held = await holdTenantRead(page, 'sites');
            await page.locator('#sites-load').click(); await held.started();
            if (state === 'loaded') {
                await held.finish(oldSitesSnapshot);
                await expect(page.locator('#sites-list')).toContainText('old.example.test');
            }
            await page.context().clearCookies();
            if (status === 404) await page.context().addCookies([{ name: '__Host-tong_session', value: fixture.Tokens.carol, url: fixture.Primary, secure: true, httpOnly: true, sameSite: 'Strict' }]);
            if (status === 403) await page.route('**/preflight/acme-http01', route => route.fulfill({ status, contentType: 'application/json', body: '{"private":"private-canary"}' }));
            await startACME(page);
            await expect(page.locator('#acme-preflight-status')).toHaveAttribute('data-state', 'unavailable');
            await expect(page.locator('#sites-status')).toHaveAttribute('data-state', 'unavailable');
            if (state === 'pending') { await held.expectAborted(); await held.finish(oldSitesSnapshot); }
            await expect(page.locator('#sites-list')).toBeEmpty();
            await expect(page.locator('#sites-pagination')).toBeHidden();
            await expect(page.locator('#site-details')).toBeHidden();
            await expectClearedACME(page);
            await expect(page.locator('#sites-status')).not.toContainText('private-canary');
            if (status === 404) await expect(page.locator('#sites-status')).toHaveText('This site is not available in your workspace.');
        });
    }
}

test('fixture cleanup handles failed spawn and a child already terminated by signal', async () => {
    const missing = spawn(join(tmpdir(), 'tong-ui-missing-' + randomUUID(), 'fixture'), [], {
        stdio: 'ignore', windowsHide: true,
    });
    await once(missing, 'error');
    await stopChild(missing);

    const signaled = spawn(process.execPath, ['-e', 'setInterval(() => {}, 1000)'], {
        stdio: ['pipe', 'ignore', 'ignore'], windowsHide: true,
    });
    try {
        await once(signaled, 'spawn');
        signaled.kill('SIGKILL');
        expect(await waitForExit(signaled, 3000)).toBe(true);
        expect(signaled.exitCode).toBeNull();
        expect(signaled.signalCode).toBe('SIGKILL');
        await expect(stopChild(signaled)).rejects.toThrow('Browser fixture failed');
    } finally {
        if (!hasExited(signaled)) {
            signaled.kill('SIGKILL');
            if (!await waitForExit(signaled, 3000)) throw new Error('Cleanup regression child did not exit');
        }
    }
});

async function open(page, identity = 'alice', base = fixture.Primary) {
    await page.context().route('**/*', route => {
        const origin = new URL(route.request().url()).origin;
        if ([fixture.Primary, fixture.Unconfigured, fixture.NoJobs, fixture.Files].includes(origin)) return route.continue();
        return route.abort('blockedbyclient');
    });
    if (identity) await page.context().addCookies([{
        name: '__Host-tong_session', value: fixture.Tokens[identity], url: base,
        secure: true, httpOnly: true, sameSite: 'Strict',
    }]);
    await page.goto(base);
    await expect(page.locator('#jobs-panel')).toBeVisible();
}

test('Home search reaches read-only Jobs, Files and Sites by keyboard without loading tenant data on a phone', async ({ page }) => {
    const viewport = { width: 320, height: 640 };
    const tenantRequests = [];
    await page.setViewportSize(viewport);
    page.on('request', request => {
        const pathname = new URL(request.url()).pathname;
        if (/^\/api\/v1\/(?:files|sites|jobs|me\/jobs)(?:\/|$)/.test(pathname)) tenantRequests.push(pathname);
    });
    await open(page);

    for (const theme of ['light', 'dark']) {
        if (theme === 'dark') await page.locator('#theme').click();
        const shortcutsAxe = await new AxeBuilder({ page })
            .include('.available-modules')
            .withTags(['wcag2a', 'wcag2aa'])
            .analyze();
        expect(shortcutsAxe.violations.map(({ id }) => id), `${theme} theme`).toEqual([]);
    }

    for (const [query, label, target] of [
        ['Files', 'File Explorer · Read-only', '#files-explorer-title'],
        ['Sites', 'Sites · Read-only', '#sites-title'],
        ['Jobs', 'Jobs · Read-only', '#jobs-title'],
    ]) {
        const search = page.getByRole('searchbox', { name: 'Search features' });
        await search.fill(query);
        const link = page.getByRole('link', { name: label, exact: true });
        await expect(link).toBeVisible();
        await page.keyboard.press('Tab');
        await expect(link).toBeFocused();
        await page.keyboard.press('Enter');
        const heading = page.locator(target);
        await expect(heading).toBeFocused();
        await expect(heading).toHaveCSS('outline-style', 'solid');
        await expect(heading).toHaveCSS('outline-width', '3px');
        await expect(page).toHaveURL(new RegExp(`#${target.slice(1)}$`));
    }
    expect(tenantRequests).toEqual([]);
});

async function load(page) {
    await page.locator('#jobs-refresh').click();
    await expect(page.locator('#jobs-status')).not.toHaveAttribute('data-state', 'loading');
}

async function loadSites(page) {
    await page.locator('#sites-load').click();
    await expect(page.locator('#sites-status')).not.toHaveAttribute('data-state', 'loading');
}

async function expectDetachedSitePreviewButtonIsInert(page, button) {
    expect(await button.evaluate(node => node.isConnected)).toBe(false);
    await expect(page.locator('#site-preview-id')).toHaveValue('');
    await button.evaluate(node => node.click());
    await expect(page.locator('#site-preview-id')).toHaveValue('');
    await button.dispose();
}

test('real site catalog pages stay tenant scoped and selection fills preview', async ({ page }) => {
    await open(page, 'auditor');
    await loadSites(page);
    await expect(page.locator('#sites-status')).toHaveAttribute('data-state', 'available');
    await expect(page.locator('#sites-list li')).toHaveCount(50);
    await expect(page.locator('#sites-list')).toContainText('site-000.example.test');
    await expect(page.locator('#sites-list')).not.toContainText('other.example.test');
    await expect(page.locator('#sites-previous')).toBeDisabled();
    await page.locator('#sites-next').click();
    await expect(page.locator('#sites-page')).toHaveText('Page 2');
    await expect(page.locator('#sites-list li')).toHaveCount(11);
    await expect(page.locator('#sites-list')).toContainText('site-060.example.test');
    await page.locator('#sites-previous').click();
    await expect(page.locator('#sites-page')).toHaveText('Page 1');
    await page.getByRole('button', { name: 'Use site-000 for preview' }).click();
    await expect(page.locator('#site-preview-id')).toHaveValue('site-000');
    await expect(page.locator('#site-preview-id')).toBeFocused();
    await page.context().clearCookies();
    await page.context().addCookies([{ name: '__Host-tong_session', value: fixture.Tokens.carol, url: fixture.Primary, secure: true, httpOnly: true, sameSite: 'Strict' }]);
    await loadSites(page);
    await expect(page.locator('#sites-list li')).toHaveCount(1);
    await expect(page.locator('#sites-list')).toContainText('other.example.test');
    await expect(page.locator('#sites-list')).not.toContainText('site-000.example.test');
});

test('site details preserves keyboard and pointer focus through loading and close', async ({ page }) => {
    await open(page, 'alice');
    await loadSites(page);
    const first = page.getByRole('button', { name: 'View details for site-000' });
    const second = page.getByRole('button', { name: 'View details for site-001' });
    const panel = page.locator('#site-details');
    const heading = panel.getByRole('heading', { level: 3 });
    const close = panel.getByRole('button', { name: 'Close details' });
    await expect(first).toHaveAttribute('aria-expanded', 'false');
    await expect(second).toHaveAttribute('aria-expanded', 'false');

    const pointerRead = await holdBoundaryResponse(page, '/api/v1/sites/site-000');
    await first.click();
    await pointerRead.started();
    try {
        await expect(page.locator('#site-details-status')).toHaveText('Loading site details…');
        await expect(first).toBeFocused();
        await expect(first).toHaveAttribute('aria-expanded', 'true');
        await page.keyboard.press('Escape');
        await expect(panel).toBeVisible();
        await expect(first).toHaveAttribute('aria-expanded', 'true');
        await expect(first).toBeFocused();
    } finally {
        await pointerRead.finish();
    }
    await expect(heading).toHaveText('Site details: site-000');
    await expect(heading).toBeFocused();
    await page.keyboard.press('Escape');
    await expect(panel).toBeHidden();
    await expect(first).toHaveAttribute('aria-expanded', 'false');
    await expect(first).toBeFocused();

    await page.keyboard.press('Tab');
    await page.keyboard.press('Tab');
    await expect(second).toBeFocused();
    const focusColor = await second.evaluate(button => getComputedStyle(button).outlineColor);
    const keyboardRead = await holdBoundaryResponse(page, '/api/v1/sites/site-001');
    await page.keyboard.press('Enter');
    await keyboardRead.started();
    try {
        await expect(second).toHaveAttribute('aria-expanded', 'true');
        await expect(heading).toBeFocused();
        await expect(heading).toHaveCSS('outline-style', 'solid');
        await expect(heading).toHaveCSS('outline-width', '3px');
        await expect(heading).toHaveCSS('outline-offset', '3px');
        await expect(heading).toHaveCSS('outline-color', focusColor);
        await page.keyboard.press('Tab');
        await expect(close).toBeFocused();
    } finally {
        await keyboardRead.finish();
    }
    await expect(heading).toHaveText('Site details: site-001');
    await expect(close).toBeFocused();
    await page.keyboard.press('Space');
    await expect(panel).toBeHidden();
    await expect(second).toHaveAttribute('aria-expanded', 'false');
    await expect(second).toBeFocused();

    const secondPreview = page.getByRole('button', { name: 'Use site-001 for preview' });
    const movingRead = await holdBoundaryResponse(page, '/api/v1/sites/site-001');
    await second.click();
    await movingRead.started();
    try {
        await page.keyboard.press('Tab');
        await expect(secondPreview).toBeFocused();
    } finally {
        await movingRead.finish();
    }
    await expect(heading).toHaveText('Site details: site-001');
    await expect(secondPreview).toBeFocused();
    const reload = page.getByRole('button', { name: 'Load sites' });
    await reload.click();
    await expect(panel).toBeHidden();
    await expect(reload).toBeFocused();
});

test('site details use actual catalog and discard stale or unauthorized responses', async ({ page }) => {
    await open(page, 'alice');
    await loadSites(page);
    await page.getByRole('button', { name: 'View details for site-000' }).click();
    await expect(page.locator('#site-details-title')).toHaveText('Site details: site-000');
    await expect(page.locator('#site-details-fields')).toContainText('sites/site-000/public');
    await expect(page.locator('#site-details-domains')).toContainText('site-000.example.test');
    await expect(page.locator('#site-details-status')).toContainText('does not confirm');
    await page.locator('#site-details-close').click();
    await expect(page.locator('#site-details')).toBeHidden();
    await expect(page.locator('#site-details-fields')).toBeEmpty();

    // Hold one real-handler request, then switch to another site; any late
    // response must not overwrite the newly selected site.
    let markHeld, releaseHeld, markFinished;
    const held = new Promise(resolve => { markHeld = resolve; });
    const release = new Promise(resolve => { releaseHeld = resolve; });
    const finished = new Promise(resolve => { markFinished = resolve; });
    await page.route('**/api/v1/sites/site-000', async route => {
        markHeld();
        await release;
        try { await route.continue(); } catch { /* aborted request */ }
        markFinished();
    });
    await page.getByRole('button', { name: 'View details for site-000' }).click();
    await held;
    await page.getByRole('button', { name: 'View details for site-001' }).click();
    await expect(page.locator('#site-details-title')).toHaveText('Site details: site-001');
    releaseHeld();
    await finished;
    await expect(page.locator('#site-details-title')).toHaveText('Site details: site-001');
    await page.unroute('**/api/v1/sites/site-000');

    let markRefreshHeld, releaseRefreshHeld, markRefreshFinished;
    const refreshHeld = new Promise(resolve => { markRefreshHeld = resolve; });
    const refreshRelease = new Promise(resolve => { releaseRefreshHeld = resolve; });
    const refreshFinished = new Promise(resolve => { markRefreshFinished = resolve; });
    await page.route('**/api/v1/sites/site-000', async route => {
        markRefreshHeld();
        await refreshRelease;
        try { await route.continue(); } catch { /* aborted request */ }
        markRefreshFinished();
    });
    await page.getByRole('button', { name: 'View details for site-000' }).click();
    await refreshHeld;
    await loadSites(page);
    releaseRefreshHeld();
    await refreshFinished;
    await expect(page.locator('#site-details')).toBeHidden();
    await expect(page.locator('#site-details-fields')).toBeEmpty();
    await page.unroute('**/api/v1/sites/site-000');

    // Only denial responses are intercepted; catalog and successful detail
    // requests above used the actual handler and SQLite session.
    for (const status of [401, 403]) {
        await expect(page.locator('#sites-status')).toHaveAttribute('data-state', 'available');
        const priorPreview = await page.getByRole('button', { name: 'Use site-000 for preview' }).evaluateHandle(button => button);
        await page.route('**/api/v1/sites/site-000', route => route.fulfill({ status, body: '' }));
        await page.getByRole('button', { name: 'View details for site-000' }).click();
        await expect(page.locator('#sites-status')).toHaveAttribute('data-state', 'unavailable');
        await expect(page.locator('#sites-status')).toHaveText(status === 401
            ? 'A secure browser session is required to view sites.' : 'Your account cannot view sites.');
        await expect(page.locator('#site-details')).toBeHidden();
        await expect(page.locator('#site-details-fields')).toBeEmpty();
        await expect(page.locator('#sites-list li')).toHaveCount(0);
        await expectDetachedSitePreviewButtonIsInert(page, priorPreview);
        await page.unroute('**/api/v1/sites/site-000');
        if (status === 401) await loadSites(page);
    }
});

test('real site details follow tenant and session changes', async ({ page }) => {
    await open(page, 'alice');
    await loadSites(page);
    await expect(page.locator('#sites-status')).toHaveAttribute('data-state', 'available');
    await expect(page.locator('#sites-pagination')).toBeVisible();
    await page.getByRole('button', { name: 'View details for site-000' }).click();
    await expect(page.locator('#site-details-fields')).toContainText('sites/site-000/public');
    await page.locator('#site-databases-load').click();
    await expect(page.locator('#site-databases-list')).toContainText('db-a');
    await expect(page.locator('#site-databases-pagination')).toBeVisible();
    const preview = await holdSitePreviewBodies(page, ['site-000']);
    await page.getByRole('button', { name: 'Use site-000 for preview' }).click();
    await page.locator('#site-preview-submit').click();
    await preview.finish('site-000', 'Prior workspace preview');
    await expect(page.locator('#site-preview-output')).toBeVisible();
    await expect(page.locator('#site-preview-output')).toHaveText('Prior workspace preview');

    await page.context().clearCookies();
    await page.context().addCookies([{ name: '__Host-tong_session', value: fixture.Tokens.carol, url: fixture.Primary, secure: true, httpOnly: true, sameSite: 'Strict' }]);
    const staleDetail = page.waitForResponse(response =>
        response.url() === fixture.Primary + '/api/v1/sites/site-000' && response.request().method() === 'GET');
    await page.getByRole('button', { name: 'View details for site-000' }).click();
    expect((await staleDetail).status()).toBe(404);
    await expect(page.locator('#sites-status')).toHaveAttribute('data-state', 'unavailable');
    await expect(page.locator('#sites-status')).toHaveText('This site is not available in your workspace.');
    await expect(page.locator('#sites-list')).toBeEmpty();
    await expect(page.locator('#sites-pagination')).toBeHidden();
    await expect(page.locator('#sites-page')).toBeEmpty();
    await expect(page.locator('#site-details')).toBeHidden();
    await expect(page.locator('#site-details-fields')).toBeEmpty();
    await expect(page.locator('#site-details-domains')).toBeEmpty();
    await expect(page.locator('#site-databases-list')).toBeEmpty();
    await expect(page.locator('#site-databases-pagination')).toBeHidden();
    await expect(page.locator('#site-databases-page')).toBeEmpty();
    await expect(page.locator('#site-databases-load')).toBeDisabled();
    await expect(page.locator('#site-preview-id')).toHaveValue('');
    await expect(page.locator('#site-preview-output')).toBeHidden();
    await expect(page.locator('#site-preview-output')).toBeEmpty();
    await expect(page.locator('#site-preview-status')).toHaveText('No preview loaded.');

    await loadSites(page);
    await expect(page.locator('#site-details')).toBeHidden();
    await expect(page.locator('#sites-list')).toContainText('other.example.test');
    await expect(page.locator('#sites-list')).not.toContainText('site-000.example.test');
    await page.getByRole('button', { name: 'View details for other-site' }).click();
    await expect(page.locator('#site-details-title')).toHaveText('Site details: other-site');
    await expect(page.locator('#site-details-fields')).toContainText('sites/other-site/public');
    const crossTenantStatus = await page.evaluate(async () => (await fetch('/api/v1/sites/site-000', { credentials: 'same-origin' })).status);
    expect(crossTenantStatus).toBe(404);
    await page.context().clearCookies();
    await page.getByRole('button', { name: 'View details for other-site' }).click();
    await expect(page.locator('#sites-status')).toHaveAttribute('data-state', 'unavailable');
    await expect(page.locator('#sites-status')).toHaveText('A secure browser session is required to view sites.');
    await expect(page.locator('#site-details')).toBeHidden();
    await expect(page.locator('#site-details-fields')).toBeEmpty();
    await expect(page.locator('#sites-list li')).toHaveCount(0);
});

test('a held preview and a detached row stay cleared after a cross-tenant Site Details 404', async ({ page }) => {
    await open(page, 'alice');
    await loadSites(page);
    const usePreview = page.getByRole('button', { name: 'Use site-000 for preview' });
    const priorButton = await usePreview.evaluateHandle(button => button);
    const preview = await holdSitePreviewBodies(page, ['site-000']);
    const submit = page.locator('#site-preview-submit');
    const output = page.locator('#site-preview-output');
    const status = page.locator('#site-preview-status');
    const expectClearedPreview = async () => {
        await expect(page.locator('#site-preview-id')).toHaveValue('');
        await expect(output).toBeHidden();
        await expect(output).toBeEmpty();
        await expect(status).toHaveText('No preview loaded.');
        await expect(status).toHaveAttribute('data-state', '');
        await expect(submit).toBeEnabled();
        await expect(submit).not.toHaveAttribute('aria-busy', 'true');
    };

    await usePreview.click();
    await submit.click();
    await preview.finish('site-000', 'First workspace preview');
    await expect(output).toHaveText('First workspace preview');
    await submit.click();
    await preview.waitForRead('site-000');
    await expect(status).toHaveAttribute('data-state', 'loading');
    await expect(submit).toBeDisabled();

    await page.context().clearCookies();
    await page.context().addCookies([{ name: '__Host-tong_session', value: fixture.Tokens.carol, url: fixture.Primary, secure: true, httpOnly: true, sameSite: 'Strict' }]);
    const denial = page.waitForResponse(reply =>
        reply.url() === fixture.Primary + '/api/v1/sites/site-000' && reply.request().method() === 'GET');
    await page.getByRole('button', { name: 'View details for site-000' }).click();
    expect((await denial).status()).toBe(404);
    await expect(page.locator('#sites-status')).toHaveAttribute('data-state', 'unavailable');
    await expect(page.locator('#sites-list')).toBeEmpty();
    await expectClearedPreview();

    await preview.finish('site-000', 'Late workspace preview');
    await expectClearedPreview();
    await expectDetachedSitePreviewButtonIsInert(page, priorButton);
    await expectClearedPreview();
    await expect(page.locator('#sites-status')).toHaveText('This site is not available in your workspace.');
});

test('real site prefix filtering pages and remains tenant scoped', async ({ page }) => {
    const requests = [];
    page.on('request', request => {
        const url = new URL(request.url());
        if (url.pathname === '/api/v1/sites') requests.push({ prefix: url.searchParams.get('prefix'), after: url.searchParams.get('after') });
    });
    await open(page, 'alice');
    await loadSites(page);
    await page.locator('#sites-prefix').fill('site-0');
    await page.getByRole('button', { name: 'Filter sites' }).click();
    await expect(page.locator('#sites-list li')).toHaveCount(50);
    await expect(page.locator('#sites-list')).toContainText('site-000.example.test');
    await page.locator('#sites-next').click();
    await expect(page.locator('#sites-page')).toHaveText('Page 2');
    await expect(page.locator('#sites-list li')).toHaveCount(11);
    await expect(page.locator('#sites-list')).toContainText('site-060.example.test');
    await page.locator('#sites-prefix').fill('site-05');
    await page.getByRole('button', { name: 'Filter sites' }).click();
    await expect(page.locator('#sites-list li')).toHaveCount(10);
    await expect(page.locator('#sites-list')).toContainText('site-050.example.test');
    await expect(page.locator('#sites-list')).not.toContainText('site-060.example.test');
    expect(requests).toEqual([
        { prefix: null, after: null }, { prefix: 'site-0', after: null },
        { prefix: 'site-0', after: 'site-049' }, { prefix: 'site-05', after: null },
    ]);
    await page.context().clearCookies();
    await page.context().addCookies([{ name: '__Host-tong_session', value: fixture.Tokens.carol, url: fixture.Primary, secure: true, httpOnly: true, sameSite: 'Strict' }]);
    await page.locator('#sites-prefix').fill('other');
    await page.getByRole('button', { name: 'Filter sites' }).click();
    await expect(page.locator('#sites-list li')).toHaveCount(1);
    await expect(page.locator('#sites-list')).toContainText('other.example.test');
    await expect(page.locator('#sites-list')).not.toContainText('site-050.example.test');
    await page.context().clearCookies();
    await page.getByRole('button', { name: 'Filter sites' }).click();
    await expect(page.locator('#sites-status')).toHaveAttribute('data-state', 'unavailable');
    await expect(page.locator('#sites-list li')).toHaveCount(0);
});

test('site database catalog follows real tenant sessions and discards stale reads', async ({ page }) => {
    await open(page, 'alice');
    await loadSites(page);
    const select = async name => {
        await page.getByRole('button', { name: `View details for ${name}` }).click();
        await expect(page.locator('#site-details-title')).toHaveText(`Site details: ${name}`);
        await expect(page.locator('#site-databases-load')).toBeEnabled();
    };
    await select('site-000');
    await page.locator('#site-databases-load').click();
    await expect(page.locator('#site-databases-list')).toContainText('db-a');
    await expect(page.locator('#site-databases-list')).not.toContainText('db-b');
    await expect(page.locator('#site-databases-status')).toContainText('provisioning is not confirmed');
    let markHeld, releaseHeld, markFinished;
    const held = new Promise(resolve => { markHeld = resolve; });
    const release = new Promise(resolve => { releaseHeld = resolve; });
    const finished = new Promise(resolve => { markFinished = resolve; });
    await page.route('**/api/v1/sites/site-000/databases?**', async route => {
        markHeld(); await release;
        try { await route.continue(); } catch { /* aborted request */ }
        markFinished();
    });
    await page.locator('#site-databases-load').click();
    await held;
    await page.locator('#site-details-close').click();
    releaseHeld(); await finished;
    await expect(page.locator('#site-details')).toBeHidden();
    await expect(page.locator('#site-databases-list')).toBeEmpty();
    await page.unroute('**/api/v1/sites/site-000/databases?**');
    await page.context().clearCookies();
    await page.context().addCookies([{ name: '__Host-tong_session', value: fixture.Tokens.bob, url: fixture.Primary, secure: true, httpOnly: true, sameSite: 'Strict' }]);
    await loadSites(page); await select('site-000');
    await page.locator('#site-databases-load').click();
    await expect(page.locator('#site-databases-list')).toContainText('db-a');
    await page.context().clearCookies();
    await page.context().addCookies([{ name: '__Host-tong_session', value: fixture.Tokens.carol, url: fixture.Primary, secure: true, httpOnly: true, sameSite: 'Strict' }]);
    await loadSites(page); await select('other-site');
    await page.locator('#site-databases-load').click();
    await expect(page.locator('#site-databases-list')).toContainText('db-b');
    await expect(page.locator('#site-databases-list')).not.toContainText('db-a');
    const cross = await page.evaluate(async () => (await fetch('/api/v1/sites/site-000/databases', { credentials: 'same-origin' })).status);
    expect(cross).toBe(404);
    await page.context().clearCookies();
    await page.locator('#site-databases-load').click();
    await expect(page.locator('#sites-status')).toHaveAttribute('data-state', 'unavailable');
    await expect(page.locator('#sites-list li')).toHaveCount(0);
    await expect(page.locator('#site-details')).toBeHidden();
    await expect(page.locator('#site-databases-list')).toBeEmpty();
});

test('real site database pages remain tenant scoped across sessions', async ({ page }) => {
    const requests = [];
    const catalog = page.getByRole('region', { name: 'Database catalog' });
    const status = catalog.getByRole('status');
    const loadDatabases = catalog.getByRole('button', { name: 'Load database metadata' });
    const next = catalog.getByRole('button', { name: 'Next page' });
    const previous = catalog.getByRole('button', { name: 'Previous page' });
    const close = page.getByRole('button', { name: 'Close details' });
    page.on('request', request => {
        const url = new URL(request.url());
        if (url.pathname === '/api/v1/sites/site-000/databases') requests.push({ page: url.searchParams.get('page'), limit: url.searchParams.get('limit'), after: url.searchParams.get('after') });
    });
    await open(page, 'alice');
    await loadSites(page);
    await page.getByRole('button', { name: 'View details for site-000' }).click();
    await expect(loadDatabases).toBeEnabled();
    // Activate without moving focus from a control that stays available.
    await close.focus();
    await loadDatabases.evaluate(button => button.click());
    await expect(page.locator('#site-databases-list li')).toHaveCount(50);
    await expect(close).toBeFocused();
    await expect(page.locator('#site-databases-list')).toContainText('db-a');
    await expect(page.locator('#site-databases-list')).not.toContainText('db-b');
    await expect(previous).toBeDisabled();
    const first = await page.locator('#site-databases-list li').allTextContents();
    await page.keyboard.press('Shift+Tab');
    await expect(next).toBeFocused();
    const held = await holdBoundaryResponse(page, '/api/v1/sites/site-000/databases');
    await page.keyboard.press('Enter');
    await held.started();
    try {
        await expect(next).toBeHidden();
        await expect(status).toHaveText('Loading database metadata…');
        await expect(status).toBeFocused();
        await expect(status).toHaveCSS('outline-style', 'solid');
        await expect(status).toHaveCSS('outline-width', '3px');
        await page.keyboard.press('Tab');
        await expect(close).toBeFocused();
    } finally {
        await held.finish();
    }
    await expect(page.locator('#site-databases-page')).toHaveText('Page 2');
    await expect(close).toBeFocused();
    await expect(page.locator('#site-databases-list li')).toHaveCount(6);
    await expect(page.locator('#site-databases-list')).toContainText('db-p054');
    await expect(next).toBeDisabled();
    await page.keyboard.press('Shift+Tab');
    await expect(previous).toBeFocused();
    await page.keyboard.press('Space');
    await expect(page.locator('#site-databases-page')).toHaveText('Page 1');
    await expect(status).toBeFocused();
    expect(await page.locator('#site-databases-list li').allTextContents()).toEqual(first);
    expect(requests).toEqual([
        { page: '1', limit: '50', after: null },
        { page: '1', limit: '50', after: 'db-p048' },
        { page: '1', limit: '50', after: null },
    ]);
    await page.context().clearCookies();
    await page.context().addCookies([{ name: '__Host-tong_session', value: fixture.Tokens.carol, url: fixture.Primary, secure: true, httpOnly: true, sameSite: 'Strict' }]);
    await loadSites(page);
    await page.getByRole('button', { name: 'View details for other-site' }).click();
    await expect(loadDatabases).toBeEnabled();
    await page.keyboard.press('Tab');
    await expect(loadDatabases).toBeFocused();
    await page.keyboard.press('Enter');
    await expect(page.locator('#site-databases-list li')).toHaveCount(1);
    await expect(status).toBeFocused();
    await expect(page.locator('#site-databases-list')).toContainText('db-b');
    await expect(page.locator('#site-databases-list')).not.toContainText('db-a');
    await page.context().clearCookies();
    await loadDatabases.click();
    await expect(page.locator('#sites-status')).toHaveAttribute('data-state', 'unavailable');
    await expect(page.locator('#site-databases-list')).toBeEmpty();
    await expect(page.locator('#site-details')).toBeHidden();
});

test('site catalog empty and absent authentication states do not expose stale sites', async ({ page }) => {
    await open(page, 'siteempty');
    await loadSites(page);
    await expect(page.locator('#sites-status')).toHaveAttribute('data-state', 'empty');
    await expect(page.locator('#sites-list li')).toHaveCount(0);
    await page.context().clearCookies();
    await loadSites(page);
    await expect(page.locator('#sites-status')).toHaveAttribute('data-state', 'unavailable');
    await expect(page.locator('#sites-list li')).toHaveCount(0);
});

test('site configuration preview preserves keyboard focus on verified, unverified and signed-out reads', async ({ page }) => {
    await open(page, 'auditor');
    const preview = page.getByRole('region', { name: 'Site configuration preview' });
    const input = preview.getByRole('textbox', { name: 'Site ID' });
    const submit = preview.getByRole('button', { name: 'Load preview' });
    const status = preview.getByRole('status');
    const output = preview.getByRole('region', { name: 'Nginx configuration output', includeHidden: true });
    const responses = [];
    page.on('response', response => {
        const { pathname } = new URL(response.url());
        if (pathname.endsWith('/preview/nginx')) responses.push([pathname, response.status()]);
    });
    const verifiedPath = '/api/v1/sites/site-000/preview/nginx';
    const unverifiedPath = '/api/v1/sites/site-001/preview/nginx';
    await expect(status).toHaveAttribute('aria-live', 'polite');
    await expect(status).toHaveAttribute('aria-atomic', 'true');

    await input.fill('site-000');
    await page.keyboard.press('Tab');
    await expect(submit).toBeFocused();
    const focusColor = await submit.evaluate(button => getComputedStyle(button).outlineColor);
    const verified = await holdBoundaryResponse(page, verifiedPath);
    await page.keyboard.press('Space');
    await verified.started();
    try {
        await expect(submit).toBeDisabled();
        await expect(submit).toHaveAttribute('aria-busy', 'true');
        await expect(status).toHaveText('Loading read-only preview…');
        expect(await status.evaluate(element => element.closest('[aria-busy="true"]') === null)).toBe(true);
        await expect(status).toBeFocused();
        await expect(status).toHaveCSS('outline-style', 'solid');
        await expect(status).toHaveCSS('outline-width', '3px');
        await expect(status).toHaveCSS('outline-color', focusColor);
        await page.keyboard.press('Shift+Tab');
        await expect(input).toBeFocused();
    } finally {
        await verified.finish();
    }
    await expect(status).toHaveText('Preview loaded. Configuration has not been applied.');
    await expect(output).toContainText('server_name site-000.example.test;');
    await expect(input).toBeFocused();

    await input.fill('site-001');
    const unverified = await holdBoundaryResponse(page, unverifiedPath);
    await page.keyboard.press('Enter');
    await unverified.started();
    try {
        await expect(status).toHaveAttribute('data-state', 'loading');
        await expect(input).toBeFocused();
    } finally {
        await unverified.finish();
    }
    await expect(status).toHaveText('Verify the site’s primary domain before previewing its configuration.');
    await expect(output).toBeHidden();
    await expect(input).toBeFocused();

    await page.context().clearCookies();
    await input.fill('site-000');
    await page.keyboard.press('Tab');
    await expect(submit).toBeFocused();
    await page.keyboard.press('Enter');
    await expect(status).toHaveText('Sign in with a secure browser session to view this site preview.');
    await expect(status).toBeFocused();
    await expect(output).toBeHidden();
    expect(responses).toEqual([[verifiedPath, 200], [unverifiedPath, 409], [verifiedPath, 401]]);
});

async function holdSitePreviewBodies(page, siteIDs) {
    await page.evaluate(ids => {
        const fetch = window.fetch.bind(window);
        const paths = new Map(ids.map(id => [new URL(`/api/v1/sites/${id}/preview/nginx`, location.href).href, id]));
        window.pendingPreviewBodies = new Map();
        window.fetch = (input, options) => {
            const url = new URL(input instanceof Request ? input.url : input, location.href);
            const site = paths.get(url.href);
            if (!site) return fetch(input, options);
            const response = new Response('synthetic preview', { headers: { 'Content-Type': 'text/plain' } });
            response.text = () => new Promise(resolve => window.pendingPreviewBodies.set(site, resolve));
            return Promise.resolve(response);
        };
    }, siteIDs);

    const waitForRead = site => page.waitForFunction(id => window.pendingPreviewBodies.has(id), site);
    return {
        waitForRead,
        async finish(site, text) {
            await waitForRead(site);
            await page.evaluate(async ({ site, text }) => {
                window.pendingPreviewBodies.get(site)(text);
                window.pendingPreviewBodies.delete(site);
                // The body, loader and submit handler settle in microtasks before the next page task.
                await new Promise(resolve => setTimeout(resolve, 0));
            }, { site, text });
        },
    };
}

for (const outcome of ['success', '401', '403']) {
    for (const preview of ['loaded', 'pending']) {
        test(`tenant session change and ${outcome} Sites reload clears ${preview} preview`, async ({ page }) => {
            await open(page, 'alice');
            await loadSites(page);
            const bodies = await holdSitePreviewBodies(page, ['site-000']);
            await page.getByRole('button', { name: 'Use site-000 for preview' }).click();
            await page.locator('#site-preview-submit').click();
            await bodies.waitForRead('site-000');
            if (preview === 'loaded') {
                await bodies.finish('site-000', 'Previous tenant configuration');
                await expect(page.locator('#site-preview-output')).toBeVisible();
            }
            await page.context().clearCookies();
            if (outcome !== '401') {
                await page.context().addCookies([{ name: '__Host-tong_session', value: fixture.Tokens.carol, url: fixture.Primary, secure: true, httpOnly: true, sameSite: 'Strict' }]);
            }
            if (outcome === '403') {
                await page.route('**/api/v1/sites?**', route => route.fulfill({ status: 403, contentType: 'application/json', body: '{}' }));
            }
            await loadSites(page);
            await expect(page.locator('#sites-status')).toHaveAttribute('data-state', outcome === 'success' ? 'available' : 'unavailable');
            if (outcome === 'success') {
                await expect(page.locator('#sites-list')).toContainText('other.example.test');
            } else {
                await expect(page.locator('#sites-list')).toBeEmpty();
            }
            if (preview === 'pending') await bodies.finish('site-000', 'Late previous tenant configuration');
            await expectClearedSitePreview(page);
        });
    }
}

async function expectClearedSitePreview(page) {
    await expect(page.locator('#site-preview-id')).toHaveValue('');
    await expect(page.locator('#site-preview-output')).toBeHidden();
    await expect(page.locator('#site-preview-output')).toBeEmpty();
    await expect(page.locator('#site-preview-status')).toHaveText('No preview loaded.');
    await expect(page.locator('#site-preview-submit')).toBeEnabled();
    await expect(page.locator('#site-preview-submit')).not.toHaveAttribute('aria-busy', 'true');
}

for (const status of [401, 403]) {
    test(`Sites ${status} denial discards a preview begun during list reload`, async ({ page }) => {
        await open(page, 'alice');
        await loadSites(page);
        const bodies = await holdSitePreviewBodies(page, ['site-000']);
        let release, markHeld;
        const held = new Promise(resolve => { markHeld = resolve; });
        const released = new Promise(resolve => { release = resolve; });
        await page.route('**/api/v1/sites?**', async route => {
            markHeld(); await released;
            await route.fulfill({ status, contentType: 'application/json', body: '{}' });
        });
        await page.context().clearCookies();
        await page.locator('#sites-load').click(); await held;
        await page.locator('#site-preview-id').fill('site-000');
        await page.locator('#site-preview-submit').click();
        await bodies.waitForRead('site-000');
        release();
        await expect(page.locator('#sites-status')).toHaveAttribute('data-state', 'unavailable');
        await bodies.finish('site-000', 'Late configuration after list denial');
        await expectClearedSitePreview(page);
        await expect(page.locator('#sites-list')).toBeEmpty();
    });
}

for (const preview of ['loaded', 'pending']) {
    test(`cross-tenant database 404 without Sites reload clears catalog and ${preview} preview`, async ({ page }) => {
        await open(page, 'alice');
        await loadSites(page);
        await page.getByRole('button', { name: 'View details for site-000' }).click();
        await expect(page.locator('#site-databases-load')).toBeEnabled();
        await page.locator('#site-databases-load').click();
        await expect(page.locator('#site-databases-list')).toContainText('db-a');
        const bodies = await holdSitePreviewBodies(page, ['site-000']);
        await page.getByRole('button', { name: 'Use site-000 for preview' }).click();
        await page.locator('#site-preview-submit').click();
        await bodies.waitForRead('site-000');
        if (preview === 'loaded') {
            await bodies.finish('site-000', 'Previous tenant configuration');
            await expect(page.locator('#site-preview-output')).toBeVisible();
        }
        await page.context().clearCookies();
        await page.context().addCookies([{ name: '__Host-tong_session', value: fixture.Tokens.carol, url: fixture.Primary, secure: true, httpOnly: true, sameSite: 'Strict' }]);
        const response = page.waitForResponse(response => new URL(response.url()).pathname === '/api/v1/sites/site-000/databases');
        await page.locator('#site-databases-load').click();
        expect((await response).status()).toBe(404);
        await expect(page.locator('#sites-status')).toHaveText('This site is not available in your workspace.');
        if (preview === 'pending') await bodies.finish('site-000', 'Late previous tenant configuration');
        await expect(page.locator('#sites-status')).toHaveAttribute('data-state', 'unavailable');
        await expect(page.locator('#sites-list')).toBeEmpty();
        await expect(page.locator('#sites-pagination')).toBeHidden();
        await expect(page.locator('#site-details')).toBeHidden();
        await expect(page.locator('#site-details-fields')).toBeEmpty();
        await expect(page.locator('#site-databases-list')).toBeEmpty();
        await expect(page.locator('#site-databases-load')).toBeDisabled();
        await expectClearedSitePreview(page);
    });
}

test('selecting a different site suppresses a held stale preview response', async ({ page }) => {
    await open(page);
    await loadSites(page);
    const bodies = await holdSitePreviewBodies(page, ['site-000']);
    await page.getByRole('button', { name: 'Use site-000 for preview' }).click();
    await page.locator('#site-preview-submit').click();
    await bodies.waitForRead('site-000');
    await expect(page.locator('#site-preview-status')).toHaveAttribute('data-state', 'loading');
    await page.getByRole('button', { name: 'Use site-001 for preview' }).click();
    await expect(page.locator('#site-preview-id')).toHaveValue('site-001');
    await bodies.finish('site-000', 'synthetic old site configuration');
    await expect(page.locator('#site-preview-submit')).toBeEnabled();
    await expect(page.locator('#site-preview-submit')).not.toHaveAttribute('aria-busy', 'true');
    await expect(page.locator('#site-preview-output')).toBeHidden();
    await expect(page.locator('#site-preview-output')).toBeEmpty();
    await expect(page.locator('#site-preview-status')).toHaveText('No preview loaded.');
    await expect(page.locator('#site-preview-status')).toHaveAttribute('data-state', '');
});

test('manually editing the site ID clears a loaded preview and discards a pending response', async ({ page }) => {
    await open(page);
    const bodies = await holdSitePreviewBodies(page, ['loaded', 'stale']);
    const id = page.locator('#site-preview-id');
    const submit = page.locator('#site-preview-submit');
    const output = page.locator('#site-preview-output');
    const status = page.locator('#site-preview-status');
    await id.fill('loaded');
    await submit.click();
    await bodies.finish('loaded', 'Loaded configuration');
    await expect(output).toBeVisible();
    await expect(output).toHaveText('Loaded configuration');

    await id.fill('stale');
    await expect(output).toBeHidden();
    await expect(output).toBeEmpty();
    await expect(status).toHaveText('No preview loaded.');
    await submit.click();
    await bodies.waitForRead('stale');
    await expect(submit).toBeDisabled();

    await id.fill('current');
    await expect(status).toHaveText('No preview loaded.');
    await expect(submit).toBeEnabled();
    await bodies.finish('stale', 'Stale configuration');
    await expect(id).toHaveValue('current');
    await expect(output).toBeHidden();
    await expect(output).toBeEmpty();
    await expect(status).toHaveText('No preview loaded.');
    await expect(status).toHaveAttribute('data-state', '');
    await expect(submit).toBeEnabled();
    await expect(submit).not.toHaveAttribute('aria-busy', 'true');
});

test('finishing an older site preview keeps a newer request busy', async ({ page }) => {
    await open(page);
    const bodies = await holdSitePreviewBodies(page, ['stale', 'current']);
    const id = page.locator('#site-preview-id');
    const submit = page.locator('#site-preview-submit');
    const output = page.locator('#site-preview-output');
    const status = page.locator('#site-preview-status');
    await id.fill('stale');
    await submit.click();
    await bodies.waitForRead('stale');
    await id.fill('current');
    await expect(submit).toBeEnabled();
    await submit.click();
    await bodies.waitForRead('current');
    await expect(submit).toBeDisabled();
    await expect(submit).toHaveAttribute('aria-busy', 'true');
    await bodies.finish('stale', 'Stale configuration');
    await expect(output).toBeHidden();
    await expect(output).toBeEmpty();
    await expect(status).toHaveAttribute('data-state', 'loading');
    await expect(submit).toBeDisabled();
    await expect(submit).toHaveAttribute('aria-busy', 'true');

    await bodies.finish('current', 'Current configuration');
    await expect(output).toBeVisible();
    await expect(output).toHaveText('Current configuration');
    await expect(status).toHaveAttribute('data-state', 'available');
    await expect(submit).toBeEnabled();
    await expect(submit).not.toHaveAttribute('aria-busy', 'true');
});

test('actual TLS session shows only own SQL jobs, supports keyboard details and passes scoped accessibility checks', async ({ page, browser }) => {
    const methods = [];
    page.on('request', request => {
        if (new URL(request.url()).pathname.startsWith('/api/v1/jobs')) methods.push(request.method());
    });
    await open(page);
    await expect(page.locator('#jobs-list .job-entry')).toHaveCount(0);
    await load(page);
    await expect(page.locator('#jobs-list .job-entry')).toHaveCount(2);
    await expect(page.locator('#jobs-list')).toContainText(fixture.IDs.completed);
    await expect(page.locator('#jobs-list')).toContainText(fixture.IDs.queued);
    await expect(page.locator('#jobs-list')).not.toContainText(fixture.IDs.sameTenant);
    await expect(page.locator('#jobs-list')).not.toContainText(fixture.IDs.otherTenant);
    for (const id of [fixture.IDs.sameTenant, fixture.IDs.otherTenant]) {
        const status = await page.evaluate(async id => (await fetch(`/api/v1/jobs/${id}`, { credentials: 'same-origin' })).status, id);
        expect(status).toBe(404);
    }
    const button = page.locator(`button[data-job-id="${fixture.IDs.completed}"]`);
    await button.focus();
    await page.keyboard.press('Enter');
    await expect(page.locator('#job-detail-title')).toBeFocused();
    await expect(page.locator('#job-detail-status')).toHaveAttribute('data-state', 'available');
    await expect(page.locator('#job-detail-fields')).toContainText('completed');
    const axe = await new AxeBuilder({ page }).include('#jobs-panel').withTags(['wcag2a', 'wcag2aa']).analyze();
    expect(axe.violations.map(({ id, impact, nodes }) => ({ id, impact, nodes: nodes.map(node => ({ target: node.target, reason: node.failureSummary })) }))).toEqual([]);
    expect(methods.every(method => method === 'GET')).toBe(true);
    expect(await page.evaluate(() => localStorage.length + sessionStorage.length)).toBe(0);
    test.info().annotations.push({ type: 'browser', description: browser.version() });
    await page.screenshot({ path: test.info().outputPath('jobs-desktop.png'), fullPage: true });
});

test('Close job details returns keyboard focus to the current row, including after refresh', async ({ page }) => {
    await open(page);
    await load(page);
    const jobs = page.locator('#jobs-panel');
    const detail = jobs.locator('#job-detail');
    const status = detail.getByRole('status');
    const close = detail.getByRole('button', { name: 'Close job details' });
    const refresh = jobs.getByRole('button', { name: 'Refresh jobs' });
    const first = jobs.getByRole('button', { name: `View details for job ${fixture.IDs.completed}` });
    const second = jobs.getByRole('button', { name: `View details for job ${fixture.IDs.queued}` });
    const firstPath = `/api/v1/jobs/${fixture.IDs.completed}`;
    const secondPath = `/api/v1/jobs/${fixture.IDs.queued}`;
    const requests = [];
    page.on('request', request => {
        const { pathname } = new URL(request.url());
        if (pathname.startsWith('/api/v1/jobs')) requests.push(`${request.method()} ${pathname}`);
    });

    async function closeWithKeyboard(opener) {
        await expect(opener).toHaveAttribute('aria-pressed', 'true');
        await page.keyboard.press('Tab');
        await expect(close).toBeFocused();
        await expect(close).toHaveCSS('outline-style', 'solid');
        await page.keyboard.press('Space');
        await expect(detail).toBeHidden();
        await expect(opener).toHaveAttribute('aria-pressed', 'false');
        await expect(opener).toBeFocused();
    }

    await first.focus();
    await page.keyboard.press('Enter');
    await expect(status).toHaveAttribute('data-state', 'available');
    await closeWithKeyboard(first);

    const oldRow = await second.evaluateHandle(button => button);
    await second.click();
    await expect(status).toHaveAttribute('data-state', 'available');
    await refresh.click();
    await expect(jobs.locator('#jobs-status')).toHaveAttribute('data-state', 'available');
    await expect(detail).toBeHidden();
    await expect(refresh).toBeFocused();
    expect(await oldRow.evaluate(button => button.isConnected)).toBe(false);

    const held = await holdBoundaryResponse(page, secondPath);
    await second.focus();
    await page.keyboard.press('Enter');
    await held.started();
    try {
        await expect(status).toHaveAttribute('data-state', 'loading');
        await closeWithKeyboard(second);
    } finally {
        await held.finish();
    }
    await expect(detail).toBeHidden();
    await expect(detail.locator('dd')).toHaveCount(0);
    await expect(second).toBeFocused();

    await page.route(url => url.pathname === firstPath, route => route.fulfill({
        status: 503, contentType: 'application/json', body: '{"error":{"code":"jobs_unavailable"}}',
    }), { times: 1 });
    await first.click();
    await expect(status).toHaveAttribute('data-state', 'jobs_unavailable');
    await page.keyboard.press('Tab');
    await expect(detail.getByRole('button', { name: 'Retry loading details' })).toBeFocused();
    await closeWithKeyboard(first);
    expect(requests).toEqual([
        `GET ${firstPath}`, `GET ${secondPath}`, 'GET /api/v1/jobs', `GET ${secondPath}`, `GET ${firstPath}`,
    ]);
});

for (const viewport of [{ width: 390, height: 844 }, { width: 768, height: 1024 }]) {
    test(`job detail recovers by keyboard after a temporary backend failure at ${viewport.width}x${viewport.height}`, async ({ page }) => {
        await page.setViewportSize(viewport);
        await open(page);
        await load(page);

        const jobID = fixture.IDs.completed;
        const fixtureOrigin = new URL(fixture.Primary).origin;
        const detailPath = `/api/v1/jobs/${jobID}`;
        const title = page.locator('#job-detail-title');
        const retry = page.locator('#job-detail-retry');
        const status = page.locator('#job-detail-status');
        const fields = page.locator('#job-detail-fields');
        let detailRequests = 0;
        await page.route(url => url.origin === fixtureOrigin && url.pathname === detailPath, async route => {
            if (route.request().method() !== 'GET') {
                await route.continue();
                return;
            }
            detailRequests++;
            if (detailRequests === 1) {
                await route.fulfill({
                    status: 503,
                    contentType: 'application/json',
                    body: JSON.stringify({ error: { code: 'jobs_unavailable' } }),
                });
                return;
            }
            await route.continue();
        });

        await page.locator(`button[data-job-id="${jobID}"]`).focus();
        await page.keyboard.press('Enter');
        await expect(title).toBeFocused();
        await expect(status).toHaveAttribute('data-state', 'jobs_unavailable');
        await expect(status).toHaveText('Job storage is unavailable. Try again.');
        await expect(fields.locator('dd')).toHaveCount(0);
        await expect(retry).toBeVisible();
        await page.keyboard.press('Tab');
        await expect(retry).toBeFocused();
        await expect(retry).toHaveAccessibleName('Retry loading details');

        await page.keyboard.press('Enter');
        await expect(status).toHaveAttribute('data-state', 'available');
        await expect(fields).toContainText(jobID);
        await expect(fields).toContainText('completed');
        await expect(retry).toBeHidden();
        await expect(title).toBeFocused();
        expect(detailRequests).toBe(2);
    });
}

test('manual refresh announces observed same-user job state changes and supports dismissal', async ({ page }) => {
    await open(page);
    const job = {
        id: 'f'.repeat(32), tenant_id: 'tenant-a', requested_by: 'alice', kind: 'validation.noop', state: 'queued',
        idempotency_key: 'synthetic-notification-0001', created_at: '2026-10-28T01:00:00Z', updated_at: '2026-10-28T01:00:00Z',
    };
    let state = 'queued';
    await page.route(url => url.pathname === '/api/v1/jobs' && url.searchParams.has('limit'), route => route.fulfill({
        status: 200, contentType: 'application/json', body: JSON.stringify({ jobs: [{ ...job, state }], next_after: '' }),
    }));
    await load(page);
    await expect(page.locator('#jobs-notifications li')).toHaveCount(0);
    state = 'running';
    await load(page);
    await expect(page.locator('#jobs-notifications li')).toHaveCount(1);
    await expect(page.locator('#jobs-notifications')).toContainText('changed from queued to running');
    const dismiss = page.getByRole('button', { name: `Dismiss update for job ${job.id}` });
    await dismiss.focus();
    await page.keyboard.press('Enter');
    await expect(page.locator('#jobs-notifications li')).toHaveCount(0);
    await load(page);
    await expect(page.locator('#jobs-notifications li')).toHaveCount(0);
    state = 'completed';
    await load(page);
    await expect(page.locator('#jobs-notifications li')).toHaveCount(1);
    const held = await holdBoundaryResponse(page, '/api/v1/jobs');
    await page.locator('#jobs-refresh').click(); await held.started();
    await expect(page.locator('#jobs-notifications')).toBeEmpty();
    await held.finish();
    await expect(page.locator('#jobs-status')).not.toHaveAttribute('data-state', 'loading');
    await loadSites(page); await startACME(page);
    await expect(page.locator('#acme-preflight-status')).toHaveAttribute('data-state', 'available');
    await seedBoundaryFiles(page);
    const download = await holdBoundaryResponse(page, '/api/v1/files/content');
    await page.getByRole('button', { name: 'Download old-tenant.txt' }).click(); await download.started();
    await page.evaluate(() => { window.scopeDownloads = 0; URL.createObjectURL = () => { window.scopeDownloads++; return 'blob:unexpected'; }; });
    job.requested_by = 'bob';
    state = 'queued';
    await load(page);
    await download.finish();
    await expect(page.locator('#jobs-list')).toContainText(job.id);
    await expect(page.locator('#jobs-notifications li')).toHaveCount(0);
    await expect(page.locator('#sites-list')).toBeEmpty();
    await expectClearedACME(page);
    await expect(page.locator('#files-list')).toBeEmpty();
    await expect(page.locator('#files-preview-content')).toBeEmpty();
    expect(await page.evaluate(() => window.scopeDownloads)).toBe(0);
    state = 'failed';
    await load(page);
    await expect(page.locator('#jobs-notifications li')).toHaveCount(1);
    await page.setViewportSize({ width: 390, height: 844 });
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
    const axe = await new AxeBuilder({ page }).include('#jobs-panel').withTags(['wcag2a', 'wcag2aa']).analyze();
    expect(axe.violations.map(({ id }) => id)).toEqual([]);
});

test('keyboard dismissal keeps focus on another notice or the Jobs refresh control', async ({ page }) => {
    await open(page);
    const jobs = [
        {
            id: 'e'.repeat(32), tenant_id: 'tenant-a', requested_by: 'alice', kind: 'validation.noop', state: 'queued',
            idempotency_key: 'synthetic-notification-focus-0001', created_at: '2026-10-28T01:00:00Z', updated_at: '2026-10-28T01:00:00Z',
        },
        {
            id: 'f'.repeat(32), tenant_id: 'tenant-a', requested_by: 'alice', kind: 'validation.noop', state: 'queued',
            idempotency_key: 'synthetic-notification-focus-0002', created_at: '2026-10-28T01:00:00Z', updated_at: '2026-10-28T01:00:00Z',
        },
    ];
    const states = new Map(jobs.map(job => [job.id, job.state]));
    await page.route(url => url.pathname === '/api/v1/jobs' && url.searchParams.has('limit'), route => route.fulfill({
        status: 200, contentType: 'application/json',
        body: JSON.stringify({ jobs: jobs.map(job => ({ ...job, state: states.get(job.id) })), next_after: '' }),
    }));

    await load(page);
    for (const job of jobs) states.set(job.id, 'running');
    await load(page);
    await expect(page.locator('#jobs-notifications li')).toHaveCount(2);

    const firstDismiss = page.getByRole('button', { name: `Dismiss update for job ${jobs[0].id}` });
    const remainingDismiss = page.getByRole('button', { name: `Dismiss update for job ${jobs[1].id}` });
    await firstDismiss.focus();
    await page.keyboard.press('Enter');
    await expect(page.locator('#jobs-notifications li')).toHaveCount(1);
    await expect(remainingDismiss).toBeFocused();

    await page.keyboard.press('Enter');
    await expect(page.locator('#jobs-notifications li')).toHaveCount(0);
    await expect(page.locator('#jobs-refresh')).toBeFocused();
});

test('auditor reads their own job and an empty account has a truthful empty state', async ({ page }) => {
    await open(page, 'auditor');
    await load(page);
    await expect(page.locator('#jobs-list .job-entry')).toHaveCount(1);
    await expect(page.locator('#jobs-list')).toContainText(fixture.IDs.auditor);
    await expect(page.locator('#jobs-list')).not.toContainText(fixture.IDs.completed);
    await page.context().clearCookies();
    await page.context().addCookies([{ name: '__Host-tong_session', value: fixture.Tokens.empty, url: fixture.Primary, secure: true, httpOnly: true, sameSite: 'Strict' }]);
    await load(page);
    await expect(page.locator('#jobs-status')).toHaveAttribute('data-state', 'empty');
    await expect(page.locator('#jobs-list .job-entry')).toHaveCount(0);
});

test('real absent session, unconfigured auth and unavailable jobs expose no credential-entry flow', async ({ page }) => {
    await open(page, null);
    await load(page);
    await expect(page.locator('#jobs-status')).toHaveAttribute('data-state', 'session_required');
    await page.goto(fixture.Unconfigured);
    await load(page);
    await expect(page.locator('#jobs-status')).toHaveAttribute('data-state', 'auth_unconfigured');
    await page.context().addCookies([{ name: '__Host-tong_session', value: fixture.Tokens.alice, url: fixture.NoJobs, secure: true, httpOnly: true, sameSite: 'Strict' }]);
    await page.goto(fixture.NoJobs);
    await load(page);
    await expect(page.locator('#jobs-status')).toHaveAttribute('data-state', 'jobs_unconfigured');
    await expect(page.locator('#jobs-panel input')).toHaveCount(0);
});

test('expired access clears prior list and details using actual authentication', async ({ page }) => {
    await open(page);
    await load(page);
    await page.locator('button[data-job-id]').first().click();
    await expect(page.locator('#job-detail-status')).toHaveAttribute('data-state', 'available');
    await page.context().clearCookies();
    await page.locator('button[data-job-id]').first().click();
    await expect(page.locator('#jobs-status')).toHaveAttribute('data-state', 'session_required');
    await expect(page.locator('#jobs-list .job-entry')).toHaveCount(0);
    await expect(page.locator('#job-detail')).toBeHidden();
    await expect(page.locator('#jobs-refresh')).toBeFocused();
});

test('mobile jobs and details remain within viewport and accessible', async ({ page }) => {
    await page.setViewportSize({ width: 390, height: 844 });
    await open(page);
    await load(page);
    await page.locator('button[data-job-id]').first().click();
    await expect(page.locator('#job-detail-status')).toHaveAttribute('data-state', 'available');
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
    const axe = await new AxeBuilder({ page }).include('#jobs-panel').withTags(['wcag2a', 'wcag2aa']).analyze();
    expect(axe.violations.map(({ id, impact, nodes }) => ({ id, impact, nodes: nodes.map(node => ({ target: node.target, reason: node.failureSummary })) }))).toEqual([]);
    await page.screenshot({ path: test.info().outputPath('jobs-mobile.png'), fullPage: true });
});

test('dark theme job details pass scoped accessibility checks', async ({ page }) => {
    await open(page);
    await load(page);
    await page.locator('button[data-job-id]').first().click();
    await expect(page.locator('#job-detail-status')).toHaveAttribute('data-state', 'available');
    await page.locator('#theme').click();
    await expect(page.locator('html')).toHaveAttribute('data-theme', 'dark');
    const axe = await new AxeBuilder({ page }).include('#jobs-panel').withTags(['wcag2a', 'wcag2aa']).analyze();
    expect(axe.violations.map(({ id, impact, nodes }) => ({ id, impact, nodes: nodes.map(node => ({ target: node.target, reason: node.failureSummary })) }))).toEqual([]);
});

test('development notice link meets 4.5:1 text contrast in both themes', async ({ page }) => {
    await open(page, null);
    const link = page.locator('.notice a');
    await expect(link).toBeVisible();

    for (const theme of ['light', 'dark']) {
        await page.evaluate(themeName => { document.documentElement.dataset.theme = themeName; }, theme);
        const contrast = await link.evaluate(element => {
            const style = getComputedStyle(element);
            const parseRGB = value => {
                const match = value.match(/^rgba?\(\s*(\d+(?:\.\d+)?)\s*,\s*(\d+(?:\.\d+)?)\s*,\s*(\d+(?:\.\d+)?)(?:\s*,\s*(\d+(?:\.\d+)?))?\s*\)$/);
                if (!match) return null;
                const channels = match.slice(1, 4).map(Number);
                const alpha = match[4] === undefined ? 1 : Number(match[4]);
                if (channels.some(channel => channel < 0 || channel > 255) || alpha < 0 || alpha > 1) {
                    return null;
                }
                return { channels, alpha };
            };
            const foreground = parseRGB(style.color);
            const background = parseRGB(style.backgroundColor);
            if (!foreground || !background) return { colorsParsed: false };
            const renderingEffects = [];
            for (let node = element; node; node = node.parentElement) {
                const nodeStyle = getComputedStyle(node);
                renderingEffects.push({
                    opacity: Number(nodeStyle.opacity),
                    filter: nodeStyle.filter,
                    mixBlendMode: nodeStyle.mixBlendMode,
                });
            }
            const luminance = channels => channels.map(channel => {
                const normalized = channel / 255;
                return normalized <= 0.04045 ? normalized / 12.92 : ((normalized + 0.055) / 1.055) ** 2.4;
            }).reduce((sum, channel, index) => sum + channel * [0.2126, 0.7152, 0.0722][index], 0);
            const foregroundLuminance = luminance(foreground.channels);
            const backgroundLuminance = luminance(background.channels);
            return {
                colorsParsed: true,
                foregroundAlpha: foreground.alpha,
                backgroundAlpha: background.alpha,
                backgroundImage: style.backgroundImage,
                textShadow: style.textShadow,
                renderingEffects,
                ratio: (Math.max(foregroundLuminance, backgroundLuminance) + 0.05)
                    / (Math.min(foregroundLuminance, backgroundLuminance) + 0.05),
            };
        });
        // This contrast calculation is exact only while the text, chip surface,
        // and ancestor compositing remain opaque, and colors use parsed rgb().
        expect(contrast.colorsParsed, theme + ' theme RGB color format').toBe(true);
        expect(contrast.foregroundAlpha, theme + ' theme foreground opacity').toBe(1);
        expect(contrast.backgroundAlpha, theme + ' theme chip opacity').toBe(1);
        expect(contrast.backgroundImage, theme + ' theme chip background image').toBe('none');
        expect(contrast.textShadow, theme + ' theme text shadow').toBe('none');
        expect(contrast.renderingEffects.every(effect => effect.opacity === 1 && effect.filter === 'none'
            && effect.mixBlendMode === 'normal'), theme + ' theme compositing effects').toBe(true);
        expect(contrast.ratio, theme + ' theme banner-link contrast').toBeGreaterThanOrEqual(4.5);
    }
});

test('quick tour opens and closes by keyboard with focus return', async ({ page }) => {
    await open(page, null);
    const themeButton = page.getByRole('button', { name: 'Toggle color theme' });
    const tourButton = page.getByRole('button', { name: 'Quick tour' });
    const dialog = page.getByRole('dialog', { name: 'Welcome to Tong Panel' });
    const dialogElement = page.locator('#intro');
    const closeButton = page.getByRole('button', { name: 'Got it' });

    await themeButton.focus();
    await page.keyboard.press('Tab');
    await expect(tourButton).toBeFocused();
    await page.keyboard.press('Enter');

    await expect(dialog).toBeVisible();
    await expect(dialog).toHaveJSProperty('open', true);
    await expect(closeButton).toBeFocused();

    await page.keyboard.press('Escape');
    await expect(dialog).toBeHidden();
    await expect(dialogElement).toHaveJSProperty('open', false);
    await expect(tourButton).toBeFocused();
});

test('mocked non-JSON detail 401 clears already rendered jobs and details', async ({ page }) => {
    await open(page);
    await load(page);
    const button = page.locator('button[data-job-id]').first();
    const id = await button.getAttribute('data-job-id');
    await button.click();
    await expect(page.locator('#job-detail-status')).toHaveAttribute('data-state', 'available');
    await page.route(`**/api/v1/jobs/${id}`, route => route.fulfill({
        status: 401, contentType: 'text/html', body: '<p>Synthetic non-JSON authentication failure</p>',
    }));
    await button.click();
    await expect(page.locator('#jobs-status')).toHaveAttribute('data-state', 'session_required');
    await expect(page.locator('#jobs-list .job-entry')).toHaveCount(0);
    await expect(page.locator('#job-detail')).toBeHidden();
    await expect(page.locator('#jobs-refresh')).toBeFocused();
});

test('existing file explorer remains wired when the fixture has no file backend', async ({ page }) => {
    await open(page);
    await page.locator('#files-refresh').click();
    await expect(page.locator('#files-status')).toHaveAttribute('data-state', 'unavailable');
    await expect(page.locator('#files-status')).toHaveText('File access is unavailable on this server.');
});

test('synthetic TLS fixture: real Files handler stays tenant-scoped at a phone viewport', async ({ page }) => {
    test.skip(process.platform !== 'linux', 'real pinned tenant roots are Linux-only');
    expect(fixture.Files).toBeTruthy();
    await page.setViewportSize({ width: 320, height: 640 });
    await open(page, 'alice', fixture.Files);
    await page.locator('#files-refresh').click();
    await expect(page.locator('#files-status')).toHaveAttribute('data-state', 'available');
    await expect(page.locator('#files-list .file-entry')).toHaveCount(200);
    await expect(page.locator('#files-list')).toContainText('a-000.txt');
    await expect(page.locator('#files-list')).not.toContainText('b-only.txt');
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true);
    await page.getByRole('button', { name: 'Preview text a-000.txt' }).click();
    await expect(page.locator('#files-preview-content')).toHaveText('tenant A preview');
    await page.getByRole('button', { name: 'Preview text a-199.txt' }).focus();
    await page.keyboard.press('Tab');
    await expect(page.locator('#files-preview-close')).toBeFocused();
    await page.keyboard.press('Tab');
    await expect(page.locator('#files-preview-content')).toBeFocused();
    await page.keyboard.press('Tab');
    await expect(page.locator('#files-next')).toBeFocused();
    await expect(page.locator('#files-next')).toHaveCSS('outline-style', 'solid');
    const nextBounds = await page.locator('#files-next').boundingBox();
    expect(nextBounds).not.toBeNull();
    expect(nextBounds.height).toBeGreaterThanOrEqual(44);
    await page.keyboard.press('Enter');
    await expect(page.locator('#files-list .file-entry')).toHaveCount(1);
    await expect(page.locator('#files-list')).toContainText('a-200.txt');
    await expect(page.locator('#files-preview')).toBeHidden();
    await expect(page.locator('#files-previous')).toBeFocused();
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true);
    await page.context().clearCookies();
    await page.context().addCookies([{ name: '__Host-tong_session', value: fixture.Tokens.carol, url: fixture.Files, secure: true, httpOnly: true, sameSite: 'Strict' }]);
    await page.locator('#files-refresh').click();
    await expect(page.locator('#files-list')).toContainText('b-only.txt');
    await expect(page.locator('#files-list')).not.toContainText('a-200.txt');
    await page.getByRole('button', { name: 'Preview text b-only.txt' }).click();
    await expect(page.locator('#files-preview-content')).toHaveText('tenant B preview');
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true);
    await page.context().clearCookies();
    await page.locator('#files-refresh').click();
    await expect(page.locator('#files-status')).toHaveAttribute('data-state', 'unavailable');
    await expect(page.locator('#files-preview')).toBeHidden();
    await expect(page.locator('#files-list')).not.toContainText('b-only.txt');
});

test('Files prefix filter resets cursors and authorization failures clear rows', async ({ page }) => {
    // These controlled responses exercise browser interactions only.
    const requests = [];
    let listStatus = 200;
    let contentStatus = 200;
    await page.route('**/api/v1/files?**', route => {
        const url = new URL(route.request().url());
        const prefix = url.searchParams.get('prefix');
        const after = url.searchParams.get('after');
        requests.push({ prefix, after, page: url.searchParams.get('page') });
        if (listStatus !== 200) return route.fulfill({ status: listStatus, body: '' });
        const entry = name => ({ name, kind: 'file', size: 3 });
        const body = prefix === 'a' ? after ? { entries: [entry('a-two')], next_after: '' } : { entries: [entry('a-one')], next_after: 'a-one' }
            : prefix === 'b' ? { entries: [entry('b-one')], next_after: '' }
                : { entries: [entry('all-one')], next_after: '' };
        return route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(body) });
    });
    await page.route('**/api/v1/files/content?**', route => route.fulfill({ status: contentStatus, contentType: 'application/octet-stream', body: 'abc' }));
    await open(page);
    await page.locator('#files-refresh').click();
    await expect(page.locator('#files-list')).toContainText('all-one');
    await page.locator('#files-prefix').fill('a');
    await page.getByRole('button', { name: 'Filter files' }).click();
    await expect(page.locator('#files-list')).toContainText('a-one');
    await page.locator('#files-next').click();
    await expect(page.locator('#files-list')).toContainText('a-two');
    await page.locator('#files-prefix').fill('b');
    await page.getByRole('button', { name: 'Filter files' }).click();
    await expect(page.locator('#files-list')).toContainText('b-one');
    await expect(page.locator('#files-previous')).toBeDisabled();
    expect(requests).toEqual([
        { prefix: null, after: '', page: '1' }, { prefix: 'a', after: '', page: '1' },
        { prefix: 'a', after: 'a-one', page: '1' }, { prefix: 'b', after: '', page: '1' },
    ]);
    await page.getByRole('button', { name: 'Preview text b-one' }).click();
    await expect(page.locator('#files-preview-content')).toHaveText('abc');
    listStatus = 401;
    await page.locator('#files-refresh').click();
    await expect(page.locator('#files-status')).toHaveAttribute('data-state', 'unavailable');
    await expect(page.locator('#files-list .file-entry')).toHaveCount(0);
    await expect(page.locator('#files-preview')).toBeHidden();
    await expect(page.locator('#files-next')).toBeDisabled();
    await expect(page.locator('#files-previous')).toBeDisabled();
    listStatus = 200;
    await expect(page.locator('#files-prefix')).toHaveValue('');
    await page.locator('#files-prefix').fill('b');
    await page.getByRole('button', { name: 'Filter files' }).click();
    await expect(page.locator('#files-list')).toContainText('b-one');
    contentStatus = 403;
    await page.getByRole('button', { name: 'Preview text b-one' }).click();
    await expect(page.locator('#files-status')).toHaveAttribute('data-state', 'unavailable');
    await expect(page.locator('#files-list .file-entry')).toHaveCount(0);
    await expect(page.locator('#files-preview')).toBeHidden();
    await expect(page.locator('#files-next')).toBeDisabled();
});

test('Files text preview stays inert, bounded, and clears on navigation', async ({ page }) => {
    // Files responses are controlled here; the Linux handler is not exercised.
    let releaseSlow, markSlow, markFinished;
    const held = new Promise(resolve => { releaseSlow = resolve; });
    const started = new Promise(resolve => { markSlow = resolve; });
    const finished = new Promise(resolve => { markFinished = resolve; });
    await page.route('**/api/v1/files?**', route => route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({
        entries: ['denied.txt', 'large.txt', 'markup.txt', 'oversized.txt', 'plain.txt', 'slow.txt'].map(name => ({ name, kind: 'file', size: name === 'large.txt' ? 262145 : 10 })),
        next_after: '',
    }) }));
    await page.route('**/api/v1/files/content?**', async route => {
        const name = new URL(route.request().url()).searchParams.get('path');
        if (name === 'slow.txt') { markSlow(); await held; }
        if (name === 'denied.txt') return route.fulfill({ status: 403, body: '' });
        const body = name === 'markup.txt' ? '<img src=x onerror="window.previewInjected=true">' : name === 'slow.txt' ? 'stale secret' : name === 'oversized.txt' ? 'x'.repeat(262145) : 'ordinary text';
        try { await route.fulfill({ status: 200, contentType: 'application/octet-stream', body }); } catch { /* request may have closed */ }
        if (name === 'slow.txt') markFinished();
    });
    await open(page);
    await page.locator('#files-refresh').click();
    await expect(page.getByRole('button', { name: 'Preview text plain.txt' })).toBeVisible();
    await page.getByRole('button', { name: 'Preview text plain.txt' }).click();
    await expect(page.locator('#files-preview-content')).toHaveText('ordinary text');
    await page.locator('#files-preview-close').click();
    await expect(page.locator('#files-preview')).toBeHidden();
    await expect(page.locator('#files-preview-content')).toBeEmpty();
    await page.getByRole('button', { name: 'Preview text markup.txt' }).click();
    await expect(page.locator('#files-preview-content')).toHaveText('<img src=x onerror="window.previewInjected=true">');
    await expect(page.locator('#files-preview-content img')).toHaveCount(0);
    expect(await page.evaluate(() => window.previewInjected)).toBeUndefined();
    await expect(page.getByRole('button', { name: 'Preview text large.txt' })).toBeDisabled();
    await page.getByRole('button', { name: 'Preview text oversized.txt' }).click();
    await expect(page.locator('#files-status')).toHaveAttribute('data-state', 'unavailable');
    await expect(page.locator('#files-preview')).toBeHidden();
    await page.getByRole('button', { name: 'Preview text denied.txt' }).click();
    await expect(page.locator('#files-status')).toHaveAttribute('data-state', 'unavailable');
    await expect(page.locator('#files-preview')).toBeHidden();
    await expect(page.locator('#files-list .file-entry')).toHaveCount(0);
    await page.locator('#files-refresh').click();
    await expect(page.locator('#files-status')).toHaveAttribute('data-state', 'available');
    await page.getByRole('button', { name: 'Preview text slow.txt' }).click();
    await started;
    await page.locator('#files-refresh').click();
    await expect(page.locator('#files-status')).toHaveAttribute('data-state', 'available');
    releaseSlow();
    await finished;
    await expect(page.locator('#files-preview')).toBeHidden();
    await expect(page.locator('#files-preview-content')).toBeEmpty();
});

test('Files folder transition rejects stale row actions', async ({ page }) => {
    // Controlled responses test browser behavior, not the filesystem backend.
    let markFolder, releaseFolder;
    const folderStarted = new Promise(resolve => { markFolder = resolve; });
    const folderHeld = new Promise(resolve => { releaseFolder = resolve; });
    const contentRequests = [];
    await page.route('**/api/v1/files?**', async route => {
        const path = new URL(route.request().url()).searchParams.get('path');
        if (path === 'folder') { markFolder(); await folderHeld; }
        const entries = path === 'folder' ? [{ name: 'new.txt', kind: 'file', size: 1 }] : [
            { name: 'folder', kind: 'directory', size: 0 },
            { name: 'old.txt', kind: 'file', size: 1 },
        ];
        await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ entries, next_after: '' }) });
    });
    await page.route('**/api/v1/files/content?**', route => {
        contentRequests.push(new URL(route.request().url()).searchParams.get('path'));
        return route.fulfill({ status: 200, contentType: 'application/octet-stream', body: 'unexpected' });
    });
    await open(page);
    await page.locator('#files-refresh').click();
    await expect(page.getByRole('button', { name: 'Preview text old.txt' })).toBeVisible();
    await page.evaluate(() => { window.staleFileButton = document.querySelector('[aria-label="Preview text old.txt"]'); });
    await page.getByRole('button', { name: 'Open folder folder' }).click();
    await folderStarted;
    await expect(page.locator('#files-list')).not.toContainText('old.txt');
    await page.evaluate(() => window.staleFileButton.click());
    expect(contentRequests).toEqual([]);
    releaseFolder();
    await expect(page.locator('#files-list')).toContainText('new.txt');
    await expect(page.locator('#files-preview')).toBeHidden();
    expect(contentRequests).toEqual([]);
});

test('Files page navigation and folder resets use the expected cursors', async ({ page }) => {
    // The Files endpoint is intercepted here: this checks browser behavior,
    // while Linux backend and tenant isolation are tested separately.
    const requests = [];
    let failNext = false;
    await page.route('**/api/v1/files?**', async route => {
        const url = new URL(route.request().url());
        const path = url.searchParams.get('path');
        const after = url.searchParams.get('after');
        requests.push({ path, after, page: url.searchParams.get('page') });
        if (failNext && path === '' && after === 'b-folder') {
            failNext = false;
            return route.fulfill({ status: 503, body: '' });
        }
        const entry = (name, kind) => ({ name, kind, size: 0 });
        const body = path === 'b-folder'
            ? { entries: [entry('inside.txt', 'file')], next_after: '' }
            : after === 'b-folder'
                ? { entries: [entry('c.txt', 'file')], next_after: '' }
                : { entries: [entry('a.txt', 'file'), entry('b-folder', 'directory')], next_after: 'b-folder' };
        await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(body) });
    });
    await open(page);
    await page.locator('#files-refresh').click();
    await expect(page.locator('#files-status')).toContainText('Page 1:');
    await expect(page.locator('#files-list .file-entry-name')).toHaveText(['a.txt', '📁 b-folder']);
    await expect(page.locator('#files-previous')).toBeDisabled();
    await expect(page.locator('#files-next')).toBeEnabled();
    await page.locator('#files-next').click();
    await expect(page.locator('#files-status')).toContainText('Page 2:');
    await expect(page.locator('#files-list .file-entry-name')).toHaveText(['c.txt']);
    await expect(page.locator('#files-next')).toBeDisabled();
    await page.locator('#files-previous').click();
    await expect(page.locator('#files-list .file-entry-name')).toHaveText(['a.txt', '📁 b-folder']);
    await expect(page.locator('#files-status')).toContainText('Page 1:');
    failNext = true;
    await page.locator('#files-next').click();
    await expect(page.locator('#files-status')).toHaveAttribute('data-state', 'unavailable');
    await expect(page.locator('#files-list .file-entry-name')).toHaveCount(0);
    await expect(page.locator('#files-next')).toBeDisabled();
    await page.locator('#files-refresh').click();
    await expect(page.locator('#files-list .file-entry-name')).toHaveText(['a.txt', '📁 b-folder']);
    await page.getByRole('button', { name: 'Open folder b-folder' }).click();
    await expect(page.locator('#files-list .file-entry-name')).toHaveText(['inside.txt']);
    await expect(page.locator('#files-previous')).toBeDisabled();
    await page.locator('#files-refresh').click();
    await expect(page.locator('#files-status')).toContainText('Page 1:');
    expect(requests).toEqual([
        { path: '', after: '', page: '1' },
        { path: '', after: 'b-folder', page: '1' },
        { path: '', after: '', page: '1' },
        { path: '', after: 'b-folder', page: '1' },
        { path: '', after: '', page: '1' },
        { path: 'b-folder', after: '', page: '1' },
        { path: 'b-folder', after: '', page: '1' },
    ]);
});

test('large actual job history navigates bounded pages and returns to the first page', async ({ page }) => {
    await open(page, 'bulk');
    const legacyBytes = await page.evaluate(async () => {
        const response = await fetch('/api/v1/jobs', { credentials: 'same-origin' });
        return new TextEncoder().encode(await response.text()).byteLength;
    });
    expect(legacyBytes).toBeGreaterThan(256 * 1024);
    await load(page);
    await expect(page.locator('#jobs-list .job-entry')).toHaveCount(50);
    await expect(page.locator('#jobs-page')).toHaveText('Page 1');
    await expect(page.locator('#jobs-previous')).toBeDisabled();
    const first = await page.locator('button[data-job-id]').evaluateAll(buttons => buttons.map(button => button.dataset.jobId));
    await page.locator('#jobs-next').click();
    await expect(page.locator('#jobs-page')).toHaveText('Page 2');
    await expect(page.locator('#jobs-status')).toBeFocused();
    await expect(page.locator('#jobs-list .job-entry')).toHaveCount(50);
    const second = await page.locator('button[data-job-id]').evaluateAll(buttons => buttons.map(button => button.dataset.jobId));
    expect(second.every(id => !first.includes(id))).toBe(true);
    await page.locator('#jobs-previous').click();
    await expect(page.locator('#jobs-page')).toHaveText('Page 1');
    expect(await page.locator('button[data-job-id]').evaluateAll(buttons => buttons.map(button => button.dataset.jobId))).toEqual(first);
    await expect(page.locator('#jobs-list')).not.toContainText(fixture.IDs.completed);
});

test('failed page navigation retains keyboard focus on the status', async ({ page }) => {
    await open(page, 'bulk');
    await load(page);
    await page.route(url => url.pathname === '/api/v1/jobs' && url.searchParams.has('after'), route => route.fulfill({
        status: 503, contentType: 'application/json', body: JSON.stringify({ error: { code: 'jobs_unavailable' } }),
    }));
    await page.locator('#jobs-next').click();
    await expect(page.locator('#jobs-status')).toHaveAttribute('data-state', 'jobs_unavailable');
    await expect(page.locator('#jobs-status')).toBeFocused();
});

test('mocked HTML-looking job metadata stays literal text without executing script', async ({ page }) => {
    await open(page);
    const tenant = '<img src=x onerror="globalThis.tongJobInjection=true">';
    const key = '<svg onload="globalThis.tongJobInjection=true"></svg>';
    const job = {
        id: fixture.IDs.completed,
        tenant_id: tenant,
        requested_by: 'synthetic-requester',
        kind: 'validation.noop',
        state: 'completed',
        idempotency_key: key,
        created_at: '2026-10-28T01:00:00Z',
        updated_at: '2026-10-28T01:01:00Z',
    };
    await page.route(url => url.pathname === '/api/v1/jobs' && url.searchParams.has('limit'), route => route.fulfill({
        status: 200, contentType: 'application/json', body: JSON.stringify({ jobs: [job], next_after: "" }),
    }));
    await page.route(`**/api/v1/jobs/${job.id}`, route => route.fulfill({
        status: 200, contentType: 'application/json', body: JSON.stringify(job),
    }));
    await load(page);
    await expect(page.locator('#jobs-list .job-entry')).toHaveCount(1);
    await page.locator(`button[data-job-id="${job.id}"]`).click();
    await expect(page.locator('#job-detail-status')).toHaveAttribute('data-state', 'available');
    const fields = page.locator('#job-detail-fields');
    await expect(fields.locator('dd').filter({ hasText: tenant })).toHaveText(tenant);
    await expect(fields.locator('dd').filter({ hasText: key })).toHaveText(key);
    await expect(page.locator('#jobs-panel img, #jobs-panel svg, #jobs-panel script')).toHaveCount(0);
    expect(await page.evaluate(() => globalThis.tongJobInjection)).toBeUndefined();
});

test('overlapping refresh keeps actual current jobs after a held stale list is released', async ({ page }) => {
    await open(page);
    const staleID = Array.from({ length: 6 }, (_, index) => String(index).repeat(32))
        .find(id => !Object.values(fixture.IDs).includes(id));
    const staleJob = {
        id: staleID, tenant_id: 'tenant-a', requested_by: 'alice', kind: 'validation.noop', state: 'queued',
        idempotency_key: 'synthetic-stale-list-0001',
        created_at: '2026-10-28T01:00:00Z', updated_at: '2026-10-28T01:00:00Z',
    };
    let markHeld, releaseHeld, markReleased, heldRequest;
    const held = new Promise(resolve => { markHeld = resolve; });
    const release = new Promise(resolve => { releaseHeld = resolve; });
    const released = new Promise(resolve => { markReleased = resolve; });
    let first = true;
    await page.route(url => url.pathname === '/api/v1/jobs' && url.searchParams.has('limit'), async route => {
        if (!first) return route.continue(); // The second request reaches the real Go handler.
        first = false;
        heldRequest = route.request();
        markHeld();
        await release;
        try {
            await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ jobs: [staleJob], next_after: "" }) });
        } catch (error) {
            // An intentionally aborted first request may no longer accept a
            // response. Other fulfillment failures must still fail the test.
            if (!heldRequest.failure()) throw error;
        } finally {
            markReleased();
        }
    });
    try {
        await page.locator('#jobs-refresh').click();
        await held;
        await expect(page.locator('#jobs-status')).toHaveAttribute('data-state', 'loading');
        const canceled = page.waitForEvent('requestfailed', { predicate: request => request === heldRequest });
        await page.locator('#jobs-refresh').click();
        await canceled;
        await expect(page.locator('#jobs-status')).toHaveAttribute('data-state', 'available');
        await expect(page.locator('#jobs-list .job-entry')).toHaveCount(2);
        await expect(page.locator('#jobs-list')).toContainText(fixture.IDs.completed);
        await expect(page.locator('#jobs-list')).toContainText(fixture.IDs.queued);
        releaseHeld();
        await released;
        await expect(page.locator('#jobs-list .job-entry')).toHaveCount(2);
        await expect(page.locator('#jobs-list')).not.toContainText(staleID);
        await expect(page.locator('#jobs-list')).toContainText(fixture.IDs.completed);
        await expect(page.locator('#jobs-list')).toContainText(fixture.IDs.queued);
    } finally {
        releaseHeld();
    }
});

test('home search matches the documented feature synonyms', async ({ page }) => {
    await open(page);
    const search = page.getByRole('searchbox', { name: 'Search features' });
    const tiles = page.locator('#tiles .tile');
    const count = page.locator('#count');
    const synonyms = [
        ['make email', 'Email'],
        ['new WordPress', 'Applications'],
        ['Node app', 'Applications'],
        ['PHP version', 'Websites'],
        ['SSL redirect', 'SSL & HTTPS'],
    ];

    await expect(tiles).toHaveCount(12);
    await expect(count).toHaveText('12 modules planned');
    for (const [query, title] of synonyms) {
        await search.fill(query);
        await expect(tiles).toHaveCount(1);
        await expect(tiles.locator('h3')).toHaveText(title);
        await expect(count).toHaveText('1 module planned');
    }
});

test('home search handles literal text, empty results, clear, and keyboard access', async ({ page }) => {
    await open(page);
    const search = page.getByRole('searchbox', { name: 'Search features' });
    const tiles = page.locator('#tiles .tile');
    const count = page.locator('#count');

    let foundSearchByTab = false;
    // Bound traversal by the actual document controls, including hidden and
    // disabled ones as an upper bound; allow focus to pass through browser
    // chrome when the document's tab order wraps.
    const controls = await page.locator('a[href], button, input, select, textarea, [tabindex]').count();
    expect(controls).toBeLessThan(512);
    for (let tab = 0; tab < controls + 2; tab++) {
        await page.keyboard.press('Tab');
        if (await page.evaluate(() => document.activeElement?.id === 'search')) {
            foundSearchByTab = true;
            break;
        }
    }
    expect(foundSearchByTab).toBe(true);
    await expect(search).toBeFocused();

    await page.keyboard.type('  pHp  ');
    await expect(tiles).toHaveCount(1);
    await expect(tiles.locator('h3')).toHaveText('Websites');
    await expect(count).toHaveText('1 module planned');

    await search.fill('  rEdIrEcTs  ');
    await expect(tiles).toHaveCount(1);
    await expect(tiles.locator('h3')).toHaveText('Domains');
    await expect(count).toHaveText('1 module planned');

    await search.fill('feature with no matching module');
    await expect(tiles).toHaveCount(0);
    await expect(count).toHaveText('0 modules planned');

    await search.fill('');
    await expect(tiles).toHaveCount(12);
    await expect(count).toHaveText('12 modules planned');
    await expect(page.locator('#tiles .tile a, #tiles .tile button, #tiles .tile input')).toHaveCount(0);
    await expect(page.locator('#tiles .planned')).toHaveCount(12);
});

test('home launcher grid fits representative desktop, tablet, and phone widths', async ({ page }) => {
    await open(page);
    for (const [width, columns] of [[1440, 4], [1024, 3], [768, 2], [390, 2], [320, 2]]) {
        await page.setViewportSize({ width, height: 900 });
        const layout = await page.evaluate(() => ({
            viewport: window.innerWidth,
            document: document.documentElement.scrollWidth,
            columns: getComputedStyle(document.querySelector('#tiles')).gridTemplateColumns.split(' ').length,
            searchRight: document.querySelector('#search').getBoundingClientRect().right,
        }));
        expect(layout.document, `document overflow at ${width}px`).toBeLessThanOrEqual(layout.viewport);
        expect(layout.columns, `grid columns at ${width}px`).toBe(columns);
        expect(layout.searchRight, `search field overflow at ${width}px`).toBeLessThanOrEqual(width);
    }
});


// These regressions use real Go Jobs/Sites/ACME handlers. Files success payloads
// are controlled because pinned tenant roots are unavailable on Windows.
async function seedBoundaryFiles(page) {
    await page.route('**/api/v1/files?**', route => route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ entries: [{ name: 'old-tenant.txt', kind: 'file', size: 3 }], next_after: 'old-tenant.txt' }) }));
    await page.route('**/api/v1/files/content?**', route => route.fulfill({ status: 200, contentType: 'application/octet-stream', body: 'old tenant text' }));
    await page.locator('#files-refresh').click();
    await expect(page.locator('#files-list')).toContainText('old-tenant.txt');
    await page.getByRole('button', { name: 'Preview text old-tenant.txt' }).click();
    await expect(page.locator('#files-preview-content')).toHaveText('old tenant text');
}
async function expectBoundaryCleared(page) {
    await expect(page.locator('#jobs-list')).toBeEmpty();
    await expect(page.locator('#jobs-notifications')).toBeEmpty();
    await expect(page.locator('#job-detail')).toBeHidden();
    await expect(page.locator('#job-detail-fields')).toBeEmpty();
    await expect(page.locator('#job-detail-title')).toHaveText('Job details');
    await expect(page.locator('#files-list')).toBeEmpty();
    await expect(page.locator('#files-preview-content')).toBeEmpty();
    await expect(page.locator('#files-preview')).toBeHidden();
    await expect(page.locator('#files-breadcrumbs')).toHaveText('Files');
    await expect(page.locator('#files-prefix')).toHaveValue('');
    await expect(page.locator('#files-refresh')).toBeEnabled();
    await expect(page.locator('#files-next')).toBeDisabled();
    await expect(page.locator('#files-previous')).toBeDisabled();
    await expect(page.locator('#sites-list')).toBeEmpty();
    await expect(page.locator('#acme-preflight-id')).toHaveValue('');
    await expectClearedACME(page);
}
// Buffer an actual response before holding it, and deliberately ignore abort.
// finish waits for page tasks, including loaders and event-handler continuations.
async function holdBoundaryResponse(page, path) {
    await page.evaluate(path => {
        const original = window.fetch.bind(window);
        window.boundaryResponse = null;
        window.fetch = async (input, options = {}) => {
            if (new URL(input instanceof Request ? input.url : input, location.href).pathname !== path) return original(input, options);
            window.fetch = original;
            const response = await original(input, { ...options, signal: undefined });
            const body = await response.arrayBuffer();
            return new Promise(resolve => { window.boundaryResponse = { resolve, body, status: response.status, headers: [...response.headers] }; });
        };
    }, path);
    return {
        started: () => page.waitForFunction(() => window.boundaryResponse !== null),
        finish: () => page.evaluate(async () => {
            const held = window.boundaryResponse;
            held.resolve(new Response(held.body, { status: held.status, headers: held.headers }));
            await new Promise(resolve => setTimeout(resolve, 0));
            await new Promise(resolve => setTimeout(resolve, 0));
        }),
    };
}
async function switchBoundaryIdentity(page, identity) {
    await page.context().clearCookies();
    if (identity) await page.context().addCookies([{ name: '__Host-tong_session', value: fixture.Tokens[identity], url: fixture.Primary, secure: true, httpOnly: true, sameSite: 'Strict' }]);
}
for (const status of [401, 403, 404]) {
    for (const state of ['loaded', 'held']) {
        test(`session boundary: Jobs ${status} clears ${state} Files and sibling state`, async ({ page }) => {
            await open(page); await load(page); await loadSites(page); await startACME(page);
            await expect(page.locator('#acme-preflight-status')).toHaveAttribute('data-state', 'available');
            await seedBoundaryFiles(page);
            const held = state === 'held' ? await holdBoundaryResponse(page, '/api/v1/files/content') : null;
            if (held) { await page.getByRole('button', { name: 'Preview text old-tenant.txt' }).click(); await held.started(); }
            await switchBoundaryIdentity(page, status === 404 ? 'carol' : null);
            if (status === 403) await page.route('**/api/v1/jobs/*', route => route.fulfill({ status: 403, contentType: 'application/json', body: '{"error":{"code":"forbidden","message":"private backend body"}}' }));
            await page.locator(`button[data-job-id="${fixture.IDs.completed}"]`).click();
            await expect(page.locator('#jobs-status')).toHaveAttribute('data-state', status === 401 ? 'session_required' : status === 403 ? 'forbidden' : 'not_found');
            if (held) await held.finish();
            await expectBoundaryCleared(page);
            if (status === 404) await expect(page.locator('#jobs-status')).toHaveText('This job is not available in your workspace.');
            await expect(page.locator('body')).not.toContainText('private backend body');
        });
        test(`session boundary: Files ${status} clears ${state} Jobs metadata`, async ({ page }) => {
            await open(page); await load(page); await seedBoundaryFiles(page);
            const held = state === 'held' ? await holdBoundaryResponse(page, `/api/v1/jobs/${fixture.IDs.completed}`) : null;
            await page.locator(`button[data-job-id="${fixture.IDs.completed}"]`).click();
            if (held) await held.started();
            else await expect(page.locator('#job-detail-fields')).toContainText('tenant-a');
            await switchBoundaryIdentity(page, null);
            await page.unroute('**/api/v1/files?**');
            if (status !== 401) await page.route('**/api/v1/files?**', route => route.fulfill({ status, body: 'private backend body' }));
            await page.locator('#files-refresh').click();
            await expect(page.locator('#files-status')).toHaveAttribute('data-state', 'unavailable');
            if (held) await held.finish();
            await expectBoundaryCleared(page);
            if (status === 404) await expect(page.locator('#files-status')).toHaveText('That file or folder is not available.');
            await expect(page.locator('body')).not.toContainText('private backend body');
        });
    }
}
for (const trigger of ['blur', 'hidden', 'pagehide']) {
    for (const pending of ['none', 'jobs-list', 'jobs-detail', 'files-list', 'download']) {
        test(`session boundary: ${trigger} clears loaded panels and ${pending} completion`, async ({ page }) => {
            await open(page); await load(page); await seedBoundaryFiles(page);
            await page.locator(`button[data-job-id="${fixture.IDs.completed}"]`).click();
            await expect(page.locator('#job-detail-fields')).toContainText('tenant-a');
            let held;
            let downloads = 0;
            page.on('download', () => downloads++);
            await page.evaluate(() => {
                window.boundaryObjectURLs = 0;
                const create = URL.createObjectURL.bind(URL);
                URL.createObjectURL = blob => { window.boundaryObjectURLs++; return create(blob); };
            });
            if (pending !== 'none') {
                const path = pending === 'jobs-list' ? '/api/v1/jobs' : pending === 'jobs-detail' ? `/api/v1/jobs/${fixture.IDs.completed}` : pending === 'files-list' ? '/api/v1/files' : '/api/v1/files/content';
                held = await holdBoundaryResponse(page, path);
                if (pending === 'jobs-list') await page.locator('#jobs-refresh').click();
                else if (pending === 'jobs-detail') await page.locator(`button[data-job-id="${fixture.IDs.completed}"]`).click();
                else if (pending === 'files-list') {
                    await page.locator('#files-refresh').click();
                    await expect(page.locator('#files-list')).toBeEmpty();
                } else await page.getByRole('button', { name: 'Download old-tenant.txt' }).click();
                await held.started();
            }
            await page.evaluate(trigger => {
                if (trigger === 'blur') window.dispatchEvent(new Event('blur'));
                else if (trigger === 'pagehide') window.dispatchEvent(new Event('pagehide'));
                else { Object.defineProperty(document, 'hidden', { configurable: true, value: true }); document.dispatchEvent(new Event('visibilitychange')); }
            }, trigger);
            if (held) await held.finish();
            await expectBoundaryCleared(page);
            expect(await page.evaluate(() => window.boundaryObjectURLs)).toBe(0);
            expect(downloads).toBe(0);
        });
    }
}

for (const operation of ['preview', 'download']) {
    test(`session boundary: Files ${operation} 404 clears loaded Jobs and listing`, async ({ page }) => {
        await open(page); await load(page); await seedBoundaryFiles(page);
        await page.locator(`button[data-job-id="${fixture.IDs.completed}"]`).click();
        await expect(page.locator('#job-detail-fields')).toContainText('tenant-a');
        await page.route('**/api/v1/files/content?**', route => route.fulfill({ status: 404, body: 'private file path' }));
        await page.getByRole('button', { name: `${operation === 'preview' ? 'Preview text' : 'Download'} old-tenant.txt` }).click();
        await expect(page.locator('#files-status')).toHaveText('That file or folder is not available.');
        await expectBoundaryCleared(page);
        await expect(page.locator('body')).not.toContainText('private file path');
    });
}
for (const pending of ['jobs-list', 'files-list', 'download']) {
    test(`session boundary: sibling denial fences held ${pending} actual completion`, async ({ page }) => {
        await open(page); await load(page); await seedBoundaryFiles(page);
        const held = await holdBoundaryResponse(page, pending === 'jobs-list' ? '/api/v1/jobs' : pending === 'files-list' ? '/api/v1/files' : '/api/v1/files/content');
        if (pending === 'jobs-list') await page.locator('#jobs-refresh').click();
        else if (pending === 'files-list') await page.locator('#files-refresh').click();
        else await page.getByRole('button', { name: 'Download old-tenant.txt' }).click();
        await held.started();
        await page.evaluate(() => { window.downloadPublications = 0; URL.createObjectURL = () => { window.downloadPublications++; return 'blob:unexpected'; }; });
        await switchBoundaryIdentity(page, null);
        if (pending === 'jobs-list') {
            await page.unroute('**/api/v1/files?**');
            await page.locator('#files-refresh').click();
            await expect(page.locator('#files-status')).toHaveAttribute('data-state', 'unavailable');
        } else {
            await page.locator('#jobs-refresh').click();
            await expect(page.locator('#jobs-status')).toHaveAttribute('data-state', 'session_required');
        }
        await held.finish();
        await expectBoundaryCleared(page);
        expect(await page.evaluate(() => window.downloadPublications)).toBe(0);
    });
}
for (const source of ['sites', 'acme', 'preview']) {
    test(`session boundary: ${source} denial also clears loaded Files and Jobs`, async ({ page }) => {
        await open(page); await load(page); await seedBoundaryFiles(page);
        await page.locator(`button[data-job-id="${fixture.IDs.completed}"]`).click();
        await expect(page.locator('#job-detail-fields')).toContainText('tenant-a');
        await switchBoundaryIdentity(page, null);
        if (source === 'sites') await loadSites(page);
        else if (source === 'acme') {
            await startACME(page);
            await expect(page.locator('#acme-preflight-status')).toHaveAttribute('data-state', 'unavailable');
        } else {
            // HTTP status, even without an error code, must invalidate siblings.
            await page.route('**/api/v1/sites/*/preview/nginx', route => route.fulfill({ status: 404, body: 'private backend body' }));
            await page.locator('#site-preview-id').fill('site-000');
            await page.locator('#site-preview-submit').click();
            await expect(page.locator('#site-preview-status')).toHaveText('This site is not available in your workspace.');
        }
        await expectBoundaryCleared(page);
    });
}


test('session boundary: same-folder refresh hides prior tenant breadcrumbs while pending', async ({ page }) => {
    await open(page);
    await page.route('**/api/v1/files?**', route => route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ entries: new URL(route.request().url()).searchParams.get('path') ? [] : [{ name: 'private-folder', kind: 'directory', size: 0 }], next_after: '' }) }));
    await page.locator('#files-refresh').click();
    await page.getByRole('button', { name: 'Open folder private-folder' }).click();
    await expect(page.locator('#files-breadcrumbs')).toContainText('private-folder');
    const held = await holdBoundaryResponse(page, '/api/v1/files');
    await page.locator('#files-refresh').click(); await held.started();
    await expect(page.locator('#files-breadcrumbs')).toHaveText('Files');
    await expect(page.locator('#files-list')).toBeEmpty();
    await held.finish();
    await expect(page.locator('#files-status')).toHaveAttribute('data-state', 'available');
    await expect(page.locator('#files-breadcrumbs')).toContainText('private-folder');
});


for (const scope of ['tenant', 'empty', 'ambiguous', 'initial-empty', 'initial-ambiguous']) {
    test(`session boundary: successful ${scope} Jobs scope clears siblings and fences downloads`, async ({ page }) => {
        const observedScope = scope.replace('initial-', '');
        await open(page);
        if (!scope.startsWith('initial-')) await load(page);
        await loadSites(page); await startACME(page);
        await expect(page.locator('#acme-preflight-status')).toHaveAttribute('data-state', 'available');
        await seedBoundaryFiles(page);
        const held = await holdBoundaryResponse(page, '/api/v1/files/content');
        await page.getByRole('button', { name: 'Download old-tenant.txt' }).click(); await held.started();
        await page.evaluate(() => { window.scopeDownloads = 0; URL.createObjectURL = () => { window.scopeDownloads++; return 'blob:unexpected'; }; });
        if (observedScope === 'ambiguous') {
            const response = await page.request.get(`${fixture.Primary}/api/v1/jobs?limit=50`);
            const data = await response.json();
            for (const job of data.jobs) delete job.requested_by;
            await page.route('**/api/v1/jobs?**', route => route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(data) }));
        } else await switchBoundaryIdentity(page, observedScope === 'tenant' ? 'carol' : 'empty');
        await load(page); await held.finish();
        await expect(page.locator('#jobs-status')).toHaveAttribute('data-state', observedScope === 'empty' ? 'empty' : 'available');
        await expect(page.locator('#jobs-list .job-entry')).toHaveCount(observedScope === 'empty' ? 0 : observedScope === 'tenant' ? 1 : 2);
        await expect(page.locator('#sites-list')).toBeEmpty();
        await expectClearedACME(page);
        await expect(page.locator('#files-list')).toBeEmpty();
        await expect(page.locator('#files-preview-content')).toBeEmpty();
        expect(await page.evaluate(() => window.scopeDownloads)).toBe(0);
    });
}
for (const failure of ['network', '503']) {
    test(`transient Sites ${failure} failure leaves Jobs and Files state usable`, async ({ page }) => {
        await open(page); await load(page); await seedBoundaryFiles(page);
        const held = await holdBoundaryResponse(page, `/api/v1/jobs/${fixture.IDs.completed}`);
        await page.locator(`button[data-job-id="${fixture.IDs.completed}"]`).click(); await held.started();
        await page.route('**/api/v1/sites?**', route => failure === 'network' ? route.abort('failed') : route.fulfill({ status: 503, body: 'private backend body' }));
        await loadSites(page);
        await expect(page.locator('#sites-status')).toHaveAttribute('data-state', 'unavailable');
        await held.finish();
        await expect(page.locator('#job-detail-fields')).toContainText('tenant-a');
        await expect(page.locator('#jobs-list')).toContainText(fixture.IDs.completed);
        await expect(page.locator('#files-list')).toContainText('old-tenant.txt');
        await expect(page.locator('#files-preview-content')).toHaveText('old tenant text');
        await expect(page.locator('body')).not.toContainText('private backend body');
    });
}

test('session boundary: plain text Jobs detail 404 clears siblings without reflecting its body', async ({ page }) => {
    await open(page); await load(page); await seedBoundaryFiles(page);
    await page.route('**/api/v1/jobs/*', route => route.fulfill({ status: 404, contentType: 'text/plain', body: 'private backend body' }));
    await page.locator(`button[data-job-id="${fixture.IDs.completed}"]`).click();
    await expect(page.locator('#jobs-status')).toHaveText('This job is not available in your workspace.');
    await expectBoundaryCleared(page);
    await expect(page.locator('body')).not.toContainText('private backend body');
});

for (const scope of ['tenant', 'requester', 'empty', 'ambiguous']) {
    test(`session scope regression: ${scope} Jobs page two restarts at page one`, async ({ page }) => {
        await open(page, 'bulk'); await load(page);
        await expect(page.locator('#jobs-next')).toBeEnabled();
        const firstResponse = await page.request.get(`${fixture.Primary}/api/v1/jobs?limit=50`);
        const first = await firstResponse.json();
        const cursor = first.next_after;
        const requests = [];
        await page.route('**/api/v1/jobs?**', route => {
            const after = new URL(route.request().url()).searchParams.get('after') ?? '';
            requests.push(after);
            const job = { ...first.jobs[0], id: after ? 'f'.repeat(32) : '0'.repeat(32),
                tenant_id: scope === 'tenant' ? 'tenant-new' : first.jobs[0].tenant_id,
                requested_by: scope === 'requester' ? 'new-requester' : first.jobs[0].requested_by };
            if (scope === 'ambiguous') delete job.requested_by;
            return route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ jobs: scope === 'empty' ? [] : [job], next_after: '' }) });
        });
        await page.locator('#jobs-next').click();
        await expect(page.locator('#jobs-page')).toHaveText('Page 1');
        await expect(page.locator('#jobs-status')).toHaveAttribute('data-state', scope === 'empty' ? 'empty' : 'available');
        await expect(page.locator('#jobs-previous')).toBeDisabled();
        await expect(page.locator('#jobs-next')).toBeDisabled();
        expect(requests).toEqual([cursor, '']);
        if (scope !== 'empty') {
            await expect(page.locator('#jobs-list')).toContainText('0'.repeat(32));
            await expect(page.locator('#jobs-list')).not.toContainText('f'.repeat(32));
        }
    });
}

for (const failure of ['network', '503']) {
    test(`session scope regression: transient Sites ${failure} retry preserves submitted prefix`, async ({ page }) => {
        await open(page);
        const prefixes = [];
        let failing = true;
        await page.route('**/api/v1/sites?**', route => {
            prefixes.push(new URL(route.request().url()).searchParams.get('prefix'));
            if (failing) return failure === 'network' ? route.abort('failed') : route.fulfill({ status: 503, body: 'unavailable' });
            return route.continue();
        });
        await page.locator('#sites-prefix').fill('site-00');
        await page.locator('#sites-filter button').click();
        await expect(page.locator('#sites-status')).toHaveAttribute('data-state', 'unavailable');
        await expect(page.locator('#sites-prefix')).toHaveValue('site-00');
        failing = false;
        await loadSites(page);
        await expect(page.locator('#sites-status')).toHaveAttribute('data-state', 'available');
        expect(prefixes).toEqual(['site-00', 'site-00']);
    });
}
