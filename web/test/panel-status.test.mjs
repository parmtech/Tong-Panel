import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { setImmediate as nextTurn } from 'node:timers/promises';
import { runInNewContext } from 'node:vm';
import { loadPanelStatus } from '../../cmd/tongd/ui/panel-status.mjs';

const healthy = { status: 'ok' };
const version = { product: 'Tong Panel', stage: 'experimental-core', api: 'v1' };
const maxPanelStatusResponseBytes = 2 * 1024 * 1024;
const jsonResponse = (data, status = 200, contentType = 'application/json') => new Response(JSON.stringify(data), {
    status,
    headers: { 'Content-Type': contentType },
});

test('reports only panel-process availability and version on success', async () => {
    const paths = [];
    const result = await loadPanelStatus(async (path, options) => {
        paths.push(path);
        assert.equal(options.cache, 'no-store');
        assert.ok(options.signal instanceof AbortSignal);
        return jsonResponse(path === '/healthz' ? healthy : version, 200, 'Application/JSON ; charset=UTF-8');
    });
    assert.deepEqual(paths.sort(), ['/api/v1/version', '/healthz']);
    assert.equal(result.state, 'available');
    assert.equal(result.message, 'Panel process is responding.');
    assert.equal(result.version, 'Tong Panel · experimental-core');
    assert.ok(result.checkedAt instanceof Date);
    assert.equal('host' in result, false);
});

const framedJSON = (data, coding, adjustment = 0) => {
    const body = JSON.stringify(data);
    const headers = {
        'Content-Type': 'application/json',
        'Content-Length': String(new TextEncoder().encode(body).byteLength + adjustment),
    };
    if (coding !== undefined) headers['Content-Encoding'] = coding;
    return new Response(body, { headers });
};

for (const coding of [undefined, 'identity', ' Identity , IDENTITY ', 'identity,', ', identity', 'identity,,identity']) {
    test(`accepts exact byte lengths for ${coding ?? 'absent'} coding`, async () => {
        const result = await loadPanelStatus(async path => framedJSON(path === '/healthz' ? healthy : version, coding));
        assert.equal(result.state, 'available');
        assert.equal(result.version, 'Tong Panel · experimental-core');
    });

    for (const adjustment of [-1, 1]) {
        test(`rejects ${adjustment} byte health mismatch for ${coding ?? 'absent'} coding`, async () => {
            const result = await loadPanelStatus(async path => path === '/healthz'
                ? framedJSON(healthy, coding, adjustment) : jsonResponse(version));
            assert.equal(result.state, 'unknown');
            assert.equal(result.message, 'Panel response could not be verified. Retry to check again.');
        });
        test(`omits version on ${adjustment} byte mismatch for ${coding ?? 'absent'} coding`, async () => {
            const result = await loadPanelStatus(async path => path === '/healthz'
                ? jsonResponse(healthy) : framedJSON(version, coding, adjustment));
            assert.equal(result.state, 'available');
            assert.equal(result.version, undefined);
            assert.match(result.message, /version information is unavailable/);
        });
    }
}

for (const coding of ['gzip', 'identity, gzip', 'gzip, identity']) {
    test(`skips encoded length comparison for ${coding}`, async () => {
        // A Fetch Response body is already decoded; its header retains the wire length.
        const result = await loadPanelStatus(async path => framedJSON(path === '/healthz' ? healthy : version, coding, 100));
        assert.equal(result.state, 'available');
        assert.equal(result.version, 'Tong Panel · experimental-core');
    });
}

test('counts UTF-8 bytes and preserves large nonempty version stages', async () => {
    const stage = 'é😀' + 'x'.repeat(1024 * 1024);
    const result = await loadPanelStatus(async path => framedJSON(path === '/healthz' ? healthy : { ...version, stage }));
    assert.equal(result.state, 'available');
    assert.equal(result.version, `Tong Panel · ${stage}`);
    const wrongLength = new Response(JSON.stringify({ ...version, stage: 'é😀' }), {
        headers: { 'Content-Type': 'application/json', 'Content-Length': String(JSON.stringify({ ...version, stage: 'é😀' }).length) },
    });
    const mismatch = await loadPanelStatus(async path => path === '/healthz' ? jsonResponse(healthy) : wrongLength);
    assert.equal(mismatch.state, 'available');
    assert.equal(mismatch.version, undefined);
});

test('accepts a version response exactly at the decoded byte limit', async () => {
    const fixedBytes = new TextEncoder().encode(JSON.stringify({ ...version, stage: '' })).byteLength;
    const stage = 'x'.repeat(maxPanelStatusResponseBytes - fixedBytes);
    const body = JSON.stringify({ ...version, stage });
    const bytes = new TextEncoder().encode(body);
    assert.equal(bytes.byteLength, maxPanelStatusResponseBytes);
    const response = new Response(bytes, {
        headers: { 'Content-Type': 'application/json', 'Content-Length': String(bytes.byteLength) },
    });
    const result = await loadPanelStatus(async path => path === '/healthz' ? jsonResponse(healthy) : response);
    assert.equal(result.state, 'available');
    assert.equal(result.version, `Tong Panel · ${stage}`);
});

const oversizedVersionBytes = new TextEncoder().encode(JSON.stringify({
    ...version,
    stage: 'x'.repeat(maxPanelStatusResponseBytes),
}));
assert.ok(oversizedVersionBytes.byteLength > maxPanelStatusResponseBytes);

function oversizedStatusResponse(headers, onCancel) {
    let sent = false;
    return new Response(new ReadableStream({
        pull(controller) {
            if (!sent) {
                sent = true;
                controller.enqueue(oversizedVersionBytes);
            }
        },
        cancel() { onCancel(); },
    }, { highWaterMark: 0 }), {
        headers: { 'Content-Type': 'application/json', ...headers },
    });
}

for (const [label, headers] of [
    ['an absent Content-Length', {}],
    ['a misleading identity Content-Length', { 'Content-Length': '1' }],
    ['a compressed response with a wire Content-Length', { 'Content-Encoding': 'gzip', 'Content-Length': '1' }],
]) {
    test(`cancels a decoded over-limit version response with ${label}`, async () => {
        let cancelled = false;
        const response = oversizedStatusResponse(headers, () => { cancelled = true; });
        const result = await loadPanelStatus(async path => path === '/healthz' ? jsonResponse(healthy) : response);
        assert.equal(result.state, 'available');
        assert.equal(result.version, undefined);
        assert.match(result.message, /version information is unavailable/);
        assert.equal(cancelled, true);
        assert.equal(response.bodyUsed, true);
    });
}

test('treats an over-limit health response as unverifiable and cancels it', async () => {
    let cancelled = false;
    const response = oversizedStatusResponse({}, () => { cancelled = true; });
    const result = await loadPanelStatus(async path => path === '/healthz' ? response : jsonResponse(version));
    assert.equal(result.state, 'unknown');
    assert.equal(result.message, 'Panel response could not be verified. Retry to check again.');
    assert.equal(cancelled, true);
});

test('framed JSON keeps UTF-8 replacement and BOM handling consistent with Response.json', async () => {
    for (const body of [new TextEncoder().encode('\uFEFF' + JSON.stringify(version)),
        new Uint8Array([...new TextEncoder().encode('{"product":"Tong Panel","stage":"'), 0xff, ...new TextEncoder().encode('"}')])]) {
        const expected = await new Response(body).json();
        const result = await loadPanelStatus(async path => path === '/healthz' ? jsonResponse(healthy)
            : new Response(body, { headers: { 'Content-Type': 'application/json', 'Content-Length': String(body.byteLength) } }));
        assert.equal(result.version, `Tong Panel · ${expected.stage}`);
    }
});

for (const length of ['bad', '-1', '1.5', '14, 14', '9007199254740993', '\u00a015\u00a0']) {
    test(`rejects an invalid or unequal declared length ${length}`, async () => {
        const result = await loadPanelStatus(async path => path !== '/healthz' ? jsonResponse(version)
            : new Response(JSON.stringify(healthy), { headers: { 'Content-Type': 'application/json', 'Content-Length': length } }));
        assert.equal(result.state, 'unknown');
    });
}

test('accepts HTTP optional whitespace around a declared decimal length', async () => {
    const reply = new Response(JSON.stringify(healthy), {
        headers: { 'Content-Type': 'application/json', 'Content-Length': ' \t15\t ' },
    });
    assert.equal(reply.headers.get('Content-Length'), '15');
    const result = await loadPanelStatus(async path => path === '/healthz' ? reply : jsonResponse(version));
    assert.equal(result.state, 'available');
});

test('framed malformed JSON stays unknown and failed streams stay unavailable', async () => {
    const malformed = await loadPanelStatus(async path => path !== '/healthz' ? jsonResponse(version)
        : new Response('{', { headers: { 'Content-Type': 'application/json', 'Content-Length': '1' } }));
    assert.equal(malformed.state, 'unknown');
    const failed = await loadPanelStatus(async path => path !== '/healthz' ? jsonResponse(version)
        : new Response(new ReadableStream({ start(controller) { controller.error(new TypeError('connection closed')); } }),
            { headers: { 'Content-Type': 'application/json', 'Content-Length': '15' } }));
    assert.equal(failed.state, 'unavailable');
});

for (const stalledPath of ['/healthz', '/api/v1/version']) {
    test(`framed ${stalledPath} body is cancelled at deadline with the existing fallback`, async t => {
        t.mock.timers.enable({ apis: ['setTimeout'] });
        let bodyCancelled = false, signal;
        const data = stalledPath === '/healthz' ? healthy : version;
        const body = new TextEncoder().encode(JSON.stringify(data));
        const response = new Response(new ReadableStream({ cancel() { bodyCancelled = true; } }), {
            headers: { 'Content-Type': 'application/json', 'Content-Length': String(body.byteLength) },
        });
        const check = loadPanelStatus((path, options) => {
            if (path !== stalledPath) return jsonResponse(path === '/healthz' ? healthy : version);
            signal = options.signal;
            return response;
        });
        await nextTurn();
        assert.equal(response.bodyUsed, true);
        t.mock.timers.tick(2999);
        assert.equal(await Promise.race([check, nextTurn()]), undefined);
        assert.equal(signal.aborted, false);
        t.mock.timers.tick(1);
        const result = await Promise.race([check, nextTurn()]);
        assert.equal(result?.state, stalledPath === '/healthz' ? 'unavailable' : 'available');
        assert.equal(result.version, undefined);
        assert.equal(signal.aborted, true);
        await nextTurn();
        assert.strictEqual(await check, result);
        assert.equal(result.version, undefined);
        assert.equal(bodyCancelled, true);
    });
}

test('reports unavailable when the process health endpoint fails', async () => {
    const failed = jsonResponse(healthy, 503);
    const result = await loadPanelStatus(async (path) => path === '/healthz' ? failed : jsonResponse(version));
    assert.equal(result.state, 'unavailable');
    assert.equal(result.message, 'Panel health check failed. Retry to check again.');
    assert.equal(failed.bodyUsed, false);
});

test('reports unknown when the health response is malformed or unexpected', async () => {
    const invalid = new Response('{', { headers: { 'Content-Type': 'application/json' } });
    const malformed = await loadPanelStatus(async (path) => path === '/healthz' ? invalid : jsonResponse(version));
    assert.equal(malformed.state, 'unknown');
    assert.equal(invalid.bodyUsed, true);

    const unexpected = await loadPanelStatus(async (path) => jsonResponse(path === '/healthz' ? { status: 'degraded' } : version));
    assert.equal(unexpected.state, 'unknown');
});

for (const [status, contentType] of [[206, 'application/json'], [200, 'text/plain'], [200, 'application/json-extra']]) {
    test(`rejects ${status} ${contentType} for health without reading the body`, async () => {
        const invalid = jsonResponse(healthy, status, contentType);
        const result = await loadPanelStatus(async (path) => path === '/healthz' ? invalid : jsonResponse(version));
        assert.equal(result.state, 'unknown');
        assert.equal(invalid.bodyUsed, false);
    });

    test(`omits ${status} ${contentType} version details without reading the body`, async () => {
        const invalid = jsonResponse(version, status, contentType);
        const result = await loadPanelStatus(async (path) => path === '/healthz' ? jsonResponse(healthy) : invalid);
        assert.equal(result.state, 'available');
        assert.equal(result.version, undefined);
        assert.match(result.message, /version information is unavailable/);
        assert.equal(invalid.bodyUsed, false);
    });
}

test('reports unavailable when the health response stream fails after headers arrive', async () => {
    const body = new ReadableStream({
        start(controller) {
            controller.error(new TypeError('connection closed'));
        },
    });
    const failed = new Response(body, { headers: { 'Content-Type': 'application/json' } });
    const result = await loadPanelStatus(async (path) => path === '/healthz' ? failed : jsonResponse(version));
    assert.equal(failed.bodyUsed, true);
    assert.equal(result.state, 'unavailable');
    assert.equal(result.message, 'Panel health check failed. Retry to check again.');
});

test('bounds endpoint waits and reports timeout as unavailable', async () => {
    const result = await loadPanelStatus((_path, { signal }) => new Promise((_resolve, reject) => {
        signal.addEventListener('abort', () => reject(Object.assign(new Error('aborted'), { name: 'AbortError' })), { once: true });
    }), 10);
    assert.equal(result.state, 'unavailable');
});

test('reports unavailable when the health response body times out after headers arrive', async () => {
    let healthBodyAborted = false;
    const result = await loadPanelStatus(async (path, { signal }) => {
        if (path !== '/healthz')
            return jsonResponse(version);
        const body = new ReadableStream({
            start(controller) {
                signal.addEventListener('abort', () => {
                    healthBodyAborted = true;
                    controller.error(signal.reason);
                }, { once: true });
            },
        });
        return new Response(body, { headers: { 'Content-Type': 'application/json' } });
    }, 10);
    assert.equal(healthBodyAborted, true);
    assert.equal(result.state, 'unavailable');
    assert.equal(result.message, 'Panel health check failed. Retry to check again.');
});

test('settles at the deadline when health headers ignore abort and discards a late response', async t => {
    t.mock.timers.enable({ apis: ['setTimeout'] });
    const headers = Promise.withResolvers();
    let healthSignal;
    const check = loadPanelStatus((path, { signal }) => {
        if (path !== '/healthz') return jsonResponse(version);
        healthSignal = signal;
        return headers.promise;
    });

    t.mock.timers.tick(2999);
    assert.equal(await Promise.race([check, nextTurn()]), undefined);
    assert.equal(healthSignal.aborted, false);
    t.mock.timers.tick(1);
    const result = await Promise.race([check, nextTurn()]);
    assert.equal(result?.state, 'unavailable');
    assert.equal(result.message, 'Panel health check failed. Retry to check again.');
    assert.equal(healthSignal.aborted, true);

    const late = jsonResponse(healthy);
    headers.resolve(late);
    await nextTurn();
    assert.equal(late.bodyUsed, false);
});

test('cancels a stalled version body at the deadline and keeps health available', async t => {
    t.mock.timers.enable({ apis: ['setTimeout'] });
    const headers = Promise.withResolvers();
    let bodyCancelled = false, versionSignal;
    const response = new Response(new ReadableStream({
        cancel() { bodyCancelled = true; },
    }), { headers: { 'Content-Type': 'application/json' } });
    const check = loadPanelStatus((path, { signal }) => {
        if (path === '/healthz') return jsonResponse(healthy);
        versionSignal = signal;
        return headers.promise;
    });

    t.mock.timers.tick(2000);
    headers.resolve(response);
    await nextTurn();
    assert.equal(response.bodyUsed, true);
    assert.equal(versionSignal.aborted, false);
    t.mock.timers.tick(1000);
    const result = await Promise.race([check, nextTurn()]);
    assert.equal(result?.state, 'available');
    assert.equal(result.version, undefined);
    assert.equal(result.message, 'Panel process is responding; version information is unavailable.');
    assert.equal(versionSignal.aborted, true);
    await nextTurn();
    assert.equal((await check).version, undefined);
    assert.equal(bodyCancelled, true);
});

test('keeps process availability when version details are unavailable', async () => {
    const result = await loadPanelStatus(async (path) => {
        if (path === '/api/v1/version')
            return jsonResponse({}, 503);
        return jsonResponse(healthy);
    });
    assert.equal(result.state, 'available');
    assert.match(result.message, /version information is unavailable/);
    assert.equal(result.version, undefined);
});

test('allows a retry after a failed check', async () => {
    let checks = 0;
    const fetcher = async (path) => {
        if (checks === 0)
            return jsonResponse({}, 503);
        return jsonResponse(path === '/healthz' ? healthy : version);
    };
    assert.equal((await loadPanelStatus(fetcher)).state, 'unavailable');
    checks++;
    assert.equal((await loadPanelStatus(fetcher)).state, 'available');
});

test('keeps navigation names and refresh control available at phone widths', async () => {
    const root = new URL('../../cmd/tongd/ui/', import.meta.url);
    const [html, css, app] = await Promise.all([
        readFile(new URL('index.html', root), 'utf8'),
        readFile(new URL('style.css', root), 'utf8'),
        readFile(new URL('app.js', root), 'utf8'),
    ]);
    for (const label of ['Home', 'Roadmap', 'Updates', 'Source code'])
        assert.ok(html.includes(`aria-label="${label}"`), `missing navigation label: ${label}`);
    assert.match(html, /id="status" role="status" aria-live="polite" aria-atomic="true"/);
    assert.match(html, /id="refresh-status" type="button">Refresh status/);
    assert.match(css, /\.sidebar nav a:nth-child\(2\),\.sidebar nav a:nth-child\(3\)\{display:flex\}/);
    assert.match(css, /\.sidebar nav\{[^}]*overflow-x:auto/);
    assert.match(app, /refreshStatusButton\?\.addEventListener\('click'/);
    assert.match(html, /id="site-preview-form"/);
    assert.match(html, /<p id="site-preview-status"[^>]*role="status"[^>]*aria-live="polite"/);
    assert.match(app, /sitePreviewOutput\.textContent = config/);
    assert.match(css, /\.site-preview-output\{[^}]*overflow/);
});

test('Refresh button announces a result, blocks duplicate clicks, then retries', async () => {
    class FakeElement {
        constructor() {
            this.attributes = new Map();
            this.children = [];
            this.dataset = {};
            this.listeners = new Map();
            this.classList = { add() {} };
            this.disabled = false;
            this.textContent = '';
        }
        addEventListener(type, callback) { this.listeners.set(type, callback); }
        setAttribute(name, value) { this.attributes.set(name, value); }
        removeAttribute(name) { this.attributes.delete(name); }
        replaceChildren(...children) { this.children = children; }
        append(...children) { this.children.push(...children); }
        appendChild(child) { this.children.push(child); }
        click() {
            if (!this.disabled)
                this.listeners.get('click')?.();
        }
        showModal() {}
        close() {}
    }
    const ids = ['#tiles', '#search', '#status', '#status-version', '#status-checked', '#refresh-status', '#theme', '#intro', '#tour', '#close-tour', '#count'];
    const elements = new Map(ids.map(id => [id, new FakeElement()]));
    const document = {
        querySelector: (selector) => elements.get(selector) ?? null,
        createElement: () => new FakeElement(),
        documentElement: { dataset: {} },
        addEventListener: () => {},
    };
    const pending = [];
    const calls = [];
    const fetcher = (path) => {
        calls.push(path);
        if (calls.length <= 2)
            return new Promise(resolve => pending.push({ path, resolve }));
        return Promise.resolve(jsonResponse(path === '/healthz' ? healthy : version));
    };
    const source = (await readFile(new URL('../../cmd/tongd/ui/app.js', import.meta.url), 'utf8'))
        .replace("import { loadPanelStatus } from './panel-status.mjs';", 'const loadPanelStatus = globalThis.testLoadPanelStatus;')
        .replace("import { loadNginxPreview } from './site-preview.mjs';", 'const loadNginxPreview = globalThis.testLoadNginxPreview;')
        .replace("import { loadSiteDatabasePage } from './site-databases.mjs';", 'const loadSiteDatabasePage = globalThis.testLoadSiteDatabasePage;')
        .replace("import { loadSiteDetails } from './site-details.mjs';", 'const loadSiteDetails = globalThis.testLoadSiteDetails;')
        .replace("import { loadSitesPage } from './sites-list.mjs';", 'const loadSitesPage = globalThis.testLoadSitesPage;')
        .replace("import { mountACMEPreflight } from './acme-preflight.mjs';", 'const mountACMEPreflight = () => {};')
        .replace("import { downloadTenantFile, listTenantFilesPage, previewTenantText, FilesExplorerError } from './files-explorer.mjs';", 'const downloadTenantFile = globalThis.testDownloadTenantFile; const listTenantFilesPage = globalThis.testListTenantFilesPage; const previewTenantText = globalThis.testPreviewTenantText; const FilesExplorerError = class extends Error {};')
        .replace("import { loadMyJobsPage, loadMyJob, MyJobsError } from './my-jobs.mjs';", 'const loadMyJobsPage = globalThis.testLoadMyJobsPage; const loadMyJob = globalThis.testLoadMyJob; const MyJobsError = globalThis.testMyJobsError;')
        .replace(/\nexport \{\};\s*$/, '\n');
    runInNewContext(source, {
        document,
        window: { addEventListener: () => {} },
        testLoadPanelStatus: () => loadPanelStatus(fetcher),
        testLoadMyJobsPage: async () => ({ jobs: [], next_after: '' }),
        testLoadMyJob: async () => ({}),
        testMyJobsError: class extends Error {},
        testLoadNginxPreview: async () => '',
        testDownloadTenantFile: async () => ({}),
        testListTenantFilesPage: async () => ({ entries: [], next_after: '' }),
    });

    const status = elements.get('#status');
    const refresh = elements.get('#refresh-status');
    assert.equal(refresh.disabled, true);
    assert.equal(refresh.attributes.get('aria-busy'), 'true');
    refresh.click();
    assert.equal(calls.length, 2, 'disabled button must suppress overlapping checks');

    for (const item of pending)
        item.resolve(jsonResponse(item.path === '/healthz' ? healthy : version));
    await new Promise(resolve => setTimeout(resolve, 0));
    assert.equal(status.textContent, 'Panel process is responding.');
    assert.equal(refresh.disabled, false);
    assert.equal(refresh.attributes.has('aria-busy'), false);

    refresh.click();
    await new Promise(resolve => setTimeout(resolve, 0));
    assert.equal(calls.length, 4, 'retry should request both read-only endpoints again');
    assert.equal(status.dataset.state, 'available');
    assert.equal(elements.get('#status-version').textContent, 'Tong Panel · experimental-core');
});
