export interface OperationQueueDrainDeps {
  log: (msg: string) => void;
  intervalMs: number;
  signal?: AbortSignal;
  drainOnce: () => Promise<void>;
}

export const OPERATION_QUEUE_DRAIN_MS_DEFAULT = 5_000;

export function startOperationQueueDrainLoop(deps: OperationQueueDrainDeps): () => void {
  const signal = deps.signal;
  let stopped = signal?.aborted ?? false;
  const timer = setInterval(() => {
    if (stopped || signal?.aborted) return;
    deps.drainOnce().catch((err) => {
      deps.log(
        `[glm-controller] ⚠ operation queue drain failed: ${err instanceof Error ? err.message : String(err)}`,
      );
    });
  }, deps.intervalMs);
  const stop = () => {
    if (stopped) return;
    stopped = true;
    clearInterval(timer);
    signal?.removeEventListener("abort", stop);
  };
  if (stopped) clearInterval(timer);
  else signal?.addEventListener("abort", stop, { once: true });
  return stop;
}
