const maxFileBytes = 16 * 1024 * 1024;
// Fits the built-in API's 1,000-entry pages with 255-byte names; injected services may differ.
const maxListingResponseBytes = 2 * 1024 * 1024;
const maxPageNameBytes = 255;
const utf8 = new TextEncoder();
const timeoutMilliseconds = 10000;

const responseMessages = new Map([
    [401, 'Sign in with a secure browser session to browse files.'],
    [403, 'Your account cannot access these files.'],
    [404, 'That file or folder is not available.'],
    [413, 'The file or folder listing exceeds the supported limit.'],
    [503, 'File access is unavailable on this server.'],
]);

export class FilesExplorerError extends Error {
    constructor(message, status = 0) {
        super(message);
        this.status = status;
        this.name = 'FilesExplorerError';
    }
}

export function validateFilesPath(path) {
    if (typeof path !== 'string' || path.startsWith('/') || path.includes('\\'))
        throw new FilesExplorerError('The selected path is invalid.');
    if (path === '')
        return '';
    const parts = path.split('/');
    if (parts.some(part => part === '' || part === '.' || part === '..' || /[\u0000-\u001f\u007f]/u.test(part)))
        throw new FilesExplorerError('The selected path is invalid.');
    return path;
}

function filesURL(path, content = false) {
    const params = new URLSearchParams({ path: validateFilesPath(path) });
    return `/api/v1/files${content ? '/content' : ''}?${params.toString()}`;
}

async function withTimeout(fetcher, url, options, consume, timeoutMillisecondsOverride) {
    const controller = new AbortController();
    const timeout = setTimeout(() => controller.abort(), timeoutMillisecondsOverride ?? timeoutMilliseconds);
    try {
        const response = await fetcher(url, { ...options, signal: controller.signal });
        return await consume(response, controller.signal);
    }
    finally {
        clearTimeout(timeout);
    }
}

function failureMessage(status) {
    return responseMessages.get(status) ?? 'Files could not be loaded. Check the connection and try again.';
}

function expectedBodyLength(headers, declaredLength) {
    // Fetch may decode the body while preserving the encoded Content-Length.
    const encodings = headers?.get?.('Content-Encoding')?.split(',').map(value => value.trim().toLowerCase());
    return declaredLength !== null && declaredLength !== undefined && (!encodings || encodings.every(value => value === '' || value === 'identity'))
        ? Number(declaredLength) : null;
}

function cancelReader(reader) {
    try {
        reader.cancel().catch(() => {});
    }
    catch {}
}

function requestAbortError() {
    const error = new Error('The file request timed out.');
    error.name = 'AbortError';
    return error;
}

async function readListingBytes(response, signal) {
    const reader = response.body?.getReader?.();
    if (!reader)
        throw new FilesExplorerError('The server returned an unexpected file listing.');
    const bytes = new Uint8Array(maxListingResponseBytes);
    let totalBytes = 0;
    const cancel = () => cancelReader(reader);
    signal?.addEventListener('abort', cancel, { once: true });
    try {
        if (signal?.aborted) {
            cancel();
            throw requestAbortError();
        }
        while (true) {
            let result;
            try {
                result = await reader.read();
            }
            catch (error) {
                if (signal?.aborted)
                    throw requestAbortError();
                throw error;
            }
            if (signal?.aborted)
                throw requestAbortError();
            if (result.done)
                break;
            if (!(result.value instanceof Uint8Array)) {
                cancel();
                throw new FilesExplorerError('The server returned an unexpected file listing.');
            }
            if (result.value.byteLength > maxListingResponseBytes - totalBytes) {
                cancel();
                throw new FilesExplorerError('The server returned an unexpected file listing.');
            }
            bytes.set(result.value, totalBytes);
            totalBytes += result.value.byteLength;
        }
        return bytes.subarray(0, totalBytes);
    }
    finally {
        signal?.removeEventListener('abort', cancel);
        try {
            reader.releaseLock();
        }
        catch {}
    }
}

export async function listTenantFiles(path = '', fetcher = fetch, timeoutOverride) {
    return listFiles(path, null, fetcher, timeoutOverride);
}

function validFileName(name, paged) {
    if (typeof name !== 'string' || name === '' || name === '.' || name === '..')
        return false;
    // An unpaired surrogate would silently become a different filename in TextEncoder.
    if (paged && (name.length > maxPageNameBytes || /[\uD800-\uDFFF]/u.test(name) ||
        utf8.encode(name).length > maxPageNameBytes))
        return false;
    return !/[\/\\\u0000-\u001f\u007f]/u.test(name);
}

function compareFileNames(left, right) {
    const leftBytes = utf8.encode(left);
    const rightBytes = utf8.encode(right);
    const sharedLength = Math.min(leftBytes.length, rightBytes.length);
    for (let i = 0; i < sharedLength; i++) {
        if (leftBytes[i] !== rightBytes[i])
            return leftBytes[i] - rightBytes[i];
    }
    return leftBytes.length - rightBytes.length;
}

export async function listTenantFilesPage(path = '', after = '', fetcher = fetch, timeoutOverride, prefix = '') {
    if (after !== '' && !validFileName(after, true))
        throw new FilesExplorerError('The file page is invalid. Refresh the folder.');
    if (typeof prefix !== 'string' || /[\uD800-\uDFFF]/u.test(prefix) || utf8.encode(prefix).length > 128 || /[\/\\\u0000-\u001f\u007f]/u.test(prefix))
        throw new FilesExplorerError('The filename prefix is invalid.');
    return listFiles(path, after, fetcher, timeoutOverride, prefix);
}

async function listFiles(path, after, fetcher, timeoutOverride, prefix = '') {
    try {
        const url = filesURL(path) + (after === null ? '' : `&page=1&after=${encodeURIComponent(after)}${prefix ? `&prefix=${encodeURIComponent(prefix)}` : ''}`);
        return await withTimeout(fetcher, url, {
            method: 'GET',
            credentials: 'same-origin',
            cache: 'no-store',
            headers: { Accept: 'application/json' },
        }, async (response, signal) => {
            if (!response.ok)
                throw new FilesExplorerError(failureMessage(response.status), response.status);
            const mediaType = (response.headers?.get?.('Content-Type') ?? '').split(';', 1)[0].trim().toLowerCase();
            if (response.status !== 200 || mediaType !== 'application/json')
                throw new FilesExplorerError('The server returned an unexpected file listing.');
            let body;
            try {
                const bytes = await readListingBytes(response, signal);
                const decoder = new TextDecoder('utf-8', { fatal: after !== null });
                body = JSON.parse(decoder.decode(bytes));
            }
            catch (error) {
                if (error?.name === 'AbortError')
                    throw error;
                throw new FilesExplorerError('The server returned an unexpected file listing.');
            }
            if (!body || !Array.isArray(body.entries) || body.entries.length > 1000)
                throw new FilesExplorerError('The server returned an unexpected file listing.');
            let previous = after;
            const entries = body.entries.map(entry => {
                if (!entry || typeof entry !== 'object' || !validFileName(entry.name, after !== null) ||
                    !['file', 'directory', 'symlink', 'other'].includes(entry.kind) ||
                    !Number.isSafeInteger(entry.size) || entry.size < 0) {
                    throw new FilesExplorerError('The server returned an unexpected file listing.');
                }
                if (after !== null) {
                    if (!entry.name.startsWith(prefix) || compareFileNames(previous, entry.name) >= 0)
                        throw new FilesExplorerError('The server returned an unexpected file listing.');
                    previous = entry.name;
                }
                return { name: entry.name, kind: entry.kind, size: entry.size };
            });
            if (after === null) return entries;
            const next = body.next_after;
            // Concurrent removal can leave the cursor beyond the final visible row.
            if (next !== '' && (!validFileName(next, true) || !next.startsWith(prefix) ||
                next === after || compareFileNames(previous, next) > 0))
                throw new FilesExplorerError('The server returned an unexpected file listing.');
            return { entries, next_after: next };
        }, timeoutOverride);
    }
    catch (error) {
        if (error instanceof FilesExplorerError)
            throw error;
        if (error?.name === 'AbortError')
            throw new FilesExplorerError('The file request timed out. Try again.');
        throw new FilesExplorerError('Files could not be reached. Check your connection and try again.');
    }
}

export async function downloadTenantFile(path, fetcher = fetch, timeoutOverride) {
    const safePath = validateFilesPath(path);
    if (!safePath || safePath.split('/').some(part => part === ''))
        throw new FilesExplorerError('Choose a file to download.');
    try {
        return await withTimeout(fetcher, filesURL(safePath, true), {
            method: 'GET',
            credentials: 'same-origin',
            cache: 'no-store',
            headers: { Accept: 'application/octet-stream' },
        }, async response => {
            const cancelBody = () => {
                if (response.body?.cancel) void response.body.cancel().catch(() => {});
            };
            if (!response.ok) {
                cancelBody();
                throw new FilesExplorerError(failureMessage(response.status), response.status);
            }
            if (response.status !== 200 || response.headers?.get?.('Content-Type')?.toLowerCase() !== 'application/octet-stream') {
                cancelBody();
                throw new FilesExplorerError('The server returned an unexpected file format.');
            }
            const length = response.headers?.get?.('Content-Length');
            if (length !== null && length !== undefined && (!/^\d+$/u.test(length) || Number(length) > maxFileBytes)) {
                cancelBody();
                throw new FilesExplorerError('The file exceeds the supported download limit.');
            }
            const expectedLength = expectedBodyLength(response.headers, length);
            const chunks = [];
            let block;
            let blockUsed = 0;
            let total = 0;
            try {
                // A null body is a valid empty HTTP 200 response.
                if (response.body !== null) {
                    const reader = response.body.getReader();
                    try {
                        while (true) {
                            const { value, done } = await reader.read();
                            if (done) break;
                            if (!(value instanceof Uint8Array) || value.byteLength > maxFileBytes - total)
                                throw new FilesExplorerError('The file exceeds the supported download limit.');
                            total += value.byteLength;
                            // Own bounded blocks instead of retaining arbitrary source buffers/views.
                            for (let offset = 0; offset < value.byteLength;) {
                                if (!block || blockUsed === block.length) {
                                    block = new Uint8Array(64 * 1024);
                                    blockUsed = 0;
                                    chunks.push(block);
                                }
                                const count = Math.min(block.length - blockUsed, value.byteLength - offset);
                                block.set(value.subarray(offset, offset + count), blockUsed);
                                offset += count;
                                blockUsed += count;
                            }
                        }
                    }
                    catch (error) {
                        void reader.cancel().catch(() => {});
                        throw error;
                    }
                    finally { reader.releaseLock(); }
                }
            }
            catch (error) {
                if (error instanceof FilesExplorerError || error?.name === 'AbortError')
                    throw error;
                throw new FilesExplorerError('The file response could not be read.');
            }
            if (expectedLength !== null && total !== expectedLength)
                throw new FilesExplorerError('The file response could not be read.');
            if (block && blockUsed < block.length) chunks[chunks.length - 1] = block.subarray(0, blockUsed);
            return {
                name: safePath.slice(safePath.lastIndexOf('/') + 1),
                blob: new Blob(chunks, { type: 'application/octet-stream' }),
            };
        }, timeoutOverride);
    }
    catch (error) {
        if (error instanceof FilesExplorerError)
            throw error;
        if (error?.name === 'AbortError')
            throw new FilesExplorerError('The download timed out. Try again.');
        throw new FilesExplorerError('The file could not be reached. Check your connection and try again.');
    }
}

// Text preview uses bounded streaming; never buffer an unbounded response.
export async function previewTenantText(path, fetcher = fetch, timeoutOverride) {
    const safePath = validateFilesPath(path);
    if (!safePath) throw new FilesExplorerError('Choose a file to preview.');
    const maxBytes = 256 * 1024;
    try {
        return await withTimeout(fetcher, filesURL(safePath, true), {
            method: 'GET', credentials: 'same-origin', cache: 'no-store',
            headers: { Accept: 'application/octet-stream' },
        }, async response => {
            if (!response.ok) throw new FilesExplorerError(failureMessage(response.status), response.status);
            if (response.status !== 200 || response.headers?.get?.('Content-Type')?.toLowerCase() !== 'application/octet-stream')
                throw new FilesExplorerError('The server returned an unexpected file format.');
            const length = response.headers?.get?.('Content-Length');
            if (length !== null && length !== undefined && (!/^\d+$/u.test(length) || Number(length) > maxBytes)) {
                if (response.body?.cancel) void response.body.cancel().catch(() => {});
                throw new FilesExplorerError('This file is too large to preview.');
            }
            const expectedLength = expectedBodyLength(response.headers, length);
            if (response.body === null) {
                if (expectedLength !== null && expectedLength !== 0)
                    throw new FilesExplorerError('The file response could not be read.');
                return '';
            }
            if (!response.body?.getReader) throw new FilesExplorerError('Text preview is unavailable in this browser.');
            const reader = response.body.getReader();
            const chunks = []; let total = 0;
            try {
                while (true) {
                    const {value, done} = await reader.read();
                    if (done) break;
                    if (!(value instanceof Uint8Array) || value.byteLength > maxBytes - total)
                        throw new FilesExplorerError('This file is too large to preview.');
                    total += value.byteLength;
                    chunks.push(value);
                }
            } catch (error) {
                void reader.cancel().catch(() => {});
                throw error;
            } finally { reader.releaseLock(); }
            if (expectedLength !== null && total !== expectedLength)
                throw new FilesExplorerError('The file response could not be read.');
            const bytes = new Uint8Array(total); let offset = 0;
            for (const chunk of chunks) { bytes.set(chunk, offset); offset += chunk.byteLength; }
            let text;
            try { text = new TextDecoder('utf-8', {fatal:true}).decode(bytes); }
            catch { throw new FilesExplorerError('Only UTF-8 text files can be previewed.'); }
            if (/[\u0000-\u0008\u000b\u000c\u000e-\u001f\u007f]/u.test(text))
                throw new FilesExplorerError('Only UTF-8 text files can be previewed.');
            return text;
        }, timeoutOverride);
    } catch (error) {
        if (error instanceof FilesExplorerError) throw error;
        if (error?.name === 'AbortError') throw new FilesExplorerError('The file request timed out. Try again.');
        throw new FilesExplorerError('Files could not be reached. Check your connection and try again.');
    }
}
