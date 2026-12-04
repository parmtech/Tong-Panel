const requestTimeoutMs = 3000;
// Leave headroom above the existing 1 MiB stage fixture for JSON framing.
const maxResponseBytes = 2 * 1024 * 1024;

function requestError(kind) {
    const error = new Error(kind);
    error.kind = kind;
    return error;
}

function cancelReader(reader) {
    try {
        reader.cancel().catch(() => {});
    }
    catch {}
}

async function readJSON(response, signal) {
    const length = response.headers?.get?.('Content-Length');
    const coding = response.headers?.get?.('Content-Encoding');
    const encodings = coding?.split(',').map(token => token.trim().toLowerCase());
    // Fetch exposes decoded bytes; encoded Content-Length cannot be compared to them.
    const compareLength = length !== null && length !== undefined
        && (!encodings || encodings.every(token => token === '' || token === 'identity'));
    let declaredLength;
    if (compareLength) {
        declaredLength = length.replace(/^[\t ]+|[\t ]+$/g, '');
        if (!/^\d+$/.test(declaredLength))
            throw requestError('invalid');
    }

    const reader = response.body?.getReader?.();
    if (!reader)
        throw requestError('invalid');
    const bytes = new Uint8Array(maxResponseBytes);
    let totalBytes = 0;
    const cancel = () => cancelReader(reader);
    signal.addEventListener('abort', cancel, { once: true });
    try {
        if (signal.aborted) {
            cancel();
            throw requestError('timeout');
        }
        while (true) {
            const { done, value } = await reader.read();
            if (signal.aborted)
                throw requestError('timeout');
            if (done)
                break;
            if (!(value instanceof Uint8Array))
                throw requestError('invalid');
            if (value.byteLength > maxResponseBytes - totalBytes) {
                cancel();
                throw requestError('invalid');
            }
            bytes.set(value, totalBytes);
            totalBytes += value.byteLength;
        }
        if (signal.aborted)
            throw requestError('timeout');
        if (declaredLength !== undefined && BigInt(totalBytes) !== BigInt(declaredLength))
            throw requestError('invalid');

        return JSON.parse(new TextDecoder().decode(bytes.subarray(0, totalBytes)));
    }
    finally {
        signal.removeEventListener('abort', cancel);
        try {
            reader.releaseLock();
        }
        catch {}
    }
}

async function getJSON(fetcher, path, timeoutMs) {
    const controller = new AbortController();
    let timeout;
    const deadline = new Promise((_, reject) => {
        timeout = setTimeout(() => {
            reject(requestError('timeout'));
            controller.abort();
        }, timeoutMs);
    });
    try {
        const response = await Promise.race([
            fetcher(path, { cache: 'no-store', signal: controller.signal }),
            deadline,
        ]);
        if (!response?.ok)
            throw requestError('unavailable');
        const mediaType = (response.headers?.get?.('Content-Type') ?? '').split(';', 1)[0].trim().toLowerCase();
        if (response.status !== 200 || mediaType !== 'application/json')
            throw requestError('invalid');
        let data;
        try {
            data = await Promise.race([readJSON(response, controller.signal), deadline]);
        }
        catch (error) {
            if (error?.name === 'AbortError' || error?.kind === 'timeout' || error?.kind === 'invalid')
                throw error;
            throw requestError(error?.name === 'SyntaxError' ? 'invalid' : 'unavailable');
        }
        if (!data || typeof data !== 'object' || Array.isArray(data))
            throw requestError('invalid');
        return data;
    }
    catch (error) {
        if (error?.kind)
            throw error;
        if (error?.name === 'AbortError')
            throw requestError('timeout');
        throw requestError('unavailable');
    }
    finally {
        clearTimeout(timeout);
    }
}

/** Checks only the local panel API process, not host or hosted-service health. */
export async function loadPanelStatus(fetcher = fetch, timeoutMs = requestTimeoutMs) {
    const [healthResult, versionResult] = await Promise.allSettled([
        getJSON(fetcher, '/healthz', timeoutMs),
        getJSON(fetcher, '/api/v1/version', timeoutMs),
    ]);
    const checkedAt = new Date();
    if (healthResult.status === 'rejected') {
        const isInvalid = healthResult.reason?.kind === 'invalid';
        return {
            state: isInvalid ? 'unknown' : 'unavailable',
            message: isInvalid
                ? 'Panel response could not be verified. Retry to check again.'
                : 'Panel health check failed. Retry to check again.',
            checkedAt,
        };
    }
    if (healthResult.value.status !== 'ok') {
        return {
            state: 'unknown',
            message: 'Panel response could not be verified. Retry to check again.',
            checkedAt,
        };
    }
    if (versionResult.status === 'rejected'
        || versionResult.value.product !== 'Tong Panel'
        || typeof versionResult.value.stage !== 'string'
        || versionResult.value.stage.length === 0) {
        return {
            state: 'available',
            message: 'Panel process is responding; version information is unavailable.',
            checkedAt,
        };
    }
    return {
        state: 'available',
        message: 'Panel process is responding.',
        version: `${versionResult.value.product} · ${versionResult.value.stage}`,
        checkedAt,
    };
}
