import { parentPort, workerData } from 'node:worker_threads';

globalThis.postMessage = message => parentPort.postMessage(message);
await import(workerData);
parentPort.on('message', data => globalThis.onmessage({ data }));
