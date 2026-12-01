export interface OperationQueueDrainDeps {
  log: (msg: string) => void;
  intervalMs: number;
  drainOnce: () => Promise<void>;
}

export const OPERATION_QUEUE_DRAIN_MS_DEFAULT = 5_000;

export function startOperationQueueDrainLoop(deps: OperationQueueDrainDeps): () => void {
  let stopped = false;
  const timer = setInterval(() => {
    if (stopped) return;
    deps.drainOnce().catch((err) => {
      deps.log(
        `[glm-controller] ⚠ operation queue drain failed: ${err instanceof Error ? err.message : String(err)}`,
      );
    });
  }, deps.intervalMs);
  return () => {
    stopped = true;
    clearInterval(timer);
  };
}
