import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { runInNewContext } from 'node:vm';

const ui = new URL('../../cmd/tongd/ui/', import.meta.url);

test('module search exposes the result count as a polite, atomic status', async () => {
    const html = await readFile(new URL('index.html', ui), 'utf8');
    const count = html.match(/<p\b[^>]*\bid="count"[^>]*>/)?.[0] ?? '';
    assert.match(count, /\brole="status"/);
    assert.match(count, /\baria-live="polite"/);
    assert.match(count, /\baria-atomic="true"/);

    const grid = html.match(/<div\b[^>]*\bid="tiles"[^>]*>/)?.[0];
    assert.ok(grid);
    assert.doesNotMatch(grid, /\baria-live=|\brole="(?:alert|log|status)"/);
});

test('read-only Home destinations are separate links to focusable feature headings', async () => {
    const html = await readFile(new URL('index.html', ui), 'utf8');
    assert.match(html, /<nav\b[^>]*class="available-modules"[^>]*aria-labelledby="available-modules-title"/);
    assert.match(html, /<ul\b[^>]*id="available-links"/);
    assert.match(html, /<p\b[^>]*id="available-count"[^>]*role="status"[^>]*aria-live="polite"[^>]*aria-atomic="true"/);
    for (const id of ['jobs-title', 'files-explorer-title', 'sites-title']) {
        assert.match(html, new RegExp(`<a href="#${id}">`));
        assert.match(html, new RegExp(`<h2\\b[^>]*id="${id}"[^>]*tabindex="-1"`));
    }
});

test('module search updates the count for a match, no matches, and a cleared query', async () => {
    const app = await readFile(new URL('app.js', ui), 'utf8');
    const home = app.slice(app.indexOf('const tiles = ['), app.indexOf("theme?.addEventListener('click'"));
    const search = new EventTarget();
    const count = { textContent: '' };
    const grid = {
        children: [],
        replaceChildren() { this.children = []; },
        appendChild(card) { this.children.push(card); },
    };
    const availableCount = { textContent: '' };
    const availableLinks = {
        children: [],
        replaceChildren() { this.children = []; },
        appendChild(item) { this.children.push(item); },
    };
    const elements = new Map([['#search', search], ['#count', count], ['#tiles', grid], ['#available-count', availableCount], ['#available-links', availableLinks]]);
    runInNewContext(home, { document: {
        querySelector: selector => elements.get(selector),
        createElement: () => ({ children: [], setAttribute() {}, append(...items) { this.children.push(...items); }, appendChild(item) { this.children.push(item); } }),
    } });

    const total = grid.children.length;
    assert.ok(total > 1);
    for (const [query, size, message, available, availableMessage] of [
        ['PHP version', 1, '1 module planned', [], '0 read-only views available'],
        ['File Explorer', 1, '1 module planned', ['File Explorer · Read-only'], '1 read-only view available'],
        ['Websites', 1, '1 module planned', ['Sites · Read-only'], '1 read-only view available'],
        ['Jobs', 0, '0 modules planned', ['Jobs · Read-only'], '1 read-only view available'],
        ['no-such-module', 0, '0 modules planned', [], '0 read-only views available'],
        ['', total, `${total} modules planned`, ['File Explorer · Read-only', 'Sites · Read-only', 'Jobs · Read-only'], '3 read-only views available'],
    ]) {
        search.value = query;
        search.dispatchEvent(new Event('input'));
        assert.equal(grid.children.length, size);
        assert.equal(count.textContent, message);
        assert.equal(availableLinks.children.map(item => item.children[0].textContent).join('|'), available.join('|'));
        assert.equal(availableCount.textContent, availableMessage);
    }
});
