import { Worker } from 'node:worker_threads';

// Exercise the shipped Worker bundle, including its File stream and binary encoding.
globalThis.Worker = class {
  constructor(url) {
    this.worker = new Worker(new URL('./worker-host.mjs', import.meta.url), { workerData: url.href });
    this.worker.on('message', data => this.onmessage({ data }));
    this.worker.on('error', error => this.onerror(error));
  }
  postMessage(data) { this.worker.postMessage(data); }
  terminate() { this.worker.terminate(); }
};
