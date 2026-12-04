import { loadPanelStatus } from './panel-status.mjs';
import { loadNginxPreview } from './site-preview.mjs';
import { loadSitesPage } from './sites-list.mjs';
import { loadSiteDetails } from './site-details.mjs';
import { loadSiteDatabasePage } from './site-databases.mjs';
import { mountACMEPreflight } from './acme-preflight.mjs';
import { downloadTenantFile, listTenantFilesPage, previewTenantText, FilesExplorerError } from './files-explorer.mjs';
import { loadMyJobsPage, loadMyJob, MyJobsError } from './my-jobs.mjs';
const clearACMEPreflight = mountACMEPreflight(document, (message) => clearUnavailableSites(message));
const tiles = [
    { title: 'Websites', icon: '🌐', subtitle: 'Sites & PHP', stage: 'P2', searchTerms: ['PHP version'] },
    { title: 'Domains', icon: '🪐', subtitle: 'Aliases & redirects', stage: 'P2' },
    { title: 'Applications', icon: '🧩', subtitle: 'Node.js, Python & more', stage: 'P3', searchTerms: ['new WordPress', 'Node app'] },
    { title: 'File Explorer', icon: '📁', subtitle: 'Files, uploads & editor', stage: 'P2' },
    { title: 'Databases', icon: '🗃️', subtitle: 'MySQL & PostgreSQL', stage: 'P2/P4' },
    { title: 'Email', icon: '✉️', subtitle: 'Mailboxes & delivery', stage: 'P4', searchTerms: ['make email'] },
    { title: 'SSL & HTTPS', icon: '🔒', subtitle: 'Certificates & renewals', stage: 'P2', searchTerms: ['SSL redirect'] },
    { title: 'DNS', icon: '📡', subtitle: 'Records & nameservers', stage: 'P4' },
    { title: 'Backups', icon: '💾', subtitle: 'Back up & restore', stage: 'P2' },
    { title: 'Server Health', icon: '📊', subtitle: 'System monitoring', stage: 'P1+' },
    { title: 'User Accounts', icon: '👥', subtitle: 'Roles & packages', stage: 'P1/P4' },
    { title: 'Marketplace', icon: '🎁', subtitle: 'One-click app recipes', stage: 'P3+' },
];
const list = document.querySelector('#tiles');
const availableList = document.querySelector('#available-links');
const availableCount = document.querySelector('#available-count');
const search = document.querySelector('#search');
const status = document.querySelector('#status');
const statusVersion = document.querySelector('#status-version');
const statusChecked = document.querySelector('#status-checked');
const refreshStatusButton = document.querySelector('#refresh-status');
const theme = document.querySelector('#theme');
const intro = document.querySelector('#intro');
const introTitle = document.querySelector('#dialog-title');
const closeTourButton = document.querySelector('#close-tour');
const sitePreviewForm = document.querySelector('#site-preview-form');
const sitePreviewID = document.querySelector('#site-preview-id');
const sitePreviewStatus = document.querySelector('#site-preview-status');
const sitePreviewOutput = document.querySelector('#site-preview-output');
const sitePreviewSubmit = document.querySelector('#site-preview-submit');
let sitePreviewRequest = 0;
const availableViews = [
    { title: 'File Explorer', target: 'files-explorer-title', searchTerms: ['files', 'download'] },
    { title: 'Sites', target: 'sites-title', searchTerms: ['websites', 'domains'] },
    { title: 'Jobs', target: 'jobs-title', searchTerms: ['queue', 'tasks', 'status'] },
];
const normalizeSearchText = (text) => text.trim().toLowerCase().replace(/\s+/g, ' ');
const filterText = (text) => {
    if (!list)
        return;
    list.replaceChildren();
    const needle = normalizeSearchText(text);
    const shownAvailable = availableViews.filter(view => normalizeSearchText(`${view.title} ${view.searchTerms.join(' ')}`).includes(needle));
    if (availableList) {
        availableList.replaceChildren();
        for (const view of shownAvailable) {
            const item = document.createElement('li');
            const link = document.createElement('a');
            link.href = `#${view.target}`;
            link.textContent = `${view.title} · Read-only`;
            item.appendChild(link);
            availableList.appendChild(item);
        }
    }
    if (availableCount)
        availableCount.textContent = `${shownAvailable.length} read-only view${shownAvailable.length === 1 ? '' : 's'} available`;
    const shown = tiles.filter(t => normalizeSearchText(`${t.title} ${t.subtitle} ${(t.searchTerms ?? []).join(' ')}`).includes(needle));
    for (const t of shown) {
        const card = document.createElement('article');
        card.className = 'tile';
        const ico = document.createElement('span');
        ico.className = 'tile-icon';
        ico.textContent = t.icon;
        ico.setAttribute('aria-hidden', 'true');
        const head = document.createElement('h3');
        head.textContent = t.title;
        const detail = document.createElement('p');
        detail.textContent = t.subtitle;
        const tag = document.createElement('span');
        tag.className = 'planned';
        tag.textContent = `Planned · ${t.stage}`;
        card.append(ico, head, detail, tag);
        list.appendChild(card);
    }
    const counter = document.querySelector('#count');
    if (counter)
        counter.textContent = `${shown.length} module${shown.length === 1 ? '' : 's'} planned`;
};
search?.addEventListener('input', () => filterText(search.value));
filterText('');
theme?.addEventListener('click', () => {
    const dark = document.documentElement.dataset.theme !== 'dark';
    document.documentElement.dataset.theme = dark ? 'dark' : 'light';
    theme.setAttribute('aria-label', dark ? 'Switch to light mode' : 'Switch to dark mode');
});
document.querySelector('#tour')?.addEventListener('click', () => {
    if (!intro)
        return;
    intro.showModal();
    if (!introTitle || !closeTourButton)
        return;
    const outline = getComputedStyle(closeTourButton);
    const outlineExtent = Math.max(0, parseFloat(outline.outlineWidth) + parseFloat(outline.outlineOffset));
    const contentBottom = intro.getBoundingClientRect().top + intro.clientTop + intro.clientHeight;
    // Native autofocus may scroll after this handler. Measure the button at the dialog's scroll origin.
    const buttonBottomAtStart = closeTourButton.getBoundingClientRect().bottom + intro.scrollTop;
    if (buttonBottomAtStart + outlineExtent > contentBottom) {
        intro.scrollTop = 0;
        introTitle.focus({ preventScroll: true });
    }
});
introTitle?.addEventListener('keydown', event => {
    // Forward Tab reaches the final action. Reveal its outline, including when the button was partly visible.
    if (intro && event.key === 'Tab' && !event.shiftKey)
        intro.scrollTop = intro.scrollHeight;
});
closeTourButton?.addEventListener('click', () => intro?.close());
async function refreshStatus(manual = false) {
    if (!status || !refreshStatusButton)
        return;
    status.textContent = 'Checking panel process availability…';
    status.dataset.state = 'unknown';
    if (manual && document.activeElement === refreshStatusButton && refreshStatusButton.matches(':focus-visible'))
        status.focus();
    refreshStatusButton.disabled = true;
    refreshStatusButton.setAttribute('aria-busy', 'true');
    try {
        const result = await loadPanelStatus();
        status.textContent = result.message;
        status.dataset.state = result.state;
        if (statusVersion)
            statusVersion.textContent = result.version ?? '';
        if (statusChecked)
            statusChecked.textContent = new Intl.DateTimeFormat(undefined, { hour: 'numeric', minute: '2-digit' }).format(result.checkedAt);
    }
    catch {
        status.textContent = 'Panel status could not be checked. Retry to check again.';
        status.dataset.state = 'unknown';
        if (statusVersion)
            statusVersion.textContent = '';
        if (statusChecked)
            statusChecked.textContent = '—';
    }
    finally {
        refreshStatusButton.disabled = false;
        refreshStatusButton.removeAttribute('aria-busy');
    }
}
refreshStatusButton?.addEventListener('click', () => void refreshStatus(true));
void refreshStatus();
const siteDetails = document.querySelector('#site-details');
const siteDetailsTitle = document.querySelector('#site-details-title');
const siteDetailsStatus = document.querySelector('#site-details-status');
const siteDetailsFields = document.querySelector('#site-details-fields');
const siteDetailsDomains = document.querySelector('#site-details-domains');
const siteDetailsClose = document.querySelector('#site-details-close');
const siteDatabasesLoad = document.querySelector('#site-databases-load');
const siteDatabasesStatus = document.querySelector('#site-databases-status');
const siteDatabasesList = document.querySelector('#site-databases-list');
const siteDatabasePager = document.querySelector('#site-databases-pagination');
const siteDatabasePrevious = document.querySelector('#site-databases-previous');
const siteDatabaseNext = document.querySelector('#site-databases-next');
const siteDatabasePageLabel = document.querySelector('#site-databases-page');
let siteDatabaseCursors = [''], siteDatabaseNextAfter = '';
const maxSiteDatabasePages = 100;
let selectedSiteID = '';
let siteDatabaseRequest = 0;
let siteDatabaseController;
function clearSiteDatabases() {
    ++siteDatabaseRequest;
    siteDatabaseController?.abort();
    siteDatabaseController = undefined;
    selectedSiteID = '';
    siteDatabasesList?.replaceChildren();
    siteDatabaseCursors = [''];
    siteDatabaseNextAfter = '';
    if (siteDatabasePager)
        siteDatabasePager.hidden = true;
    if (siteDatabasePrevious)
        siteDatabasePrevious.disabled = true;
    if (siteDatabaseNext)
        siteDatabaseNext.disabled = true;
    if (siteDatabasePageLabel)
        siteDatabasePageLabel.textContent = '';
    if (siteDatabasesLoad)
        siteDatabasesLoad.disabled = true;
    if (siteDatabasesStatus)
        siteDatabasesStatus.textContent = 'Database metadata not loaded.';
}
let siteDetailsRequest = 0;
let siteDetailsController;
let siteDetailsOpener = null;
function clearSiteDetails() {
    const opener = siteDetailsOpener;
    siteDetailsOpener = null;
    opener?.setAttribute('aria-expanded', 'false');
    clearSiteDatabases();
    ++siteDetailsRequest;
    siteDetailsController?.abort();
    siteDetailsController = undefined;
    if (siteDetails)
        siteDetails.hidden = true;
    siteDetailsFields?.replaceChildren();
    siteDetailsDomains?.replaceChildren();
    if (siteDetailsStatus)
        siteDetailsStatus.textContent = '';
    if (siteDetailsTitle)
        siteDetailsTitle.textContent = 'Site details';
}
function closeSiteDetails() {
    const opener = siteDetailsOpener;
    clearSiteDetails();
    if (opener?.isConnected && !opener.disabled)
        opener.focus();
}
siteDetailsClose?.addEventListener('click', closeSiteDetails);
siteDetails?.addEventListener('keydown', event => {
    if (event.key !== 'Escape' || siteDetails.hidden || !siteDetails.contains(document.activeElement))
        return;
    event.preventDefault();
    closeSiteDetails();
});
async function showSiteDetails(id, opener, focusOnOpen) {
    clearSiteDetails();
    siteDetailsOpener = opener;
    opener.setAttribute('aria-expanded', 'true');
    const request = siteDetailsRequest;
    const controller = new AbortController();
    siteDetailsController = controller;
    if (siteDetails)
        siteDetails.hidden = false;
    if (siteDetailsStatus)
        siteDetailsStatus.textContent = 'Loading site details…';
    const initialFocus = document.activeElement;
    if (focusOnOpen)
        siteDetailsTitle?.focus();
    try {
        const record = await loadSiteDetails(id, undefined, controller.signal);
        if (request !== siteDetailsRequest || controller.signal.aborted || document.hidden || !document.hasFocus())
            return;
        if (siteDetailsTitle)
            siteDetailsTitle.textContent = `Site details: ${record.siteID}`;
        if (siteDetailsFields) {
            const term = document.createElement('dt');
            term.textContent = 'Document root (tenant-relative)';
            const value = document.createElement('dd');
            value.textContent = record.documentRoot;
            siteDetailsFields.replaceChildren(term, value);
        }
        if (siteDetailsDomains)
            for (const domain of record.domains) {
                const item = document.createElement('li');
                item.textContent = `${domain.name} · ${domain.kind} · ${domain.state}`;
                siteDetailsDomains.append(item);
            }
        selectedSiteID = record.siteID;
        if (siteDatabasesLoad)
            siteDatabasesLoad.disabled = false;
        if (siteDetailsStatus)
            siteDetailsStatus.textContent = 'Catalog metadata only; verification status does not confirm current DNS control or provisioned hosting.';
        if (!focusOnOpen && document.activeElement === initialFocus)
            siteDetailsTitle?.focus();
    }
    catch (error) {
        if (request !== siteDetailsRequest || controller.signal.aborted)
            return;
        const message = error instanceof Error ? error.message : 'Site details could not be loaded.';
        if (message === 'This site is not available in your workspace.' ||
            message === 'A secure browser session is required to view sites.' || message === 'Your account cannot view sites.') {
            clearUnavailableSites(message);
            return;
        }
        if (siteDetailsStatus)
            siteDetailsStatus.textContent = message;
    }
}
async function showSiteDatabasePage(cursors) {
    if (!selectedSiteID || !siteDatabasesStatus || !siteDatabasesList || !siteDatabasesLoad)
        return;
    const id = selectedSiteID;
    const request = ++siteDatabaseRequest;
    siteDatabaseController?.abort();
    const controller = new AbortController();
    siteDatabaseController = controller;
    siteDatabasesStatus.textContent = 'Loading database metadata…';
    if (document.activeElement === siteDatabasesLoad || siteDatabasePager?.contains(document.activeElement)) {
        siteDatabasesStatus.focus();
    }
    siteDatabasesLoad.disabled = true;
    siteDatabasesList.replaceChildren();
    if (siteDatabasePager)
        siteDatabasePager.hidden = true;
    try {
        const page = await loadSiteDatabasePage(id, cursors[cursors.length - 1], undefined, controller.signal);
        const databases = page.databases;
        if (request !== siteDatabaseRequest || controller.signal.aborted || selectedSiteID !== id || document.hidden || !document.hasFocus())
            return;
        siteDatabaseCursors = cursors;
        siteDatabaseNextAfter = page.next_after;
        if (siteDatabasePager && siteDatabasePrevious && siteDatabaseNext && siteDatabasePageLabel) {
            siteDatabasePrevious.disabled = cursors.length <= 1;
            siteDatabaseNext.disabled = !page.next_after || cursors.length >= maxSiteDatabasePages;
            siteDatabasePageLabel.textContent = `Page ${cursors.length}`;
            siteDatabasePager.hidden = cursors.length <= 1 && !page.next_after;
        }
        for (const database of databases) {
            const row = document.createElement('li');
            row.textContent = `${database.id} · database ${database.name} · user ${database.username}`;
            siteDatabasesList.append(row);
        }
        siteDatabasesStatus.textContent = databases.length ? `Page ${cursors.length}: ${databases.length} catalog entries; provisioning is not confirmed.${page.next_after && cursors.length >= maxSiteDatabasePages ? ' Page limit reached; reload to restart.' : ''}` : 'No database metadata on this page.';
    }
    catch (error) {
        if (request !== siteDatabaseRequest || controller.signal.aborted)
            return;
        const message = error instanceof Error ? error.message : 'Database metadata could not be loaded.';
        if (message === 'This site is not available in your workspace.' ||
            message === 'A secure browser session is required to view sites.' || message === 'Your account cannot view sites.') {
            clearUnavailableSites(message);
            return;
        }
        siteDatabasesStatus.textContent = message;
    }
    finally {
        if (request === siteDatabaseRequest && selectedSiteID === id)
            siteDatabasesLoad.disabled = false;
    }
}
siteDatabasesLoad?.addEventListener('click', () => void showSiteDatabasePage(['']));
siteDatabasePrevious?.addEventListener('click', () => { if (siteDatabaseCursors.length > 1)
    void showSiteDatabasePage(siteDatabaseCursors.slice(0, -1)); });
siteDatabaseNext?.addEventListener('click', () => { if (siteDatabaseNextAfter && siteDatabaseCursors.length < maxSiteDatabasePages)
    void showSiteDatabasePage([...siteDatabaseCursors, siteDatabaseNextAfter]); });
const sitesFilter = document.querySelector('#sites-filter');
const sitesPrefixInput = document.querySelector('#sites-prefix');
let sitesPrefix = '';
const sitesLoad = document.querySelector('#sites-load');
const sitesStatus = document.querySelector('#sites-status');
const sitesList = document.querySelector('#sites-list');
const sitesPager = document.querySelector('#sites-pagination');
const sitesPrevious = document.querySelector('#sites-previous');
const sitesNext = document.querySelector('#sites-next');
const sitesPageLabel = document.querySelector('#sites-page');
let sitesCursors = [''], sitesNextAfter = '', sitesRequest = 0;
let sitesController;
function focusAfterRemoval(previous, fallback) {
    if (previous && (!previous.isConnected || previous.closest('[hidden]')))
        fallback?.focus();
}
function clearUnavailableSites(message) {
    const focused = document.activeElement;
    invalidateSessionSensitiveState();
    if (sitesStatus) {
        sitesStatus.dataset.state = 'unavailable';
        sitesStatus.textContent = message;
    }
    focusAfterRemoval(focused, sitesStatus);
}
function clearSitesState(resetPrefix = true) {
    if (resetPrefix) {
        sitesPrefix = '';
        if (sitesPrefixInput)
            sitesPrefixInput.value = '';
    }
    const acmeID = document.querySelector('#acme-preflight-id');
    if (acmeID)
        acmeID.value = '';
    clearACMEPreflight?.();
    ++sitesRequest;
    sitesController?.abort();
    sitesController = undefined;
    sitesCursors = [''];
    sitesNextAfter = '';
    sitesList?.replaceChildren();
    sitesList?.removeAttribute('aria-busy');
    if (sitesPager)
        sitesPager.hidden = true;
    if (sitesPrevious)
        sitesPrevious.disabled = true;
    if (sitesNext)
        sitesNext.disabled = true;
    if (sitesPageLabel)
        sitesPageLabel.textContent = '';
    clearSiteDetails();
    clearSitePreview();
    if (sitePreviewID)
        sitePreviewID.value = '';
    if (sitesStatus) {
        sitesStatus.dataset.state = 'unavailable';
        sitesStatus.textContent = 'Sites cleared. Load sites to check your current access.';
    }
}
async function showSites(cursors, moveFocus = false) {
    if (!sitesStatus || !sitesList || !sitesLoad)
        return;
    clearACMEPreflight?.();
    const acmeID = document.querySelector('#acme-preflight-id');
    if (acmeID)
        acmeID.value = '';
    clearSiteDetails();
    clearSitePreview();
    if (sitePreviewID)
        sitePreviewID.value = '';
    const requestedPrefix = sitesPrefix;
    const request = ++sitesRequest;
    sitesController?.abort();
    sitesController = new AbortController();
    const controller = sitesController;
    sitesList.replaceChildren();
    sitesList.setAttribute('aria-busy', 'true');
    if (sitesPager)
        sitesPager.hidden = true;
    sitesStatus.textContent = 'Loading sites…';
    sitesStatus.dataset.state = 'loading';
    if (moveFocus)
        sitesStatus.focus();
    let deniedStatus = 0;
    try {
        const page = await loadSitesPage(cursors[cursors.length - 1], async (input, options) => {
            const response = await fetch(input, options);
            if ([401, 403, 404].includes(response.status))
                deniedStatus = response.status;
            return response;
        }, controller.signal, requestedPrefix);
        if (request !== sitesRequest || controller.signal.aborted)
            return;
        sitesCursors = cursors;
        sitesNextAfter = page.next_after;
        for (const site of page.sites) {
            const row = document.createElement('li');
            row.className = 'job-entry';
            const label = document.createElement('span');
            label.textContent = `${site.site_id} · ${site.primary_domain} · ${site.ownership_state}`;
            const button = document.createElement('button');
            button.type = 'button';
            button.textContent = 'Use for preview';
            button.setAttribute('aria-label', `Use ${site.site_id} for preview`);
            button.addEventListener('click', () => {
                if (request !== sitesRequest || controller.signal.aborted)
                    return;
                clearSitePreview();
                if (sitePreviewID) {
                    sitePreviewID.value = site.site_id;
                    sitePreviewID.focus();
                }
            });
            const details = document.createElement('button');
            details.type = 'button';
            details.textContent = 'View details';
            details.setAttribute('aria-label', `View details for ${site.site_id}`);
            details.setAttribute('aria-controls', 'site-details');
            details.setAttribute('aria-expanded', 'false');
            details.addEventListener('click', event => {
                if (request !== sitesRequest || controller.signal.aborted)
                    return;
                const keyboardActivation = event.detail === 0 && document.activeElement === details;
                void showSiteDetails(site.site_id, details, keyboardActivation);
            });
            row.append(label, details, button);
            sitesList.append(row);
        }
        sitesStatus.dataset.state = page.sites.length ? 'available' : 'empty';
        sitesStatus.textContent = page.sites.length ? `Page ${cursors.length}: ${page.sites.length} catalog sites. Domain status does not confirm hosting is provisioned.` : (requestedPrefix ? 'No sites match this site ID prefix.' : 'No sites found in this workspace.');
        if (sitesPager && sitesPrevious && sitesNext && sitesPageLabel) {
            sitesPrevious.disabled = cursors.length === 1;
            sitesNext.disabled = !page.next_after;
            sitesPageLabel.textContent = `Page ${cursors.length}`;
            sitesPager.hidden = cursors.length === 1 && !page.next_after;
        }
    }
    catch (error) {
        if (request !== sitesRequest || controller.signal.aborted)
            return;
        const message = deniedStatus === 404 ? 'This site is not available in your workspace.' : error instanceof Error ? error.message : 'Sites could not be loaded. Try again.';
        if (deniedStatus)
            clearUnavailableSites(message);
        else {
            clearSitesState(false);
            sitesStatus.dataset.state = 'unavailable';
            sitesStatus.textContent = message;
        }
    }
    finally {
        if (request === sitesRequest)
            sitesList.removeAttribute('aria-busy');
    }
}
sitesFilter?.addEventListener('submit', event => {
    event.preventDefault();
    sitesPrefix = sitesPrefixInput?.value ?? '';
    clearSitePreview();
    void showSites(['']);
});
sitesLoad?.addEventListener('click', () => void showSites(['']));
sitesPrevious?.addEventListener('click', () => { if (sitesCursors.length > 1)
    void showSites(sitesCursors.slice(0, -1), true); });
sitesNext?.addEventListener('click', () => { if (sitesNextAfter)
    void showSites([...sitesCursors, sitesNextAfter], true); });
function clearSitePreview() {
    ++sitePreviewRequest;
    if (sitePreviewOutput) {
        sitePreviewOutput.hidden = true;
        sitePreviewOutput.textContent = '';
    }
    if (sitePreviewStatus?.dataset.state) {
        sitePreviewStatus.dataset.state = '';
        sitePreviewStatus.textContent = 'No preview loaded.';
    }
    if (sitePreviewSubmit) {
        sitePreviewSubmit.disabled = false;
        sitePreviewSubmit.removeAttribute('aria-busy');
    }
}
sitePreviewID?.addEventListener('input', clearSitePreview);
sitePreviewForm?.addEventListener('submit', async (event) => {
    event.preventDefault();
    if (!sitePreviewID || !sitePreviewStatus || !sitePreviewOutput || !sitePreviewSubmit)
        return;
    const request = ++sitePreviewRequest;
    sitePreviewStatus.dataset.state = 'loading';
    sitePreviewStatus.textContent = 'Loading read-only preview…';
    if (document.activeElement === sitePreviewSubmit)
        sitePreviewStatus.focus();
    sitePreviewSubmit.disabled = true;
    sitePreviewSubmit.setAttribute('aria-busy', 'true');
    sitePreviewOutput.hidden = true;
    sitePreviewOutput.textContent = '';
    let deniedStatus = 0;
    try {
        const config = await loadNginxPreview(sitePreviewID.value, async (input, options) => {
            const response = await fetch(input, options);
            if ([401, 403, 404].includes(response.status))
                deniedStatus = response.status;
            return response;
        });
        if (request !== sitePreviewRequest)
            return;
        sitePreviewOutput.textContent = config;
        sitePreviewOutput.hidden = false;
        sitePreviewStatus.dataset.state = 'available';
        sitePreviewStatus.textContent = 'Preview loaded. Configuration has not been applied.';
    }
    catch (error) {
        if (request !== sitePreviewRequest)
            return;
        const message = deniedStatus === 404 ? 'This site is not available in your workspace.' : error instanceof Error ? error.message : 'Preview unavailable. Try again.';
        if (deniedStatus)
            invalidateSessionSensitiveState();
        sitePreviewStatus.dataset.state = 'unavailable';
        sitePreviewStatus.textContent = message;
    }
    finally {
        if (request === sitePreviewRequest) {
            sitePreviewSubmit.disabled = false;
            sitePreviewSubmit.removeAttribute('aria-busy');
        }
    }
});
const jobsRefresh = document.querySelector('#jobs-refresh');
const jobsStatus = document.querySelector('#jobs-status');
const jobsNotices = document.querySelector('#jobs-notifications');
const jobsList = document.querySelector('#jobs-list');
const jobsPagination = document.querySelector('#jobs-pagination');
const jobsPrevious = document.querySelector('#jobs-previous');
const jobsNext = document.querySelector('#jobs-next');
const jobsPage = document.querySelector('#jobs-page');
const jobDetail = document.querySelector('#job-detail');
const jobDetailTitle = document.querySelector('#job-detail-title');
const jobDetailStatus = document.querySelector('#job-detail-status');
const jobDetailFields = document.querySelector('#job-detail-fields');
const jobDetailRetry = document.querySelector('#job-detail-retry');
const jobDetailClose = document.querySelector('#job-detail-close');
let jobsRequest = 0;
let jobStateScope = '';
let detailRequest = 0;
let jobsController;
let detailController;
let selectedJob;
let jobsCursors = [''];
let jobsNextAfter = '';
const jobStates = new Map();
function renderJobChanges(jobs) {
    const scope = jobs.length && jobs.every(job => job.requested_by && job.tenant_id === jobs[0].tenant_id && job.requested_by === jobs[0].requested_by)
        ? `${jobs[0].tenant_id}\u0000${jobs[0].requested_by}` : '';
    const scopeChanged = !scope || scope !== jobStateScope;
    if (scopeChanged) {
        invalidateSessionSensitiveState(true);
        jobStates.clear();
        jobsNotices?.replaceChildren();
        jobStateScope = scope;
    }
    if (!scope)
        return scopeChanged;
    const changes = [];
    for (const job of jobs) {
        const previous = jobStates.get(job.id);
        if (previous !== undefined && previous !== job.state)
            changes.push({ id: job.id, kind: job.kind, previous, current: job.state });
        if (!jobStates.has(job.id) && jobStates.size >= 5000)
            jobStates.delete(jobStates.keys().next().value);
        jobStates.set(job.id, job.state);
    }
    if (!jobsNotices || changes.length === 0)
        return scopeChanged;
    for (const change of changes) {
        const item = document.createElement('li');
        const message = document.createElement('span');
        message.textContent = `Job ${change.id} (${change.kind}) changed from ${change.previous} to ${change.current}.`;
        const dismiss = document.createElement('button');
        dismiss.type = 'button';
        dismiss.textContent = 'Dismiss';
        dismiss.setAttribute('aria-label', `Dismiss update for job ${change.id}`);
        dismiss.addEventListener('click', () => {
            const focusTarget = item.nextElementSibling?.querySelector('button')
                ?? item.previousElementSibling?.querySelector('button')
                ?? jobsRefresh;
            item.remove();
            focusTarget?.focus();
        });
        item.append(message, dismiss);
        jobsNotices.prepend(item);
    }
    while (jobsNotices.children.length > 5)
        jobsNotices.lastElementChild?.remove();
    return scopeChanged;
}
function jobsErrorCode(error) {
    return error instanceof MyJobsError ? error.code : 'unavailable';
}
function jobsErrorMessage(code) {
    switch (code) {
        case 'session_required': return 'A secure browser session is required. Public sign-in is not available in this preview.';
        case 'auth_unconfigured': return 'Job access is not configured on this panel. Public sign-in is not available in this preview.';
        case 'forbidden': return 'Your current session cannot read jobs. Refresh after your access changes.';
        case 'not_found': return 'This job is not available in your workspace.';
        case 'jobs_unconfigured': return 'Job storage is not enabled on this panel. Refresh jobs to retry.';
        case 'jobs_unavailable': return 'Job storage is unavailable. Try again.';
        case 'timeout': return 'The job request timed out. Try again.';
        case 'invalid_response': return 'The panel returned an unsupported job response. Try again.';
        default: return 'The job request could not be completed. Try again.';
    }
}
function isJobAccessFailure(code) {
    return code === 'session_required' || code === 'auth_unconfigured' || code === 'forbidden' || code === 'not_found';
}
function clearJobDetail() {
    selectedJob = undefined;
    ++detailRequest;
    detailController?.abort();
    jobDetailFields?.replaceChildren();
    if (jobDetail) {
        jobDetail.hidden = true;
        jobDetail.removeAttribute('aria-busy');
    }
    if (jobDetailStatus)
        jobDetailStatus.textContent = '';
    if (jobDetailRetry)
        jobDetailRetry.hidden = true;
}
function clearJobsForAccessFailure(code) {
    invalidateSessionSensitiveState();
    if (jobsStatus) {
        jobsStatus.textContent = jobsErrorMessage(code);
        jobsStatus.dataset.state = code;
    }
}
function clearJobsState() {
    ++jobsRequest;
    jobsController?.abort();
    jobsList?.replaceChildren();
    jobsList?.removeAttribute('aria-busy');
    jobsCursors = [''];
    jobsNextAfter = '';
    if (jobsPagination)
        jobsPagination.hidden = true;
    clearJobDetail();
    jobStates.clear();
    jobStateScope = '';
    jobsNotices?.replaceChildren();
    if (jobsStatus) {
        jobsStatus.textContent = 'Jobs cleared. Refresh jobs to check your current access.';
        jobsStatus.dataset.state = '';
    }
    if (jobsPrevious)
        jobsPrevious.disabled = true;
    if (jobsNext)
        jobsNext.disabled = true;
    if (jobsPage)
        jobsPage.textContent = '';
    if (jobDetailTitle)
        jobDetailTitle.textContent = 'Job details';
    if (jobsRefresh) {
        jobsRefresh.textContent = 'Refresh jobs';
        jobsRefresh.removeAttribute('aria-busy');
    }
}
function jobDate(raw) {
    const date = new Date(raw);
    return Number.isNaN(date.valueOf()) ? raw : date.toLocaleString();
}
function renderJobs(jobs) {
    if (!jobsList)
        return;
    jobsList.replaceChildren();
    for (const job of jobs) {
        const row = document.createElement('li');
        row.className = 'job-entry';
        const copy = document.createElement('div');
        copy.className = 'job-entry-copy';
        const kind = document.createElement('strong');
        kind.textContent = job.kind;
        const id = document.createElement('span');
        id.className = 'job-id';
        id.textContent = job.id;
        const summary = document.createElement('span');
        summary.className = 'job-summary';
        summary.textContent = `${job.state} · Created ${jobDate(job.created_at)}`;
        const button = document.createElement('button');
        button.type = 'button';
        button.textContent = 'View details';
        button.dataset.jobId = job.id;
        button.setAttribute('aria-label', `View details for job ${job.id}`);
        button.setAttribute('aria-controls', 'job-detail');
        button.setAttribute('aria-pressed', 'false');
        button.addEventListener('click', () => void selectJob(job.id, button, true));
        copy.append(kind, id, summary);
        row.append(copy, button);
        jobsList.append(row);
    }
}
async function showJobsPage(cursors, moveFocus = false) {
    if (!jobsStatus || !jobsList || !jobsRefresh)
        return;
    const request = ++jobsRequest;
    jobsController?.abort();
    jobsController = new AbortController();
    const controller = jobsController;
    clearJobDetail();
    jobsNotices?.replaceChildren();
    jobsList.replaceChildren();
    jobsList.setAttribute('aria-busy', 'true');
    if (jobsPagination)
        jobsPagination.hidden = true;
    jobsRefresh.setAttribute('aria-busy', 'true');
    jobsRefresh.textContent = 'Refresh jobs';
    jobsStatus.dataset.state = 'loading';
    jobsStatus.textContent = 'Loading jobs for your current session…';
    if (moveFocus)
        jobsStatus.focus();
    try {
        const page = await loadMyJobsPage(cursors[cursors.length - 1], undefined, { signal: controller.signal });
        if (request !== jobsRequest || controller.signal.aborted)
            return;
        const scopeChanged = renderJobChanges(page.jobs);
        if (scopeChanged && cursors.length > 1) {
            // Ordering cursors are not identity proofs. Discard a page reached with
            // another or unknown principal's history and fetch the current first page.
            jobsCursors = [''];
            jobsNextAfter = '';
            await showJobsPage(['']);
            return;
        }
        jobsCursors = cursors;
        jobsNextAfter = page.next_after;
        renderJobs(page.jobs);
        jobsStatus.dataset.state = page.jobs.length ? 'available' : 'empty';
        jobsStatus.textContent = page.jobs.length ? `Page ${cursors.length}: ${page.jobs.length} ${page.jobs.length === 1 ? 'job' : 'jobs'} returned for your current session. Select a job to read its metadata.` : 'No jobs returned for your current access.';
        if (jobsPagination && jobsPrevious && jobsNext && jobsPage) {
            jobsPrevious.disabled = cursors.length === 1;
            jobsNext.disabled = !page.next_after;
            jobsPage.textContent = `Page ${cursors.length}`;
            jobsPagination.hidden = cursors.length === 1 && !page.next_after;
        }
    }
    catch (error) {
        if (request !== jobsRequest || controller.signal.aborted)
            return;
        const code = jobsErrorCode(error);
        if (isJobAccessFailure(code)) {
            clearJobsForAccessFailure(code);
            return;
        }
        jobsStatus.dataset.state = code;
        jobsStatus.textContent = jobsErrorMessage(code);
    }
    finally {
        if (request === jobsRequest) {
            jobsList.removeAttribute('aria-busy');
            jobsRefresh.removeAttribute('aria-busy');
        }
    }
}
async function selectJob(id, opener, moveFocus) {
    if (!jobDetail || !jobDetailStatus || !jobDetailFields || !jobDetailTitle || !jobDetailRetry)
        return;
    const request = ++detailRequest;
    detailController?.abort();
    detailController = new AbortController();
    const controller = detailController;
    selectedJob = { id, opener };
    for (const button of Array.from(jobsList?.querySelectorAll('button[data-job-id]') ?? []))
        button.setAttribute('aria-pressed', String(button.dataset.jobId === id));
    jobDetail.hidden = false;
    jobDetail.setAttribute('aria-busy', 'true');
    jobDetailFields.replaceChildren();
    jobDetailRetry.hidden = true;
    jobDetailTitle.textContent = `Job ${id}`;
    jobDetailStatus.dataset.state = 'loading';
    jobDetailStatus.textContent = 'Loading job metadata…';
    if (moveFocus)
        jobDetailTitle.focus();
    try {
        const job = await loadMyJob(id, undefined, { signal: controller.signal });
        if (request !== detailRequest || controller.signal.aborted)
            return;
        const values = [['Job ID', job.id], ['Kind', job.kind], ['State', job.state], ['Tenant', job.tenant_id], ['Requester', job.requested_by ?? 'Not recorded'], ['Created', jobDate(job.created_at)], ['Updated', jobDate(job.updated_at)], ['Idempotency key', job.idempotency_key]];
        for (const [label, value] of values) {
            const term = document.createElement('dt');
            term.textContent = label;
            const description = document.createElement('dd');
            description.textContent = value;
            jobDetailFields.append(term, description);
        }
        jobDetailStatus.dataset.state = 'available';
        jobDetailStatus.textContent = 'Recorded queue metadata. A completed validation.noop job does not provision a site or change the host.';
    }
    catch (error) {
        if (request !== detailRequest || controller.signal.aborted)
            return;
        const code = jobsErrorCode(error);
        if (isJobAccessFailure(code)) {
            const focused = document.activeElement;
            clearJobsForAccessFailure(code);
            focusAfterRemoval(focused, jobsRefresh);
            return;
        }
        jobDetailStatus.dataset.state = code;
        jobDetailStatus.textContent = jobsErrorMessage(code);
        jobDetailRetry.hidden = false;
    }
    finally {
        if (request === detailRequest)
            jobDetail.removeAttribute('aria-busy');
    }
}
jobsRefresh?.addEventListener('click', () => void showJobsPage(['']));
jobsPrevious?.addEventListener('click', () => { if (jobsCursors.length > 1)
    void showJobsPage(jobsCursors.slice(0, -1), true); });
jobsNext?.addEventListener('click', () => { if (jobsNextAfter)
    void showJobsPage([...jobsCursors, jobsNextAfter], true); });
jobDetailRetry?.addEventListener('click', () => { if (selectedJob)
    void selectJob(selectedJob.id, selectedJob.opener, true); });
jobDetailClose?.addEventListener('click', () => {
    const opener = selectedJob?.opener;
    clearJobDetail();
    opener?.setAttribute('aria-pressed', 'false');
    if (opener?.isConnected && !opener.disabled)
        opener.focus();
});
const filesPreview = document.querySelector('#files-preview');
const filesPreviewTitle = document.querySelector('#files-preview-title');
const filesPreviewContent = document.querySelector('#files-preview-content');
const filesPreviewClose = document.querySelector('#files-preview-close');
let filesPreviewRequestID = 0;
let filesPreviewReturnFocus = null;
function clearFilePreview({ restoreFocus = false } = {}) {
    filesPreviewRequestID++;
    if (filesPreview)
        filesPreview.hidden = true;
    if (filesPreviewContent)
        filesPreviewContent.textContent = '';
    if (filesPreviewTitle)
        filesPreviewTitle.textContent = 'Text preview';
    const returnFocus = restoreFocus ? filesPreviewReturnFocus : null;
    filesPreviewReturnFocus = null;
    if (returnFocus?.isConnected && !returnFocus.disabled)
        returnFocus.focus();
}
// Focus returns only after an explicit close, never after blur/visibility cleanup.
filesPreviewClose?.addEventListener('click', () => clearFilePreview({ restoreFocus: true }));
document.addEventListener('keydown', event => {
    if (event.key !== 'Escape' || filesPreview?.hidden)
        return;
    const focused = document.activeElement;
    if (!filesPreview?.contains(focused) && focused !== filesPreviewReturnFocus)
        return;
    event.preventDefault();
    clearFilePreview({ restoreFocus: true });
});
const filesFilter = document.querySelector('#files-filter');
const filesPrefixInput = document.querySelector('#files-prefix');
let filesPrefix = '';
let filesDisplayedPrefix = null;
const filesRefresh = document.querySelector('#files-refresh');
const filesNext = document.querySelector('#files-next');
const filesPrevious = document.querySelector('#files-previous');
const maxFilesPages = 100;
let filesHistory = [''];
let filesDisplayedPath = null;
let filesNextAfter = '';
let filesRequestID = 0;
const filesStatus = document.querySelector('#files-status');
const filesList = document.querySelector('#files-list');
const filesBreadcrumbs = document.querySelector('#files-breadcrumbs');
let filesPath = [];
function formatFileSize(size) {
    if (size < 1024)
        return `${size} B`;
    if (size < 1024 * 1024)
        return `${(size / 1024).toFixed(1)} KB`;
    return `${(size / (1024 * 1024)).toFixed(1)} MB`;
}
function renderFilesBreadcrumbs() {
    if (!filesBreadcrumbs)
        return;
    filesBreadcrumbs.replaceChildren();
    const labels = ['Files', ...filesPath];
    labels.forEach((label, index) => {
        if (index > 0) {
            const separator = document.createElement('span');
            separator.textContent = '›';
            separator.setAttribute('aria-hidden', 'true');
            filesBreadcrumbs.append(separator);
        }
        const button = document.createElement('button');
        button.type = 'button';
        button.textContent = label;
        button.setAttribute('aria-current', index === labels.length - 1 ? 'location' : 'false');
        button.addEventListener('click', () => {
            filesPath = filesPath.slice(0, index);
            filesPrefix = '';
            if (filesPrefixInput)
                filesPrefixInput.value = '';
            void refreshFiles([''], null, button);
        });
        filesBreadcrumbs.append(button);
    });
}
function renderFilesEntries(entries) {
    if (!filesList)
        return;
    filesList.replaceChildren();
    const rowPath = filesPath.join('/');
    const rowActive = () => !filesRefresh?.disabled && filesPath.join('/') === rowPath && filesDisplayedPath === rowPath;
    for (const entry of entries) {
        const item = document.createElement('li');
        item.className = 'file-entry';
        const name = document.createElement('span');
        name.className = 'file-entry-name';
        name.textContent = entry.kind === 'directory' ? `📁 ${entry.name}` : entry.name;
        const detail = document.createElement('span');
        detail.className = 'file-entry-detail';
        detail.textContent = entry.kind === 'file' ? formatFileSize(entry.size) : entry.kind === 'directory' ? 'Folder' : entry.kind === 'symlink' ? 'Link · not followed' : 'Unsupported entry';
        item.append(name, detail);
        if (entry.kind === 'directory') {
            const open = document.createElement('button');
            open.type = 'button';
            open.textContent = 'Open folder';
            open.setAttribute('aria-label', `Open folder ${entry.name}`);
            open.addEventListener('click', () => {
                if (!rowActive())
                    return;
                filesPath = [...filesPath, entry.name];
                filesPrefix = '';
                if (filesPrefixInput)
                    filesPrefixInput.value = '';
                void refreshFiles([''], null, open);
            });
            item.append(open);
        }
        else if (entry.kind === 'file') {
            const download = document.createElement('button');
            download.type = 'button';
            download.textContent = 'Download';
            download.setAttribute('aria-label', `Download ${entry.name}`);
            download.addEventListener('click', () => { if (rowActive())
                void downloadFile(entry.name, download, rowPath); });
            item.append(download);
            const preview = document.createElement('button');
            preview.type = 'button';
            preview.textContent = 'Preview text';
            preview.setAttribute('aria-label', `Preview text ${entry.name}`);
            preview.disabled = entry.size > 256 * 1024;
            preview.addEventListener('click', () => { if (rowActive())
                void showFilePreview(entry.name, rowPath, preview); });
            item.append(preview);
        }
        filesList.append(item);
    }
    if (entries.length === 0) {
        const empty = document.createElement('li');
        empty.className = 'file-entry';
        empty.textContent = 'No items on this page.';
        filesList.append(empty);
    }
}
async function refreshFiles(history = [''], returnFocus = null, statusTrigger) {
    if (!filesRefresh || !filesStatus || !filesList)
        return;
    clearFilePreview();
    const requestID = ++filesRequestID;
    const requestedPath = filesPath.join('/');
    const requestedPrefix = filesPrefix;
    filesStatus.dataset.state = 'loading';
    filesStatus.textContent = 'Loading files…';
    if (statusTrigger && document.activeElement === statusTrigger && statusTrigger.matches(':focus-visible')) {
        filesStatus.focus();
    }
    { // A refresh may run under a different session, including at the same path.
        filesList.replaceChildren();
        filesDisplayedPath = null;
        filesDisplayedPrefix = null;
        filesNextAfter = '';
        filesHistory = [''];
        if (filesBreadcrumbs)
            filesBreadcrumbs.textContent = 'Files';
    }
    filesRefresh.disabled = true;
    filesRefresh.setAttribute('aria-busy', 'true');
    if (filesNext)
        filesNext.disabled = true;
    if (filesPrevious)
        filesPrevious.disabled = true;
    try {
        const page = await listTenantFilesPage(requestedPath, history[history.length - 1], fetch, undefined, requestedPrefix);
        if (requestID !== filesRequestID)
            return;
        const entries = page.entries;
        filesHistory = history;
        filesDisplayedPath = requestedPath;
        filesDisplayedPrefix = requestedPrefix;
        filesNextAfter = page.next_after;
        if (filesNext)
            filesNext.disabled = !filesNextAfter || filesHistory.length >= maxFilesPages;
        if (filesPrevious)
            filesPrevious.disabled = filesHistory.length <= 1;
        renderFilesBreadcrumbs();
        renderFilesEntries(entries);
        filesStatus.dataset.state = 'available';
        filesStatus.textContent = `Folder ${requestedPath || 'Files'}. Page ${filesHistory.length}: ${entries.length} ${entries.length === 1 ? 'item' : 'items'}. Folder changes may affect results; refresh to restart. Links are never followed.${filesNextAfter && filesHistory.length >= maxFilesPages ? ' Page limit reached; refresh to restart.' : ''}`;
    }
    catch (error) {
        if (requestID !== filesRequestID)
            return;
        const restorePagerFocus = returnFocus && (document.activeElement === document.body || document.activeElement === returnFocus);
        if (clearFilesOnDenial(error) && restorePagerFocus)
            filesRefresh.focus();
        filesStatus.dataset.state = 'unavailable';
        filesStatus.textContent = error instanceof Error ? error.message : 'Files could not be loaded. Try again.';
    }
    finally {
        if (requestID !== filesRequestID)
            return;
        filesRefresh.disabled = false;
        filesRefresh.removeAttribute('aria-busy');
        if (returnFocus && (document.activeElement === document.body || document.activeElement === returnFocus)) {
            const oppositePager = returnFocus === filesNext ? filesPrevious : filesNext;
            if (!returnFocus.disabled)
                returnFocus.focus();
            else if (oppositePager && !oppositePager.disabled)
                oppositePager.focus();
            else if (oppositePager?.disabled && !filesRefresh.disabled)
                filesRefresh.focus();
        }
    }
}
filesFilter?.addEventListener('submit', event => {
    event.preventDefault();
    filesPrefix = filesPrefixInput?.value ?? '';
    void refreshFiles();
});
filesNext?.addEventListener('click', () => {
    if (filesNextAfter && filesHistory.length < maxFilesPages) {
        void refreshFiles([...filesHistory, filesNextAfter], document.activeElement === filesNext ? filesNext : null);
    }
});
filesPrevious?.addEventListener('click', () => {
    if (filesHistory.length > 1) {
        void refreshFiles(filesHistory.slice(0, -1), document.activeElement === filesPrevious ? filesPrevious : null);
    }
});
function clearFilesOnDenial(error) {
    if (!(error instanceof FilesExplorerError) || ![401, 403, 404].includes(error.status))
        return false;
    invalidateSessionSensitiveState();
    return true;
}
function clearFilesState() {
    clearFilePreview();
    filesRequestID++;
    if (filesRefresh) {
        filesRefresh.disabled = false;
        filesRefresh.removeAttribute('aria-busy');
    }
    filesList?.replaceChildren();
    filesDisplayedPath = null;
    filesDisplayedPrefix = null;
    filesPath = [];
    filesPrefix = '';
    if (filesPrefixInput)
        filesPrefixInput.value = '';
    filesHistory = [''];
    filesNextAfter = '';
    renderFilesBreadcrumbs();
    if (filesPrevious)
        filesPrevious.disabled = true;
    if (filesNext)
        filesNext.disabled = true;
    if (filesStatus) {
        filesStatus.dataset.state = '';
        filesStatus.textContent = 'Files cleared. Refresh files to check your current access.';
    }
}
// A denial or focus loss is a boundary for every tenant-scoped panel. Each
// cleanup advances its request generation before stale responses can publish.
function invalidateSessionSensitiveState(preserveJobs = false) {
    clearSitesState();
    if (!preserveJobs)
        clearJobsState();
    clearFilesState();
}
document.addEventListener('visibilitychange', () => { if (document.hidden)
    invalidateSessionSensitiveState(); });
window.addEventListener('blur', () => invalidateSessionSensitiveState());
window.addEventListener('pagehide', () => invalidateSessionSensitiveState());
async function showFilePreview(name, rowPath, returnFocus) {
    clearFilePreview();
    filesPreviewReturnFocus = returnFocus;
    const requestID = filesPreviewRequestID;
    if (filesStatus) {
        filesStatus.dataset.state = 'loading';
        filesStatus.textContent = 'Loading text preview…';
    }
    try {
        const text = await previewTenantText(rowPath ? `${rowPath}/${name}` : name);
        if (requestID !== filesPreviewRequestID || document.hidden || !document.hasFocus())
            return;
        if (filesPreviewTitle)
            filesPreviewTitle.textContent = `Text preview: ${name}`;
        if (filesPreviewContent)
            filesPreviewContent.textContent = text;
        if (filesPreview)
            filesPreview.hidden = false;
        if (filesStatus) {
            filesStatus.dataset.state = 'available';
            filesStatus.textContent = 'Text preview loaded.';
        }
    }
    catch (error) {
        if (requestID !== filesPreviewRequestID)
            return;
        clearFilePreview();
        clearFilesOnDenial(error);
        if (filesStatus) {
            filesStatus.dataset.state = 'unavailable';
            filesStatus.textContent = error instanceof Error ? error.message : 'Text preview unavailable.';
        }
    }
}
async function downloadFile(name, button, rowPath) {
    const requestID = filesRequestID;
    const focusStatus = document.activeElement === button && button.matches(':focus-visible') ? filesStatus : null;
    let restoreButton = focusStatus !== null;
    const cancelFocusReturn = () => { restoreButton = false; };
    if (filesStatus) {
        filesStatus.dataset.state = 'loading';
        filesStatus.textContent = 'Downloading file…';
    }
    if (focusStatus) {
        focusStatus.focus();
        focusStatus.addEventListener('blur', cancelFocusReturn, { once: true });
    }
    button.disabled = true;
    try {
        const file = await downloadTenantFile(rowPath ? `${rowPath}/${name}` : name);
        if (requestID !== filesRequestID || filesPath.join('/') !== rowPath)
            return;
        const objectURL = URL.createObjectURL(file.blob);
        const link = document.createElement('a');
        link.href = objectURL;
        link.download = file.name;
        link.hidden = true;
        document.body.append(link);
        link.click();
        link.remove();
        window.setTimeout(() => URL.revokeObjectURL(objectURL), 1000);
        if (filesStatus) {
            filesStatus.dataset.state = 'available';
            filesStatus.textContent = `Downloaded ${file.name}.`;
        }
    }
    catch (error) {
        if (requestID !== filesRequestID || filesPath.join('/') !== rowPath)
            return;
        const focused = document.activeElement;
        const focusInFiles = filesStatus?.closest('.files-explorer')?.contains(focused);
        clearFilePreview();
        clearFilesOnDenial(error);
        if (filesStatus) {
            filesStatus.dataset.state = 'unavailable';
            filesStatus.textContent = error instanceof Error ? error.message : 'The file could not be downloaded. Try again.';
            if (focusInFiles && focused && (!focused.isConnected || focused.closest('[hidden]')))
                filesStatus.focus();
        }
    }
    finally {
        button.disabled = false;
        focusStatus?.removeEventListener('blur', cancelFocusReturn);
        if (restoreButton && requestID === filesRequestID && button.isConnected && document.activeElement === focusStatus) {
            button.focus();
        }
    }
}
filesRefresh?.addEventListener('click', () => void refreshFiles([''], null, filesRefresh));
renderFilesBreadcrumbs();
