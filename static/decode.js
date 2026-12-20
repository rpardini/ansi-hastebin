// Loads a paste from /blob/{key} and decodes it in the browser; the server
// never decompresses. Decoders, best first:
//   1. HTTP Content-Encoding (the server picks it from our Accept-Encoding)
//   2. DecompressionStream (gzip everywhere; zstd where the browser has it)
//   3. zstd WASM in a worker (static/vendor/zstddec)
// ?decoder=native|stream|wasm forces one, for testing.

const override = new URLSearchParams(location.search).get('decoder');
// Upper bound for pastes whose size is unknown.
const maxUnknownSize = 1 << 30;

const messages = {
    404: 'Document not found or expired.',
    429: 'Too many requests. Please try again later.'
};

function supportsDecompressionStream(encoding) {
    try {
        new DecompressionStream(encoding);
        return true;
    } catch {
        return false;
    }
}

// Reads a byte stream, reporting progress, and stops when it exceeds limit.
async function readBytes(stream, phase, total, limit, onProgress) {
    const reader = stream.getReader();
    const chunks = [];
    let loaded = 0;
    for (;;) {
        const {done, value} = await reader.read();
        if (done) break;
        loaded += value.byteLength;
        if (loaded > limit) {
            await reader.cancel();
            throw new Error('The paste is larger than it declares.');
        }
        chunks.push(value);
        onProgress({phase, loaded, total});
    }
    return chunks;
}

function decodeText(chunks) {
    const decoder = new TextDecoder();
    const parts = chunks.map(chunk => decoder.decode(chunk, {stream: true}));
    parts.push(decoder.decode());
    return parts.join('');
}

// Counts compressed bytes on their way into a DecompressionStream.
function counter(phase, total, onProgress) {
    let loaded = 0;
    return new TransformStream({
        transform(chunk, controller) {
            loaded += chunk.byteLength;
            onProgress({phase, loaded, total});
            controller.enqueue(chunk);
        }
    });
}

function decodeInWorker(chunks, size, signal) {
    return new Promise((resolve, reject) => {
        const worker = new Worker(new URL('./decode-worker.js', import.meta.url), {type: 'module'});
        const stop = () => {
            worker.terminate();
            reject(new DOMException('Aborted', 'AbortError'));
        };
        signal?.addEventListener('abort', stop, {once: true});
        worker.addEventListener('message', ({data}) => {
            signal?.removeEventListener('abort', stop);
            worker.terminate();
            if (data.error) reject(new Error(`Unable to decompress the paste: ${data.error}`));
            else resolve(data.text);
        });
        worker.addEventListener('error', event => {
            signal?.removeEventListener('abort', stop);
            worker.terminate();
            reject(new Error(`Unable to start the decompressor: ${event.message || 'worker error'}`));
        });
        worker.postMessage({chunks, size}, chunks.map(chunk => chunk.buffer));
    });
}

async function fetchBlob(key, signal) {
    const headers = override === 'stream' || override === 'wasm' ? {'X-Paste-Raw': '1'} : {};
    let response;
    try {
        response = await fetch(`/blob/${encodeURIComponent(key)}`, {signal, headers});
    } catch (error) {
        if (error.name === 'AbortError') throw error;
        throw new Error('Unable to connect to the server.', {cause: error});
    }
    if (!response.ok) {
        let message;
        try { message = JSON.parse(await response.text()).message; } catch { /* Errors may be plain text. */ }
        throw new Error(messages[response.status] || message || 'Server error. Please try again.');
    }
    return response;
}

// Returns {text, encoding, decoder}. onProgress gets {phase, loaded, total}
// with phase "download" or "decompress"; total is 0 when unknown.
export async function loadPaste(key, {signal, onProgress = () => {}} = {}) {
    const response = await fetchBlob(key, signal);
    const encoding = response.headers.get('X-Paste-Encoding') || 'identity';
    const transfer = response.headers.get('X-Paste-Transfer');
    const size = Number(response.headers.get('X-Decompressed-Size')) || 0;
    // A reverse proxy may compress a response we did not (eg. ingress-nginx gzip/br
    // on text/plain); then Content-Length counts its bytes, not the ones we read.
    const proxyEncoded = transfer !== 'content-encoding' && response.headers.has('Content-Encoding');
    const length = proxyEncoded ? 0 : Number(response.headers.get('Content-Length')) || 0;
    const limit = size || maxUnknownSize;

    if (encoding === 'identity') {
        const chunks = await readBytes(response.body, 'download', length, Infinity, onProgress);
        return {text: decodeText(chunks), encoding, decoder: 'none'};
    }
    if (transfer === 'content-encoding') {
        // The browser decodes while it downloads; body bytes are decoded bytes.
        const chunks = await readBytes(response.body, 'decompress', size, limit, onProgress);
        return {text: decodeText(chunks), encoding, decoder: 'native'};
    }
    // ?decoder=wasm only concerns zstd: gzip has no WASM decoder here.
    if ((override !== 'wasm' || encoding !== 'zstd') && supportsDecompressionStream(encoding)) {
        const stream = response.body
            .pipeThrough(counter('download', length, onProgress))
            .pipeThrough(new DecompressionStream(encoding));
        const chunks = await readBytes(stream, 'decompress', size, limit, () => {});
        return {text: decodeText(chunks), encoding, decoder: 'stream'};
    }
    if (encoding !== 'zstd') throw new Error(`This browser cannot decompress ${encoding} pastes.`);

    const chunks = await readBytes(response.body, 'download', length, Infinity, onProgress);
    onProgress({phase: 'decompress', loaded: 0, total: 0});
    return {text: await decodeInWorker(chunks, size, signal), encoding, decoder: 'wasm'};
}
