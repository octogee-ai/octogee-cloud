// Run with Bun from a trusted OpenClaw checkout with 0006 applied.
// Test both the pinned fork's native clock and the release Bun's Linux clock.
import assert from "node:assert/strict";
import { once } from "node:events";
import { resolve } from "node:path";
import { isMainThread, parentPort, Worker } from "node:worker_threads";

let wall = 10_000;
Date.now = () => wall;
const { readProcessClockNs, readProcessTimeMs } = await import(resolve("src/infra/process-clock.ts"));
const sample = () => ({ ns: readProcessClockNs(), ms: readProcessTimeMs() });

if (isMainThread) {
  const workers = [new Worker(new URL(import.meta.url)), new Worker(new URL(import.meta.url))];
  try {
    let before = sample();
    for (let i = 0; i < 64; i++) {
      if (i === 32) wall -= 5_000;
      const worker = workers[i % workers.length];
      const reply = once(worker, "message", { signal: AbortSignal.timeout(10_000) });
      worker.postMessage(wall);
      const [observed] = await reply;
      const after = sample();
      assert.ok(before.ns <= observed.ns && observed.ns <= after.ns, "checkpoint outside owner interval");
      assert.ok(before.ms <= observed.ms && observed.ms <= after.ms, "worker time outside owner interval");
      before = after;
    }
    console.log("64 ordered checkpoints across two workers and a five-second wall-clock rollback");
  } finally {
    await Promise.all(workers.map(worker => worker.terminate()));
  }
} else {
  parentPort.on("message", stamp => {
    wall = stamp;
    parentPort.postMessage(sample());
  });
}
