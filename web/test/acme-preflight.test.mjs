import assert from 'node:assert/strict';
import test from 'node:test';
import { loadACMEPreflight, mountACMEPreflight } from '../../cmd/tongd/ui/acme-preflight.mjs';
const snapshot = { site_id: 'site-a', domains: ['primary.example.test'], challenge: 'http-01', snapshot_only: true, execution_enabled: false };
const response = (data, status = 200) => new Response(JSON.stringify(data), { status, headers: { 'Content-Type': 'application/json' } });

test('loads snapshot using only same-origin cookie GET and fixed endpoint', async () => {
    const result = await loadACMEPreflight('site-a', async (path, options) => {
        assert.equal(path, '/api/v1/sites/site-a/preflight/acme-http01');
        assert.equal(options.method, 'GET'); assert.equal(options.credentials, 'same-origin');
        assert.equal(options.redirect, 'error'); assert.equal(options.cache, 'no-store');
        assert.deepEqual(options.headers, { Accept: 'application/json' });
        return response(snapshot);
    });
    assert.deepEqual(result, { siteID: 'site-a', domains: ['primary.example.test'] });
});

test('refuses unsafe input, execution flags, unknown fields and unsafe domains', async () => {
    await assert.rejects(loadACMEPreflight('../other', () => assert.fail('unsafe request')));
    for (const data of [
        { ...snapshot, site_id: 'other' }, { ...snapshot, execution_enabled: true },
        { ...snapshot, snapshot_only: false }, { ...snapshot, secret: 'private-canary' },
        { ...snapshot, challenge: 'dns-01' }, { ...snapshot, domains: [] },
        { ...snapshot, domains: ['<script>private-canary</script>'] },
        { ...snapshot, domains: ['127.0.0.1'] }, { ...snapshot, domains: ['UPPER.test'] },
        { ...snapshot, domains: ['*.example.test'] },
        { ...snapshot, domains: ['x.example.test', 'x.example.test'] },
    ]) await assert.rejects(loadACMEPreflight('site-a', async () => response(data)), error => !error.message.includes('private-canary'));
});

test('bounds body reads and maps failures without reflecting server bodies', async () => {
    for (const status of [401, 403, 404, 409, 503]) {
        await assert.rejects(loadACMEPreflight('site-a', async () => new Response('private-canary', { status })), error => !error.message.includes('private-canary'));
    }
    for (const value of [
        new Response('x'.repeat(16385), { headers: { 'Content-Type': 'application/json' } }),
        new Response(JSON.stringify(snapshot), { headers: { 'Content-Type': 'text/html' } }),
        new Response(JSON.stringify(snapshot), { headers: { 'Content-Type': 'application/json', 'Content-Length': '16385' } }),
        new Response(JSON.stringify(snapshot), { status: 206, headers: { 'Content-Type': 'application/json' } }),
    ]) await assert.rejects(loadACMEPreflight('site-a', async () => value));
});

test('checks the declared length of an identity snapshot and caps decoded snapshots', async () => {
    const text = JSON.stringify(snapshot);
    const bytes = new TextEncoder().encode(text);
    const length = bytes.byteLength;
    const expected = { siteID: snapshot.site_id, domains: snapshot.domains };
    const read = (body, headers) => loadACMEPreflight('site-a', async () => new Response(body, {
        headers: { 'Content-Type': 'application/json', ...headers },
    }));
    for (const encoding of [{}, { 'Content-Encoding': 'IdEnTiTy' }, { 'Content-Encoding': 'Identity,  IDENTITY' }]) {
        assert.deepEqual(await read(text, { ...encoding, 'Content-Length': String(length) }), expected);
        for (const declared of [length - 1, length + 1]) {
            await assert.rejects(read(text, { ...encoding, 'Content-Length': String(declared) }));
        }
    }
    let pulls = 0;
    let canceled = false;
    const overrun = new ReadableStream({
        pull(controller) {
            if (++pulls === 1) controller.enqueue(bytes);
            else controller.close();
        },
        cancel() { canceled = true; },
    }, { highWaterMark: 0 });
    await assert.rejects(read(overrun, { 'Content-Length': String(length - 1) }));
    assert.equal(pulls, 1);
    assert.equal(canceled, true);

    // Fetch exposes decoded bytes even when the header describes the encoded representation.
    for (const coding of ['gzip', 'identity, gzip']) {
        const encoded = { 'Content-Encoding': coding, 'Content-Length': '80' };
        assert.deepEqual(await read(text, encoded), expected);
        await assert.rejects(read(text.padEnd(16385, ' '), encoded));
    }
});

test('cancels rejected status, media type, and length responses without a body pull', async () => {
    for (const [status, headers] of [
        [206, {}], [503, {}], [200, { 'Content-Type': 'application/json-evil' }],
        [200, { 'Content-Length': 'invalid' }], [200, { 'Content-Length': '16385' }],
    ]) {
        let pulled = false;
        let canceled = false;
        const body = new ReadableStream({
            pull(controller) { pulled = true; controller.close(); },
            cancel() { canceled = true; },
        }, { highWaterMark: 0 });
        await assert.rejects(loadACMEPreflight('site-a', async () => new Response(body, {
            status, headers: { 'Content-Type': 'application/json', ...headers },
        })));
        assert.equal(pulled, false);
        assert.equal(canceled, true);
    }
});

test('reports snapshot unavailability for both documented HTTP 503 causes', async t => {
    for (const code of ['auth_unconfigured', 'sites_unavailable']) {
        await t.test(code, async () => {
            const reply = response({ error: { code, message: 'private-canary' } }, 503);
            await assert.rejects(loadACMEPreflight('site-a', async () => reply), {
                message: 'The certificate domain snapshot is unavailable on this server.',
            });
        });
    }
});

test('abort settles ignored fetch and stalled body reads', async () => {
    const first = new AbortController();
    const pending = loadACMEPreflight('site-a', () => new Promise(() => {}), first.signal);
    first.abort(); await assert.rejects(pending);
    const second = new AbortController();
    const body = new ReadableStream({ start() {} });
    const reading = loadACMEPreflight('site-a', async () => new Response(body, { headers: { 'Content-Type': 'application/json' } }), second.signal);
    await new Promise(resolve => setImmediate(resolve)); second.abort(); await assert.rejects(reading);
});


test('denials retain only the HTTP status and generic client message', async () => {
    for (const status of [401, 403, 404]) {
        await assert.rejects(loadACMEPreflight('site-a', async () => response({ private: 'private-canary' }, status)), error => {
            assert.equal(error.status, status);
            assert.equal(error.message.includes('private-canary'), false);
            if (status === 404) assert.equal(error.message, 'This site is not available in your workspace.');
            return true;
        });
    }
});

test('mounted invalidation aborts a pending snapshot and suppresses its late completion', async () => {
    const elements = new Map();
    for (const id of ['form', 'id', 'status', 'domains', 'submit']) elements.set('#acme-preflight-' + id, {
        dataset: {}, value: 'site-a', listeners: {}, children: [],
        addEventListener(type, handler) { this.listeners[type] = handler; },
        replaceChildren() { this.children = []; }, append(item) { this.children.push(item); },
        setAttribute() {}, removeAttribute() {},
    });
    const root = { querySelector: id => elements.get(id), createElement: () => ({}), addEventListener() {} };
    const originalFetch = Object.getOwnPropertyDescriptor(globalThis, 'fetch');
    const originalAddEventListener = Object.getOwnPropertyDescriptor(globalThis, 'addEventListener');
    const pageEvents = new EventTarget();
    let release, signal;
    try {
        globalThis.fetch = (_path, options) => { signal = options.signal; return new Promise(resolve => { release = resolve; }); };
        globalThis.addEventListener = pageEvents.addEventListener.bind(pageEvents);
        mountACMEPreflight(root);
        const pending = elements.get('#acme-preflight-form').listeners.submit({ preventDefault() {} });
        pageEvents.dispatchEvent(new Event('pagehide'));
        assert.equal(signal.aborted, true);
        release(response(snapshot));
        await pending;
        assert.equal(elements.get('#acme-preflight-domains').hidden, true);
        assert.deepEqual(elements.get('#acme-preflight-domains').children, []);
        assert.equal(elements.get('#acme-preflight-status').textContent, 'No certificate domain snapshot loaded.');
        assert.equal(elements.get('#acme-preflight-status').dataset.state, '');
        assert.equal(elements.get('#acme-preflight-submit').disabled, false);
    } finally {
        if (originalFetch) Object.defineProperty(globalThis, 'fetch', originalFetch);
        else delete globalThis.fetch;
        if (originalAddEventListener) Object.defineProperty(globalThis, 'addEventListener', originalAddEventListener);
        else delete globalThis.addEventListener;
    }
});
