// Decompresses a zstd paste off the main thread with the vendored WASM build
// of the reference decoder. Receives {chunks, size}; replies {text} or {error}.
import {ZSTDDecoder} from './vendor/zstddec/zstddec-stream.mjs';

function concat(chunks) {
    if (chunks.length === 1) return chunks[0];
    const data = new Uint8Array(chunks.reduce((sum, chunk) => sum + chunk.byteLength, 0));
    let offset = 0;
    for (const chunk of chunks) {
        data.set(chunk, offset);
        offset += chunk.byteLength;
    }
    return data;
}

self.addEventListener('message', async ({data: {chunks, size}}) => {
    try {
        const decoder = new ZSTDDecoder();
        await decoder.init();
        let text;
        if (size > 0) {
            // One-shot decode into a buffer of the declared size (every frame has it).
            // decode() does not report zstd errors; a short or long result is one.
            const out = decoder.decode(concat(chunks), size);
            if (out.byteLength !== size) throw new Error(`corrupt data (${out.byteLength} of ${size} bytes)`);
            text = new TextDecoder().decode(out);
        } else {
            const textDecoder = new TextDecoder();
            const parts = [];
            for (const out of decoder.decodeStreaming(chunks)) parts.push(textDecoder.decode(out, {stream: true}));
            parts.push(textDecoder.decode());
            text = parts.join('');
        }
        self.postMessage({text});
    } catch (error) {
        self.postMessage({error: error?.message || String(error)});
    }
});
