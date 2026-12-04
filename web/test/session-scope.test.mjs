import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { runInNewContext } from 'node:vm';

const source = (await readFile(new URL('../../cmd/tongd/ui/app.js', import.meta.url), 'utf8'))
    .replace(/^import .*$/gm, '').replace(/^export \{\};?$/gm, '');

class Element {
    constructor() { this.dataset = {}; this.children = []; this.value = ''; this.listeners = new Map(); }
    addEventListener(name, callback) { this.listeners.set(name, callback); }
    replaceChildren(...children) { this.children = children; }
    append(...children) { this.children.push(...children); }
    setAttribute() {} removeAttribute() {} focus() {}
}

function harness(loaders = {}) {
    const elements = new Map(['sites-filter', 'sites-prefix', 'sites-load', 'sites-status', 'sites-list',
        'acme-preflight-id', 'jobs-refresh', 'jobs-status', 'jobs-list', 'jobs-notifications',
        'jobs-pagination', 'jobs-previous', 'jobs-next', 'jobs-page'].map(id => [`#${id}`, new Element()]));
    const context = {
        document: { querySelector: id => elements.get(id), createElement: () => new Element(),
            addEventListener() {}, hidden: false, hasFocus: () => true },
        window: { addEventListener() {} }, AbortController, Error, fetch() {},
        mountACMEPreflight: () => () => {}, ...loaders,
    };
    const api = runInNewContext(source + '\n({showSites, showJobsPage})', context);
    return { api, elements };
}

test('Sites refresh clears the prior ACME input before its successful completion', async () => {
    let finish;
    const { api, elements } = harness({ loadSitesPage: () => new Promise(resolve => { finish = resolve; }) });
    elements.get('#acme-preflight-id').value = 'prior-tenant-site';
    const pending = api.showSites(['']);
    assert.equal(elements.get('#acme-preflight-id').value, '');
    finish({ sites: [], next_after: '' });
    await pending;
    assert.equal(elements.get('#acme-preflight-id').value, '');
    assert.equal(elements.get('#sites-status').dataset.state, 'empty');
});

test('transient Sites failure retains the submitted prefix for retry', async () => {
    const prefixes = [];
    let failing = true;
    const { api, elements } = harness({ loadSitesPage: async (_after, _fetch, _signal, prefix) => {
        prefixes.push(prefix);
        if (failing) throw new Error('Sites could not be loaded. Try again.');
        return { sites: [], next_after: '' };
    } });
    elements.get('#sites-prefix').value = 'site-00';
    elements.get('#sites-filter').listeners.get('submit')({ preventDefault() {} });
    await new Promise(resolve => setTimeout(resolve, 0));
    assert.equal(elements.get('#sites-status').dataset.state, 'unavailable');
    assert.equal(elements.get('#sites-prefix').value, 'site-00');
    failing = false;
    await api.showSites(['']);
    assert.deepEqual(prefixes, ['site-00', 'site-00']);
    assert.match(elements.get('#sites-status').textContent, /No sites match/);
});

for (const scope of ['tenant', 'requester', 'empty', 'ambiguous']) {
    test(`Jobs page two restarts without prior cursor history for ${scope} scope`, async () => {
        const old = { id: '1'.repeat(32), tenant_id: 'tenant-a', requested_by: 'alice', state: 'queued', created_at: '2026-11-18T00:00:00Z' };
        const current = { ...old, id: '2'.repeat(32),
            tenant_id: scope === 'tenant' ? 'tenant-b' : old.tenant_id,
            requested_by: scope === 'requester' ? 'bob' : old.requested_by };
        if (scope === 'ambiguous') delete current.requested_by;
        const calls = [];
        const { api, elements } = harness({ loadMyJobsPage: async after => {
            calls.push(after);
            return calls.length === 1 ? { jobs: [old], next_after: old.id }
                : { jobs: scope === 'empty' ? [] : [current], next_after: '' };
        } });
        await api.showJobsPage(['']);
        await api.showJobsPage(['', old.id]);
        assert.deepEqual(calls, ['', old.id, '']);
        assert.equal(elements.get('#jobs-page').textContent, 'Page 1');
        assert.equal(elements.get('#jobs-previous').disabled, true);
        assert.equal(elements.get('#jobs-next').disabled, true);
        assert.equal(elements.get('#jobs-status').dataset.state, scope === 'empty' ? 'empty' : 'available');
    });
}
