import assert from 'node:assert/strict';
import test from 'node:test';
import { setImmediate as nextTurn } from 'node:timers/promises';
import { loadNginxPreview } from '../../cmd/tongd/ui/site-preview.mjs';

const response = (status, body, contentType = 'text/plain; charset=utf-8') => new Response(body, {
    status,
    headers: { 'Content-Type': contentType },
});

test('loads same-origin Nginx preview with cookie credentials and no bearer token', async () => {
    let request;
    const config = await loadNginxPreview('site-a_1', async (path, options) => {
        request = { path, options };
        return response(200, 'server_name example.test;');
    });
    assert.equal(config, 'server_name example.test;');
    assert.equal(request.path, '/api/v1/sites/site-a_1/preview/nginx');
    assert.equal(request.options.method, 'GET');
    assert.equal(request.options.credentials, 'same-origin');
    assert.equal(request.options.cache, 'no-store');
    assert.equal(request.options.headers.Accept, 'text/plain');
    assert.equal('Authorization' in request.options.headers, false);
    assert.ok(request.options.signal instanceof AbortSignal);
});

test('rejects malformed site IDs before making a request', async () => {
    const requests = [];
    for (const id of ['../other', '-demo', 'demo-', '-', '', 'a'.repeat(64), null, undefined, 42, ['demo']]) {
        await assert.rejects(loadNginxPreview(id, async path => {
            requests.push(path);
            return response(200, 'server {}');
        }), /site ID/);
    }
    assert.deepEqual(requests, []);
});

test('accepts catalog site IDs at the one and 63 character boundaries', async () => {
    for (const id of ['_', 'A', '_team--42_', 'A' + '-'.repeat(61) + '_']) {
        const config = await loadNginxPreview(id, async path => {
            assert.equal(path, `/api/v1/sites/${id}/preview/nginx`);
            return response(200, 'server {}');
        });
        assert.equal(config, 'server {}');
    }
});

test('maps authorization and readiness failures to fixed actionable messages', async () => {
    await assert.rejects(loadNginxPreview('site-a', async () => response(401, JSON.stringify({ error: { code: 'unauthorized' } }), 'application/json')), /secure browser session/);
    await assert.rejects(loadNginxPreview('site-a', async () => response(409, JSON.stringify({ error: { code: 'site_not_ready' } }), 'application/json')), /Verify the site/);
    await assert.rejects(loadNginxPreview('site-a', async () => response(503, JSON.stringify({ error: { code: 'site_preview_unavailable' } }), 'application/json')), /not enabled/);
});

test('accepts error JSON at the byte limit', async () => {
    const body = JSON.stringify({ error: { code: 'site_preview_unavailable' } });
    const bodyBytes = new TextEncoder().encode(body);
    const padded = body + ' '.repeat(16 * 1024 - bodyBytes.byteLength);
    assert.equal(new TextEncoder().encode(padded).byteLength, 16 * 1024);
    await assert.rejects(loadNginxPreview('site-a', async () => response(503, padded, 'application/json')), /not enabled/);
});

test('uses generic guidance and cancels a one-chunk error body at 16 KiB + 1 byte', async () => {
    const text = JSON.stringify({ error: { code: 'site_preview_unavailable' } });
    const prefix = new TextEncoder().encode(text);
    const bytes = new TextEncoder().encode(text + ' '.repeat(16 * 1024 + 1 - prefix.byteLength));
    assert.equal(bytes.byteLength, 16 * 1024 + 1);
    let cancelled = false;
    const body = new ReadableStream({
        start(controller) {
            controller.enqueue(bytes);
        },
        cancel() {
            cancelled = true;
        },
    });
    await assert.rejects(loadNginxPreview('site-a', async () => response(503, body, 'application/json')), {
        message: 'The site preview could not be loaded. Try again.',
    });
    assert.equal(cancelled, true);
});

test('uses the UTF-8 byte limit for multibyte error JSON and cancels the body', async () => {
    const text = JSON.stringify({
        error: { code: 'site_preview_unavailable' },
        details: 'é'.repeat(8200),
    });
    const bytes = new TextEncoder().encode(text);
    assert.ok(text.length < 16 * 1024);
    assert.ok(bytes.byteLength > 16 * 1024);
    let cancelled = false;
    const body = new ReadableStream({
        start(controller) {
            controller.enqueue(bytes);
        },
        cancel() {
            cancelled = true;
        },
    });
    await assert.rejects(loadNginxPreview('site-a', async () => response(503, body, 'application/json')), {
        message: 'The site preview could not be loaded. Try again.',
    });
    assert.equal(cancelled, true);
});

test('uses generic guidance and cancels error bodies that exceed the byte limit', async () => {
    const chunks = [
        new TextEncoder().encode(JSON.stringify({ error: { code: 'site_preview_unavailable' } })),
        new TextEncoder().encode(' '.repeat(16 * 1024)),
    ];
    let cancelled = false;
    const body = new ReadableStream({
        start(controller) {
            for (const chunk of chunks)
                controller.enqueue(chunk);
        },
        cancel() {
            cancelled = true;
        },
    });
    await assert.rejects(loadNginxPreview('site-a', async () => response(503, body, 'application/json')), {
        message: 'The site preview could not be loaded. Try again.',
    });
    assert.equal(cancelled, true);
});

test('maps an aborted HTTP error body to timeout guidance', async () => {
    const body = new ReadableStream({
        start(controller) {
            controller.error(new DOMException('private transport detail', 'AbortError'));
        },
    });
    const reply = response(503, body, 'application/json');
    await assert.rejects(loadNginxPreview('site-a', async () => reply), {
        message: 'The preview request timed out. Try again.',
    });
});

test('an ignored header abort settles at ten seconds and a late reply is never read', async t => {
    t.mock.timers.enable({ apis: ['setTimeout'] });
    const headers = Promise.withResolvers();
    let signal;
    const outcome = loadNginxPreview('site-a', (_path, options) => {
        signal = options.signal;
        return headers.promise;
    }).catch(error => error);

    t.mock.timers.tick(9999);
    assert.equal(await Promise.race([outcome, nextTurn()]), undefined);
    assert.equal(signal.aborted, false);
    t.mock.timers.tick(1);
    const failure = await Promise.race([outcome, nextTurn()]);
    assert.equal(failure?.message, 'The preview request timed out. Try again.');
    assert.equal(signal.aborted, true);

    const late = response(200, 'server {}');
    headers.resolve(late);
    await nextTurn();
    assert.equal(late.bodyUsed, false);
    assert.strictEqual(await outcome, failure);
});

for (const [name, status, contentType, hasLength] of [
    ['text', 200, 'text/plain', false],
    ['text with a declared length', 200, 'text/plain', true],
    ['error JSON', 409, 'application/json', false],
]) {
    test(`a stalled ${name} body shares the header deadline and ignores late completion`, async t => {
        t.mock.timers.enable({ apis: ['setTimeout'] });
        const headers = Promise.withResolvers();
        const text = status === 200 ? 'server {}' : JSON.stringify({ error: { code: 'site_not_ready' } });
        const bytes = new TextEncoder().encode(text);
        let stream, signal;
        const reply = new Response(new ReadableStream({ start(controller) { stream = controller; } }), {
            status, headers: { 'Content-Type': contentType, ...(hasLength ? { 'Content-Length': String(bytes.byteLength) } : {}) },
        });
        const outcome = loadNginxPreview('site-a', (_path, options) => {
            signal = options.signal;
            return headers.promise;
        }).catch(error => error);

        t.mock.timers.tick(4000);
        headers.resolve(reply);
        await nextTurn();
        assert.equal(reply.bodyUsed, true);
        t.mock.timers.tick(5999);
        assert.equal(await Promise.race([outcome, nextTurn()]), undefined);
        assert.equal(signal.aborted, false);
        t.mock.timers.tick(1);
        const failure = await Promise.race([outcome, nextTurn()]);
        assert.equal(failure?.message, 'The preview request timed out. Try again.');
        assert.equal(signal.aborted, true);

        stream.enqueue(bytes);
        stream.close();
        await nextTurn();
        assert.strictEqual(await outcome, failure);
    });
}

test('checks complete unencoded preview bytes before UTF-8 decoding', async () => {
    const config = '# café\nserver {}';
    const bytes = new TextEncoder().encode('\uFEFF' + config);
    const read = (length, encoding) => loadNginxPreview('site-a', async () => new Response(bytes, {
        headers: {
            'Content-Type': 'text/plain',
            ...(length === undefined ? {} : { 'Content-Length': String(length) }),
            ...(encoding ? { 'Content-Encoding': encoding } : {}),
        },
    }));
    const invalid = { message: 'The server returned an unexpected preview format.' };
    for (const encoding of [undefined, 'Identity', 'Identity,  IDENTITY', 'identity,, identity']) {
        await assert.rejects(read(bytes.byteLength - 1, encoding), invalid);
        await assert.rejects(read(bytes.byteLength + 1, encoding), invalid);
        assert.equal(await read(bytes.byteLength, encoding), config);
    }
    await assert.rejects(read('invalid'), invalid);
    await assert.rejects(read('\u00a0' + bytes.byteLength + '\u00a0'), invalid);
    assert.equal(await read(), config);
    assert.equal(await read(2, 'gzip'), config);
    assert.equal(await read(2, 'identity, gzip'), config);
});

test('uses generic guidance for an inherited property name in the error code', async () => {
    const reply = response(500, JSON.stringify({ error: { code: 'constructor' } }), 'application/json');
    await assert.rejects(loadNginxPreview('site-a', async () => reply), {
        message: 'The site preview could not be loaded. Try again.',
    });
});

test('rejects unexpected response types and hides server error text', async () => {
    await assert.rejects(loadNginxPreview('site-a', async () => response(200, '<script>unsafe</script>', 'text/html')), /unexpected preview format/);
    await assert.rejects(loadNginxPreview('site-a', async () => response(500, '<html>secret host detail</html>', 'text/html')), error => {
        assert.match(error.message, /could not be loaded/);
        assert.doesNotMatch(error.message, /secret host detail/);
        return true;
    });
});

test('accepts a mixed-case plain text media type with parameters', async () => {
    const reply = response(200, 'server_name example.test;', 'Text/Plain ; charset=UTF-8');
    assert.equal(await loadNginxPreview('site-a', async () => reply), 'server_name example.test;');
});

test('rejects unexpected successful responses without consuming preview text', async t => {
    for (const [status, contentType, body] of [
        [206, 'text/plain; charset=utf-8', 'partial configuration'],
        [204, 'text/plain', null],
        [200, 'text/plain-evil', 'different media type'],
    ]) {
        await t.test(`${status} ${contentType}`, async () => {
            const reply = response(status, body, contentType);
            await assert.rejects(loadNginxPreview('site-a', async () => reply), {
                message: 'The server returned an unexpected preview format.',
            });
            assert.equal(reply.bodyUsed, false);
        });
    }
});
