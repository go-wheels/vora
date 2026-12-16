import { hmac } from '@noble/hashes/hmac';
import { sha256 } from '@noble/hashes/sha2';
import { bytesToHex, hexToBytes } from '@noble/hashes/utils';

// A single read feeds both hashes. Only the public candidate index leaves the worker
// on a resumed upload, and the secret never needs to cross the worker boundary.
async function hash(file: File, challenge?: string) {
  const size = new Uint8Array(8);
  new DataView(size.buffer).setBigUint64(0, BigInt(file.size));
  const candidate = sha256.create().update('vora/v1/candidate\0').update(size);
  const nonce = challenge ? hexToBytes(challenge) : undefined;
  const mac = nonce ? hmac.create(sha256, nonce) : undefined;
  const reader = file.stream().getReader();
  let loaded = 0;
  let last = 0;
  for (;;) {
    const block = await reader.read();
    if (block.done) break;
    candidate.update(block.value);
    mac?.update(block.value);
    loaded += block.value.length;
    if (performance.now() - last >= 80 || loaded === file.size) {
      last = performance.now();
      postMessage({ loaded });
    }
  }
  if (loaded !== file.size) throw new Error('Incomplete file');
  const secret = candidate.digest();
  const index = bytesToHex(sha256(secret));
  const proof = mac?.digest();
  const tag = proof && nonce && hmac.create(sha256, secret).update(nonce).update(proof).digest();
  secret.fill(0);
  postMessage({ index, proof: proof && bytesToHex(proof), tag: tag && bytesToHex(tag) });
}

globalThis.onmessage = ({ data }: MessageEvent<{ file: File; nonce?: string }>) => {
  hash(data.file, data.nonce).catch(() => postMessage({ error: true }));
};
