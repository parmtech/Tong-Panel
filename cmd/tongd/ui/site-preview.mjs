const siteIDPattern = /^[A-Za-z0-9_](?:[A-Za-z0-9_-]{0,61}[A-Za-z0-9_])?$/;
const unexpectedFormat = 'The server returned an unexpected preview format.';
const maxErrorBodyBytes = 16 * 1024;
class SitePreviewError extends Error {}

const responseMessages = {
    unauthorized: 'Sign in with a secure browser session to view this site preview.',
    forbidden: 'Your account cannot view this site preview.',
    not_found: 'This site is not available in your workspace.',
    site_not_ready: 'Verify the site’s primary domain before previewing its configuration.',
    site_preview_unavailable: 'The read-only site preview is not enabled on this server.',
};

async function readErrorCode(response, beforeDeadline) {
    if (!response.body || typeof response.body.getReader !== 'function')
        return '';
    const reader = response.body.getReader();
    const chunks = [];
    let length = 0;
    try {
        while (true) {
            const { done, value } = await beforeDeadline(reader.read());
            if (done)
                break;
            if (length + value.byteLength > maxErrorBodyBytes) {
                await beforeDeadline(reader.cancel());
                return '';
            }
            chunks.push(value);
            length += value.byteLength;
        }
        const bytes = new Uint8Array(length);
        let offset = 0;
        for (const chunk of chunks) {
            bytes.set(chunk, offset);
            offset += chunk.byteLength;
        }
        return JSON.parse(new TextDecoder().decode(bytes))?.error?.code ?? '';
    }
    finally {
        reader.releaseLock();
    }
}

export async function loadNginxPreview(siteID, fetcher = globalThis.fetch) {
    if (typeof siteID !== 'string' || !siteIDPattern.test(siteID))
        throw new SitePreviewError('Use 1–63 letters, numbers, hyphens or underscores for the site ID. A hyphen cannot be first or last.');
    const controller = new AbortController();
    const timeoutError = new SitePreviewError('The preview request timed out. Try again.');
    let timer;
    const deadline = new Promise((_, reject) => {
        timer = setTimeout(() => {
            reject(timeoutError);
            controller.abort();
        }, 10000);
    });
    const beforeDeadline = promise => Promise.race([promise, deadline]);
    try {
        const response = await beforeDeadline(fetcher(`/api/v1/sites/${encodeURIComponent(siteID)}/preview/nginx`, {
            method: 'GET',
            credentials: 'same-origin',
            cache: 'no-store',
            headers: { Accept: 'text/plain' },
            signal: controller.signal,
        }));
        if (!response.ok) {
            let code = '';
            try {
                code = await readErrorCode(response, beforeDeadline);
            }
            catch (error) {
                if (error === timeoutError || error?.name === 'AbortError')
                    throw error;
                // Use a fixed message for malformed or non-JSON error bodies.
            }
            const message = typeof code === 'string' && Object.hasOwn(responseMessages, code)
                ? responseMessages[code]
                : 'The site preview could not be loaded. Try again.';
            throw new SitePreviewError(message);
        }
        const mediaType = (response.headers?.get('Content-Type') ?? '').split(';', 1)[0].trim().toLowerCase();
        if (response.status !== 200 || mediaType !== 'text/plain')
            throw new SitePreviewError(unexpectedFormat);
        const length = response.headers.get('Content-Length')?.replace(/^[\t ]+|[\t ]+$/g, '');
        const codings = response.headers.get('Content-Encoding')?.split(',').map(value => value.trim().toLowerCase());
        // Fetch may decode a compressed body while preserving its encoded Content-Length.
        if (length === undefined || codings?.some(coding => coding !== '' && coding !== 'identity'))
            return await beforeDeadline(response.text());
        if (!/^\d+$/.test(length))
            throw new SitePreviewError(unexpectedFormat);
        const bytes = await beforeDeadline(response.arrayBuffer());
        if (BigInt(bytes.byteLength) !== BigInt(length))
            throw new SitePreviewError(unexpectedFormat);
        return new TextDecoder().decode(bytes);
    }
    catch (error) {
        if (error instanceof SitePreviewError)
            throw error;
        if (error instanceof Error && error.name === 'AbortError')
            throw timeoutError;
        throw new SitePreviewError('The site preview could not be reached. Check your connection and try again.');
    }
    finally {
        clearTimeout(timer);
    }
}
