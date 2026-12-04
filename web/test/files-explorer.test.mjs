import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import {
    downloadTenantFile, FilesExplorerError, listTenantFiles, listTenantFilesPage, previewTenantText, validateFilesPath,
} from '../../cmd/tongd/ui/files-explorer.mjs';

const jsonResponse = (body, status = 200, contentType = 'application/json') => new Response(JSON.stringify(body), {
    status, headers: { 'Content-Type': contentType },
});
const maxListingResponseBytes = 2 * 1024 * 1024;

function streamingJSONResponse(bytes, headers = {}, chunkSize = bytes.byteLength, onCancel = () => {}) {
    let offset = 0;
    return new Response(new ReadableStream({
        pull(controller) {
            if (offset === bytes.byteLength) {
                controller.close();
                return;
            }
            const end = Math.min(offset + chunkSize, bytes.byteLength);
            controller.enqueue(bytes.subarray(offset, end));
            offset = end;
        },
        cancel() { onCancel(); },
    }, { highWaterMark: 0 }), {
        headers: { 'Content-Type': 'application/json', ...headers },
    });
}

test('validates relative paths before making a same-origin read-only listing request', async () => {
    const calls = [];
    const entries = await listTenantFiles('htdocs/site one', async (url, options) => {
        calls.push({ url, options });
        return jsonResponse({ entries: [{ name: 'index.html', kind: 'file', size: 5 }] }, 200, 'Application/JSON ; charset=UTF-8');
    });
    assert.deepEqual(entries, [{ name: 'index.html', kind: 'file', size: 5 }]);
    assert.equal(calls.length, 1);
    assert.equal(calls[0].url, '/api/v1/files?path=htdocs%2Fsite+one');
    assert.equal(calls[0].options.method, 'GET');
    assert.equal(calls[0].options.credentials, 'same-origin');
    assert.equal(calls[0].options.cache, 'no-store');
    assert.equal(calls[0].options.headers.Accept, 'application/json');
    assert.equal('Authorization' in calls[0].options.headers, false);
    assert.ok(calls[0].options.signal instanceof AbortSignal);
});

test('rejects traversal, absolute, empty-segment and backslash paths without fetching', async () => {
    for (const path of ['../secret', 'a/../../secret', '/etc/passwd', 'a//b', 'a\\b', 'a/./b', 'a/'])
        assert.throws(() => validateFilesPath(path), FilesExplorerError, path);
    let calls = 0;
    await assert.rejects(listTenantFiles('../secret', async () => { calls++; }), FilesExplorerError);
    assert.equal(calls, 0);
});

test('maps authorization and not-found responses to fixed guidance', async () => {
    for (const [status, expected] of [
        [401, /secure browser session/],
        [403, /cannot access/],
        [404, /not available/],
    ]) {
        const reply = new Response('raw internal path', { status, headers: { 'Content-Type': 'text/plain' } });
        await assert.rejects(listTenantFiles('', async () => reply), { name: 'FilesExplorerError', status, message: expected });
        assert.equal(reply.bodyUsed, false);
    }
});

test('uses the same fixed Files guidance for both documented HTTP 503 causes', async t => {
    for (const code of ['auth_unconfigured', 'files_unavailable']) {
        await t.test(code, async () => {
            const reply = jsonResponse({ error: { code, message: 'private diagnostic details' } }, 503);
            await assert.rejects(listTenantFiles('', async () => reply), {
                name: 'FilesExplorerError',
                status: 503,
                message: 'File access is unavailable on this server.',
            });
            assert.equal(reply.bodyUsed, false);
        });
    }
});

test('rejects unexpected successful directory listings before parsing the response body', async t => {
    for (const [status, contentType] of [[206, 'application/json'], [200, 'application/json-evil']]) {
        await t.test(`${status} ${contentType}`, async () => {
            const reply = jsonResponse({ entries: [], next_after: '' }, status, contentType);
            await assert.rejects(listTenantFilesPage('', '', async () => reply), {
                name: 'FilesExplorerError', message: 'The server returned an unexpected file listing.',
            });
            assert.equal(reply.bodyUsed, false);
        });
    }
});

test('rejects malformed and unsafe listing records without reflecting names', async () => {
    for (const entries of [
        [{ name: '../secret', kind: 'file', size: 2 }],
        [{ name: 'link', kind: 'symlink', size: -1 }],
        [{ name: 'file', kind: 'html', size: 2 }],
        Array.from({ length: 1001 }, () => ({ name: 'x', kind: 'file', size: 0 })),
    ]) {
        await assert.rejects(listTenantFiles('', async () => jsonResponse({ entries })), /unexpected file listing/);
    }
    const malformed = new Response('sensitive', { headers: { 'Content-Type': 'application/json' } });
    await assert.rejects(listTenantFiles('', async () => malformed), /unexpected file listing/);
    assert.equal(malformed.bodyUsed, true);
});

const listingClients = [
    ['legacy', fetcher => listTenantFiles('', fetcher), { entries: [] }, []],
    ['paged', fetcher => listTenantFilesPage('', '', fetcher), { entries: [], next_after: '' }, { entries: [], next_after: '' }],
];

for (const [label, load, body, expected] of listingClients) {
    test(`accepts a ${label} listing exactly at the decoded byte limit`, async () => {
        const json = JSON.stringify(body);
        const jsonBytes = new TextEncoder().encode(json);
        const bytes = new TextEncoder().encode(`${json}${' '.repeat(maxListingResponseBytes - jsonBytes.byteLength)}`);
        assert.equal(bytes.byteLength, maxListingResponseBytes);
        const response = streamingJSONResponse(bytes, {}, maxListingResponseBytes / 2);
        assert.deepEqual(await load(async () => response), expected);
    });
}

test('accepts a maximum-sized built-in page below the decoded byte limit', async () => {
    const entries = Array.from({ length: 1000 }, (_, index) => ({
        name: `${String(index).padStart(4, '0')}${'&'.repeat(251)}`,
        kind: 'file',
        size: Number.MAX_SAFE_INTEGER,
    }));
    const body = { entries, next_after: entries.at(-1).name };
    // Go's JSON encoder escapes HTML-sensitive characters in server responses.
    const bytes = new TextEncoder().encode(JSON.stringify(body).replaceAll('&', '\\u0026'));
    assert.ok(bytes.byteLength < maxListingResponseBytes);
    assert.ok(bytes.byteLength > 1_500_000, 'exercise near-worst-case JSON escaping for 255-byte names');
    const page = await listTenantFilesPage('', '', async () => streamingJSONResponse(bytes, {}, 16 * 1024));
    assert.equal(page.entries.length, 1000);
    assert.equal(page.entries[0].name, entries[0].name);
    assert.equal(page.entries.at(-1).name, entries.at(-1).name);
    assert.equal(page.next_after, entries.at(-1).name);
});

const oversizedListingBodies = [
    ['legacy', fetcher => listTenantFiles('', fetcher), JSON.stringify({ entries: [] })],
    ['paged', fetcher => listTenantFilesPage('', '', fetcher), JSON.stringify({ entries: [], next_after: '' })],
];
const overLimitHeaders = [
    ['absent Content-Length', {}],
    ['misleading identity Content-Length', { 'Content-Length': '1' }],
    ['compressed wire Content-Length', { 'Content-Encoding': 'gzip', 'Content-Length': '1' }],
];

for (const [clientLabel, load, json] of oversizedListingBodies) {
    for (const [headerLabel, headers] of overLimitHeaders) {
        test(`cancels an over-limit ${clientLabel} listing with ${headerLabel}`, async () => {
            const jsonBytes = new TextEncoder().encode(json);
            const bytes = new Uint8Array(maxListingResponseBytes + 1);
            bytes.set(jsonBytes);
            bytes.fill(0x20, jsonBytes.byteLength);
            let cancelled = false;
            const response = streamingJSONResponse(bytes, headers, maxListingResponseBytes - 1, () => { cancelled = true; });
            // For a compressed response the stream models Fetch's decoded body; the header length is only the wire length.
            await assert.rejects(load(async () => response), {
                name: 'FilesExplorerError',
                message: 'The server returned an unexpected file listing.',
            });
            assert.equal(cancelled, true);
            assert.equal(response.bodyUsed, true);
            assert.equal(response.body.locked, false);
        });
    }
}

for (const [label, load] of listingClients) {
    test(`preserves malformed JSON errors for the ${label} listing path`, async () => {
        const response = new Response('{', { headers: { 'Content-Type': 'application/json' } });
        await assert.rejects(load(async () => response), {
            name: 'FilesExplorerError',
            message: 'The server returned an unexpected file listing.',
        });
        assert.equal(response.bodyUsed, true);
    });
}

test('downloads only selected regular files through same-origin GET and returns an inert binary blob', async () => {
    let call;
    const result = await downloadTenantFile('public/hello world.txt', async (url, options) => {
        call = { url, options };
        return new Response('hello', { headers: { 'Content-Type': 'application/octet-stream' } });
    });
    assert.equal(call.url, '/api/v1/files/content?path=public%2Fhello+world.txt');
    assert.equal(call.options.method, 'GET');
    assert.equal(call.options.credentials, 'same-origin');
    assert.equal(call.options.cache, 'no-store');
    assert.equal(call.options.headers.Accept, 'application/octet-stream');
    assert.equal('Authorization' in call.options.headers, false);
    assert.equal(result.name, 'hello world.txt');
    assert.equal(result.blob.type, 'application/octet-stream');
    assert.equal(await result.blob.text(), 'hello');
});

test('rejects oversized or malformed declared download lengths before pulling content', async () => {
    for (const length of ['16777217', 'invalid', '-1']) {
        let pulls = 0;
        let cancelled = false;
        const reply = new Response(new ReadableStream({
            pull() { pulls++; },
            cancel() { cancelled = true; },
        }, { highWaterMark: 0 }), {
            headers: { 'Content-Type': 'application/octet-stream', 'Content-Length': length },
        });
        await assert.rejects(downloadTenantFile('large.bin', async () => reply), /supported download limit/);
        assert.equal(pulls, 0);
        assert.equal(cancelled, true);
        assert.equal(reply.body.locked, false);
    }
});

test('caps streamed downloads with absent or understated lengths and cancels on overrun', async () => {
    for (const length of [null, '1']) {
        let pulls = 0;
        let cancelled = false;
        const reply = new Response(new ReadableStream({
            pull(controller) {
                pulls++;
                controller.enqueue(new Uint8Array(pulls === 1 ? 16 * 1024 * 1024 : 1));
            },
            cancel() { cancelled = true; },
        }, { highWaterMark: 0 }), {
            headers: { 'Content-Type': 'application/octet-stream', ...(length === null ? {} : { 'Content-Length': length }) },
        });
        reply.arrayBuffer = () => { throw new Error('must not buffer the response'); };
        await assert.rejects(downloadTenantFile('large.bin', async () => reply), /supported download limit/);
        assert.equal(pulls, 2);
        assert.equal(cancelled, true);
        assert.equal(reply.body.locked, false);
    }
});

test('rejects an oversized first chunk or non-binary chunk and cancels the stream', async () => {
    for (const chunk of [new Uint8Array(16 * 1024 * 1024 + 1), 'not bytes']) {
        let cancelled = false;
        const reply = new Response(new ReadableStream({
            pull(controller) { controller.enqueue(chunk); },
            cancel() { cancelled = true; },
        }, { highWaterMark: 0 }), { headers: { 'Content-Type': 'application/octet-stream' } });
        await assert.rejects(downloadTenantFile('bad.bin', async () => reply), /supported download limit/);
        assert.equal(cancelled, true);
        assert.equal(reply.body.locked, false);
    }
});

test('accepts a streamed download exactly at the limit and an empty null body', async () => {
    const reply = new Response(new ReadableStream({
        start(controller) {
            controller.enqueue(new Uint8Array(8 * 1024 * 1024));
            controller.enqueue(new Uint8Array(8 * 1024 * 1024));
            controller.close();
        },
    }), { headers: { 'Content-Type': 'application/octet-stream', 'Content-Length': '16777216' } });
    assert.equal((await downloadTenantFile('limit.bin', async () => reply)).blob.size, 16777216);
    assert.equal(reply.body.locked, false);
    const empty = new Response(null, { headers: { 'Content-Type': 'application/octet-stream' } });
    assert.equal((await downloadTenantFile('empty.bin', async () => empty)).blob.size, 0);
});

test('rejects null, short and long unencoded bodies whose declared length does not match', async () => {
    for (const [body, length] of [[null, '1'], ['ab', '3'], ['ab', '1'], ['a', '0']]) {
        for (const encoding of [null, 'identity', 'identity, identity']) {
            const reply = new Response(body, { headers: {
                'Content-Type': 'application/octet-stream', 'Content-Length': length,
                ...(encoding ? { 'Content-Encoding': encoding } : {}),
            } });
            await assert.rejects(downloadTenantFile('file', async () => reply), /response could not be read/);
        }
    }
    const decoded = new Response('decoded content', { headers: {
        'Content-Type': 'application/octet-stream', 'Content-Length': '2', 'Content-Encoding': 'gzip',
    } });
    assert.equal(await (await downloadTenantFile('file', async () => decoded)).blob.text(), 'decoded content');
});

test('copies source views into owned coalesced blocks before the next read', async t => {
    const backing = new Uint8Array(2 * 1024 * 1024);
    const view = backing.subarray(7, 8);
    let pulls = 0;
    const reply = new Response(new ReadableStream({
        pull(controller) {
            if (pulls === 65537) { controller.close(); return; }
            view[0] = pulls++ % 256;
            controller.enqueue(view);
        },
    }, { highWaterMark: 0 }), { headers: { 'Content-Type': 'application/octet-stream' } });
    const NativeBlob = globalThis.Blob;
    let parts;
    t.mock.method(globalThis, 'Blob', function(chunks, options) {
        parts = chunks;
        return new NativeBlob(chunks, options);
    });
    const result = await downloadTenantFile('file', async () => reply);
    assert.equal(parts.length, 2);
    assert.deepEqual(parts.map(part => part.byteLength), [65536, 1]);
    assert.ok(parts.every(part => part.buffer !== backing.buffer && part.buffer.byteLength <= 65536));
    const bytes = new Uint8Array(await result.blob.arrayBuffer());
    assert.equal(bytes.length, 65537);
    assert.ok(bytes.every((byte, index) => byte === index % 256));
});

test('cancels rejected download status and MIME bodies before pulling content', async () => {
    for (const [status, type, message] of [
        [403, 'application/octet-stream', /cannot access/],
        [206, 'application/octet-stream', /unexpected file format/],
        [200, 'text/html', /unexpected file format/],
    ]) {
        let pulls = 0;
        let cancelled = false;
        const reply = new Response(new ReadableStream({
            pull() { pulls++; },
            cancel() { cancelled = true; },
        }, { highWaterMark: 0 }), { status, headers: { 'Content-Type': type } });
        await assert.rejects(downloadTenantFile('file', async () => reply), message);
        assert.equal(pulls, 0);
        assert.equal(cancelled, true);
        assert.equal(reply.body.locked, false);
    }
});

test('preserves download format, network, body failure and timeout guidance', async () => {
    const wrongType = new Response('private', { headers: { 'Content-Type': 'text/html' } });
    await assert.rejects(downloadTenantFile('redirect.html', async () => wrongType), /unexpected file format/);
    assert.equal(wrongType.bodyUsed, true);
    await assert.rejects(downloadTenantFile('file', async () => { throw new Error('private'); }), /could not be reached/);
    const broken = new Response(new ReadableStream({
        start(controller) { controller.error(new Error('private')); },
    }), { headers: { 'Content-Type': 'application/octet-stream' } });
    await assert.rejects(downloadTenantFile('file', async () => broken), /response could not be read/);
    assert.equal(broken.body.locked, false);
    await assert.rejects(downloadTenantFile('file', async (_url, { signal }) => new Response(new ReadableStream({
        start(controller) {
            signal.addEventListener('abort', () => controller.error(new DOMException('private', 'AbortError')), { once: true });
        },
    }), { headers: { 'Content-Type': 'application/octet-stream' } }), 10), /download timed out/);
});

test('rejects partial files before reading download or preview content', async t => {
    for (const read of [downloadTenantFile, previewTenantText]) {
        await t.test(read.name, async () => {
            const reply = new Response('part', {
                status: 206,
                headers: { 'Content-Type': 'application/octet-stream', 'Content-Range': 'bytes 0-3/8' },
            });
            await assert.rejects(read('notes.txt', async () => reply), {
                name: 'FilesExplorerError', message: 'The server returned an unexpected file format.',
            });
            assert.equal(reply.bodyUsed, read === downloadTenantFile);
        });
    }
});

test('accepts a zero-byte HTTP 200 file for download and text preview', async () => {
    const emptyFile = async () => new Response(new Uint8Array(0), {
        status: 200,
        headers: { 'Content-Type': 'application/octet-stream', 'Content-Length': '0' },
    });
    const file = await downloadTenantFile('empty.txt', emptyFile);
    assert.equal(file.blob.size, 0);
    assert.equal(await previewTenantText('empty.txt', emptyFile), '');
});

test('uses bounded requests and maps network failures without surfacing internals', async () => {
    await assert.rejects(listTenantFiles('', async (_url, { signal }) => new Promise((_resolve, reject) => {
        signal.addEventListener('abort', () => reject(Object.assign(new Error('secret'), { name: 'AbortError' })), { once: true });
    }), 10), /timed out/);
    let bodyCancelled = false;
    const stalledBody = new Response(new ReadableStream({
        cancel() { bodyCancelled = true; },
    }, { highWaterMark: 0 }), { headers: { 'Content-Type': 'application/json' } });
    await assert.rejects(listTenantFiles('', async () => stalledBody, 10), /timed out/);
    assert.equal(bodyCancelled, true);
    await assert.rejects(listTenantFiles('', async () => { throw new Error('private host path'); }), /could not be reached/);
});

test('wires an accessible read-only explorer without upload, edit or delete controls', async () => {
    const root = new URL('../../cmd/tongd/ui/', import.meta.url);
    const [html, app, css] = await Promise.all([
        readFile(new URL('index.html', root), 'utf8'),
        readFile(new URL('app.js', root), 'utf8'),
        readFile(new URL('style.css', root), 'utf8'),
    ]);
    assert.match(html, /id="files-explorer-title"/);
    assert.match(html, /id="files-refresh" type="button"/);
    assert.match(html, /id="files-status" class="files-status" role="status" aria-live="polite"/);
    assert.match(app, /import \{ downloadTenantFile, listTenantFilesPage, previewTenantText, FilesExplorerError \} from '\.\/files-explorer\.mjs'/);
    assert.match(app, /name\.textContent =/);
    assert.match(html, /Files are not loaded/);
    assert.match(app, /filesRefresh\?\.addEventListener\('click'/);
    assert.match(css, /\.files-list\{/);
    assert.doesNotMatch(html, /type="file"|>Upload<|>Delete<|>Edit</);
});

test('loads a single paged directory response using the encoded cursor', async () => {
    let request;
    const expected = { entries: [{ name: 'new', kind: 'file', size: 1 }], next_after: 'new' };
    const page = await listTenantFilesPage('site', 'last name', async url => {
        request = url;
        return jsonResponse(expected);
    });
    assert.equal(request, '/api/v1/files?path=site&page=1&after=last%20name');
    assert.deepEqual(page, expected);
});

test('accepts 255-byte UTF-8 entry names and continuation cursors', async () => {
    const atLimit = 'é'.repeat(127) + 'a';
    const first = { entries: [{ name: atLimit, kind: 'file', size: 0 }], next_after: atLimit };
    assert.deepEqual(await listTenantFilesPage('', '', async () => jsonResponse(first)), first);
    const last = { entries: [], next_after: '' };
    assert.deepEqual(await listTenantFilesPage('', atLimit, async url => {
        assert.equal(new URLSearchParams(url.split('?')[1]).get('after'), atLimit);
        return jsonResponse(last);
    }), last);
});

test('rejects invalid UTF-8 names and names over 255 bytes in the request and response', async t => {
    for (const [label, name] of [['256 bytes', 'é'.repeat(128)], ['unpaired surrogate', '\uD800']]) {
        await t.test(label, async () => {
            let calls = 0;
            await assert.rejects(listTenantFilesPage('', name, async () => {
                calls++;
                return jsonResponse({ entries: [], next_after: '' });
            }), { name: 'FilesExplorerError', message: 'The file page is invalid. Refresh the folder.' });
            assert.equal(calls, 0);
            for (const body of [
                { entries: [{ name, kind: 'file', size: 0 }], next_after: '' },
                { entries: [], next_after: name },
            ]) {
                await assert.rejects(listTenantFilesPage('', '', async () => jsonResponse(body)),
                    { name: 'FilesExplorerError', message: 'The server returned an unexpected file listing.' });
            }
        });
    }
});

test('rejects a prefix that cannot be represented as UTF-8 before requesting a page', async () => {
    let calls = 0;
    await assert.rejects(listTenantFilesPage('', '', async () => {
        calls++;
        return jsonResponse({ entries: [], next_after: '' });
    }, undefined, '\uD800'), { name: 'FilesExplorerError', message: 'The filename prefix is invalid.' });
    assert.equal(calls, 0);
});

test('requires nonempty continuations to advance in Go UTF-8 order even across empty pages', async () => {
    const load = (after, next) => listTenantFilesPage('', after, async () => jsonResponse({ entries: [], next_after: next }));
    const bmp = '\uE000';
    const supplementary = '\u{10000}';
    for (const [after, next] of [['a', 'aa'], [bmp, supplementary]]) {
        assert.deepEqual(await load(after, next), { entries: [], next_after: next });
    }
    for (const [after, next] of [['same', 'same'], ['b', 'a'], ['aa', 'a'], [supplementary, bmp], ['a', null], ['a', undefined]]) {
        await assert.rejects(load(after, next),
            { name: 'FilesExplorerError', message: 'The server returned an unexpected file listing.' });
    }
});

test('requires paged file entries to follow the request cursor in strictly increasing UTF-8 order', async () => {
    const load = (after, names) => listTenantFilesPage('', after, async () => jsonResponse({
        entries: names.map(name => ({ name, kind: 'file', size: 0 })),
        next_after: '',
    }));
    for (const [after, names] of [
        ['b', ['a']], ['b', ['b']], ['', ['b', 'b']], ['', ['b', 'a']],
        ['', ['\u{10000}', '\uE000']],
    ]) {
        await assert.rejects(load(after, names),
            { name: 'FilesExplorerError', message: 'The server returned an unexpected file listing.' });
    }
    const orderedNames = ['\uE000', '\u{10000}'];
    const terminal = await load('z', orderedNames);
    assert.deepEqual(terminal.entries.map(entry => entry.name), orderedNames);
    assert.equal(terminal.next_after, '');
    const legacyEntries = ['b', 'a'].map(name => ({ name, kind: 'file', size: 0 }));
    assert.deepEqual(await listTenantFiles('', async () => jsonResponse({ entries: legacyEntries })), legacyEntries);
});

test('validates the visible rows and continuation against the requested prefix and final row', async () => {
    const load = (names, next) => listTenantFilesPage('', 'a0', async () => jsonResponse({
        entries: names.map(name => ({ name, kind: 'file', size: 0 })),
        next_after: next,
    }), undefined, 'a');
    for (const [names, next] of [
        [['a1', 'a3'], 'a2'], [['a1'], 'b'], [[], 'b'], [['a1', 'b'], ''],
    ]) {
        await assert.rejects(load(names, next),
            { name: 'FilesExplorerError', message: 'The server returned an unexpected file listing.' });
    }
    // A concurrent removal can leave the server's cursor ahead of the final row or on an empty page.
    for (const [names, next] of [[['a1'], 'a1'], [['a1'], 'a2'], [[], 'a2']]) {
        const page = await load(names, next);
        assert.deepEqual(page.entries.map(entry => entry.name), names);
        assert.equal(page.next_after, next);
    }
});

test('rejects malformed UTF-8 bytes in paged listings and accepts a genuine replacement character', async () => {
    const entry = name => ({ name, kind: 'file', size: 0 });
    for (const body of [{ entries: [entry('@')], next_after: '' }, { entries: [], next_after: '@' }]) {
        const bytes = new TextEncoder().encode(JSON.stringify(body));
        bytes[bytes.indexOf('@'.charCodeAt(0))] = 0xff;
        const fetcher = async () => new Response(bytes, { headers: { 'Content-Type': 'application/json' } });
        await assert.rejects(listTenantFilesPage('', '', fetcher),
            { name: 'FilesExplorerError', message: 'The server returned an unexpected file listing.' });
        assert.deepEqual(await listTenantFiles('', fetcher), body.entries.map(() => entry('\uFFFD')));
    }
    const valid = { entries: [entry('\uFFFD')], next_after: '\uFFFD' };
    assert.deepEqual(await listTenantFilesPage('', '', async () => jsonResponse(valid)), valid);
});

test('page navigation follows a continuation across an empty page and clears stale position on failure', async () => {
    const { runInNewContext } = await import('node:vm');
    const app = await readFile(new URL('../../cmd/tongd/ui/app.js', import.meta.url), 'utf8');
    const source = app.slice(app.indexOf("const filesFilter ="), app.indexOf("async function downloadFile("));
    class Element {
        constructor() { this.dataset = {}; this.disabled = false; this.children = []; this.listeners = new Map(); this.attributes = new Map(); this.textContent = ''; }
        addEventListener(type, fn) { this.listeners.set(type, fn); }
        setAttribute(key, value) { this.attributes.set(key, value); }
        removeAttribute(key) { this.attributes.delete(key); }
        replaceChildren(...children) { this.children = children; }
        append(...children) { this.children.push(...children); }
        click() { if (!this.disabled) this.listeners.get('click')?.(); }
    }
    const ids = ['#files-filter','#files-prefix','#files-refresh','#files-previous','#files-next','#files-status','#files-list','#files-breadcrumbs'];
    const elements = new Map(ids.map(id => [id, new Element()]));
    const pages = new Map([
        ['', { entries: [{ name: 'a', kind: 'file', size: 1 }], next_after: 'a' }],
        ['a', { entries: [], next_after: 'b' }],
        ['b', { entries: [{ name: 'c', kind: 'file', size: 1 }], next_after: '' }],
    ]);
    const calls = []; let fail = false; let denied = false;
    class Denied extends Error { constructor(){super('denied'); this.status=403;} }
    const context = {document: {querySelector: id => elements.get(id), createElement: () => new Element(), addEventListener(){}}, window: {addEventListener(){}}, clearSitesState(){}, clearJobsState(){},
        FilesExplorerError: Denied, fetch: () => {}, clearFilePreview: () => {}, listTenantFilesPage: async (path, after, _fetch, _timeout, prefix) => {
            calls.push({path,after,prefix});
            if (denied) throw new Denied();
            if (fail) throw new Error('network failure');
            return pages.get(after);
        }, downloadFile: () => {}};
    runInNewContext(source + "\nfilesRefresh.addEventListener('click', () => void refreshFiles());", context);
    const flush = () => new Promise(resolve => setTimeout(resolve,0));
    const refresh=elements.get('#files-refresh'), next=elements.get('#files-next'), previous=elements.get('#files-previous'), status=elements.get('#files-status');
    const list = elements.get('#files-list');
    const displayedRows = () => list.children.map(row => row.children[0]?.textContent ?? row.textContent);

    refresh.click();
    await flush();
    assert.deepEqual(displayedRows(), ['a']);
    assert.equal(previous.disabled, true);
    assert.equal(next.disabled, false);
    assert.match(status.textContent, /Page 1: 1 item\./);

    next.click();
    await flush();
    assert.deepEqual(displayedRows(), ['No items on this page.']);
    assert.equal(previous.disabled, false);
    assert.equal(next.disabled, false);
    assert.match(status.textContent, /Page 2: 0 items\./);

    next.click();
    await flush();
    assert.equal(calls.at(-1).after, 'b');
    assert.deepEqual(displayedRows(), ['c']);
    assert.equal(previous.disabled, false);
    assert.equal(next.disabled, true);
    assert.match(status.textContent, /Page 3: 1 item\./);

    previous.click();
    await flush();
    assert.deepEqual(displayedRows(), ['No items on this page.']);
    assert.equal(previous.disabled, false);
    assert.equal(next.disabled, false);
    assert.match(status.textContent, /Page 2: 0 items\./);

    fail=true; previous.click(); await flush(); assert.equal(previous.disabled,true); assert.deepEqual(displayedRows(),[]); assert.match(status.textContent,/Files could not be loaded/);
    fail=false; refresh.click(); await flush(); assert.equal(previous.disabled,true); assert.match(status.textContent,/Page 1:/);
    assert.deepEqual(displayedRows(), ['a']);
    next.click(); await flush(); refresh.click(); await flush(); assert.equal(previous.disabled,true); assert.match(status.textContent,/Page 1:/);
    assert.deepEqual(calls.map(c => c.after), ['', 'a', 'b', 'a', '', '', 'a', '']);
    elements.get('#files-prefix').value='Ab'; elements.get('#files-filter').listeners.get('submit')({preventDefault(){}}); await flush();
    assert.equal(calls.at(-1).prefix,'Ab'); assert.equal(calls.at(-1).after,''); assert.match(status.textContent,/Page 1:/);
    assert.ok(elements.get('#files-list').children.length); denied=true; refresh.click(); await flush();
    assert.equal(elements.get('#files-list').children.length,0); assert.equal(next.disabled,true); assert.equal(previous.disabled,true);
});

test('text preview streams with hard size, UTF-8 and binary checks', async () => {
    const make = (chunks, length = null) => ({ok:true,status:200,headers:new Headers({...{'Content-Type':'application/octet-stream'}, ...(length===null ? {} : {'Content-Length':length})}), body: new ReadableStream({start(controller){ for(const chunk of chunks) controller.enqueue(chunk); controller.close(); }})});
    let url;
    const text = await previewTenantText('a/file', async u => {url=u; return make([new TextEncoder().encode('<script>safe text</script>')]);});
    assert.equal(url, '/api/v1/files/content?path=a%2Ffile'); assert.equal(text,'<script>safe text</script>');
    await assert.rejects(previewTenantText('a',async () => make([], '262145')), /too large/);
    await assert.rejects(previewTenantText('a',async () => make([new Uint8Array(262145)])), /too large/);
    await assert.rejects(previewTenantText('a',async () => make([new Uint8Array(262144),new Uint8Array(1)],'1')), /too large/);
    await assert.rejects(previewTenantText('a',async () => make([new Uint8Array([0xff])])), /UTF-8/);
    await assert.rejects(previewTenantText('a',async () => make([new Uint8Array([0])])), /UTF-8/);
    await assert.rejects(previewTenantText('a',async () => ({ok:false,status:403})), /cannot access/);
});

test('text preview checks the complete byte count for unencoded files', async () => {
    const preview = (body, length, encoding) => previewTenantText('note.txt', async () => new Response(body, {
        headers: {
            'Content-Type': 'application/octet-stream',
            ...(length === null ? {} : { 'Content-Length': length }),
            ...(encoding ? { 'Content-Encoding': encoding } : {}),
        },
    }));
    for (const encoding of [undefined, 'Identity', 'Identity, identity']) {
        for (const [body, length] of [['abc', '4'], ['abc', '2'], [null, '1']]) {
            await assert.rejects(preview(body, length, encoding), {
                name: 'FilesExplorerError', message: 'The file response could not be read.',
            });
        }
        assert.equal(await preview('é', '2', encoding), 'é');
        assert.equal(await preview(null, '0', encoding), '');
    }
    assert.equal(await preview(null, null), '');
    assert.equal(await preview('abc', null), 'abc');
    assert.equal(await preview('decoded text', '2', 'gzip'), 'decoded text');
});

test('preview renders inert text and ignores results after closing', async () => {
    const { runInNewContext } = await import('node:vm');
    const app = await readFile(new URL('../../cmd/tongd/ui/app.js', import.meta.url),'utf8');
    const setup = app.slice(app.indexOf('const filesPreview ='),app.indexOf('const filesFilter ='));
    const preview = app.slice(app.indexOf('async function showFilePreview('),app.indexOf('async function downloadFile('));
    const elements = new Map(['#files-preview','#files-preview-title','#files-preview-content','#files-preview-close'].map(id => [id,{hidden:true,textContent:'',addEventListener(){}}]));
    const document = {querySelector:id => elements.get(id), addEventListener(){}, hidden:false, hasFocus:()=>true};
    let resolve; const context={document,window:{addEventListener(){}},filesPath:['site'],filesStatus:{textContent:'',dataset:{}},previewTenantText:()=>new Promise(r=>{resolve=r;})};
    const api=runInNewContext(setup+preview+'\n({showFilePreview,clearFilePreview})',context);
    const first=api.showFilePreview('file', 'site'); resolve('<script>inert</script>'); await first;
    assert.equal(elements.get('#files-preview-content').textContent,'<script>inert</script>'); assert.equal(elements.get('#files-preview').hidden,false);
    const second=api.showFilePreview('file', 'site'); api.clearFilePreview(); resolve('stale secret'); await second;
    assert.equal(elements.get('#files-preview-content').textContent,''); assert.equal(elements.get('#files-preview').hidden,true);
});

test('stale file rows cannot act during folder navigation', async () => {
    const { runInNewContext } = await import('node:vm');
    const app = await readFile(new URL('../../cmd/tongd/ui/app.js', import.meta.url),'utf8');
    const source = app.slice(app.indexOf('const filesFilter ='),app.indexOf('async function showFilePreview('));
    class Element {
        constructor(){this.dataset={};this.disabled=false;this.children=[];this.listeners=new Map();this.attributes=new Map();}
        addEventListener(k,v){this.listeners.set(k,v)} setAttribute(k,v){this.attributes.set(k,v)} removeAttribute(k){this.attributes.delete(k)}
        replaceChildren(...c){this.children=c} append(...c){this.children.push(...c)} click(){if(!this.disabled)this.listeners.get('click')?.()}
    }
    const elements=new Map(['#files-refresh','#files-previous','#files-next','#files-status','#files-list','#files-breadcrumbs'].map(k=>[k,new Element()]));
    let resolveFolder; let previews=0,downloads=0; const calls=[];
    const context={document:{querySelector:k=>elements.get(k),createElement:()=>new Element(),addEventListener(){}},window:{addEventListener(){}},clearFilePreview(){}, FilesExplorerError: class extends Error {}, fetch: () => {},
        listTenantFilesPage:(path,after)=>{calls.push(path); if(path==='folder') return new Promise(r=>{resolveFolder=r}); return Promise.resolve({entries:[{name:'folder',kind:'directory',size:0},{name:'shared.txt',kind:'file',size:1}],next_after:''});},
        showFilePreview:()=>{previews++},downloadFile:()=>{downloads++}};
    runInNewContext(source+"\nfilesRefresh.addEventListener('click', () => void refreshFiles());",context);
    const tick=()=>new Promise(r=>setTimeout(r,0)); elements.get('#files-refresh').click(); await tick();
    const rows=elements.get('#files-list').children; const open=rows[0].children[2],download=rows[1].children[2],preview=rows[1].children[3];
    open.click(); assert.equal(elements.get('#files-list').children.length,0);
    download.click(); preview.click(); open.click(); assert.equal(downloads,0); assert.equal(previews,0); assert.deepEqual(calls,['','folder']);
    resolveFolder({entries:[],next_after:''}); await tick();
});

test('in-flight download does not act after navigation', async () => {
    const {runInNewContext}=await import('node:vm');
    const app=await readFile(new URL('../../cmd/tongd/ui/app.js',import.meta.url),'utf8');
    const code=app.slice(app.indexOf('async function downloadFile('),app.indexOf("filesRefresh?.addEventListener('click'"));
    let resolve; let created=0, clicked=0; const requested=[];
    const context={downloadTenantFile:path=>{requested.push(path);return new Promise(r=>{resolve=r})},
        URL:{createObjectURL:()=>{created++;return 'blob:test'}},window:{setTimeout(){}},
        document:{body:{append(){}},createElement:()=>({click(){clicked++},remove(){}})},clearFilePreview(){}};
    const api=runInNewContext("let filesRequestID=1; let filesPath=['old']; const filesStatus={dataset:{}};\n"+code+"\n({downloadFile,navigate:()=>{filesRequestID++;filesPath=['new'];}})",context);
    const promise=api.downloadFile('same.txt',{disabled:false},'old'); api.navigate(); resolve({name:'same.txt',blob:{}}); await promise;
    assert.deepEqual(requested,['old/same.txt']); assert.equal(created,0); assert.equal(clicked,0);
});

test('prefix filtering is encoded and limited before request', async () => {
    let url; await listTenantFilesPage('dir','',async u => {url=u; return jsonResponse({entries:[],next_after:''})},undefined,'Ab é');
    assert.equal(url,'/api/v1/files?path=dir&page=1&after=&prefix=Ab%20%C3%A9');
    await assert.rejects(listTenantFilesPage('','',async () => {throw Error('should not fetch')},undefined,'bad/name'), /prefix is invalid/);
    await assert.rejects(listTenantFilesPage('','',async () => {throw Error('should not fetch')},undefined,'é'.repeat(65)), /prefix is invalid/);
});
