const STARTUP_READINESS_TIMEOUT_MS = 2_000;
const MAX_STARTUP_READINESS_BYTES = 2_048;

const READINESS_BOOLEANS = ["ready", "openclawUp", "brokerProfilesSettled", "dashboardBridgeReady", "projectedTokenFresh"] as const;
const READINESS_STATES = {
  runtimeStatus: ["booting", "ready"],
  prelaunchState: ["none", "held", "hydrated", "starting", "serving"],
} as const;

async function readSmallStartupResponse(response: Response): Promise<unknown> {
  const reader = response.body?.getReader();
  if (!reader) return null;
  const chunks: Uint8Array[] = [];
  let bytesRead = 0;
  try {
    for (;;) {
      const { done, value } = await reader.read();
      if (done) return JSON.parse(Buffer.concat(chunks).toString("utf8")) as unknown;
      bytesRead += value.byteLength;
      if (bytesRead > MAX_STARTUP_READINESS_BYTES) return null;
      chunks.push(value);
    }
  } finally {
    void reader.cancel().catch(() => undefined);
  }
}

function allowedStartupReadiness(value: unknown): string[] {
  if (!value || typeof value !== "object" || Array.isArray(value)) return [];
  const response = value as Record<string, unknown>;
  const booleans = READINESS_BOOLEANS.flatMap(key => typeof response[key] === "boolean" ? [`${key}=${response[key]}`] : []);
  const states = Object.entries(READINESS_STATES).flatMap(([key, choices]) =>
    choices.some(choice => choice === response[key]) ? [`${key}=${response[key]}`] : []);
  return [...booleans, ...states];
}

export async function probeRestoreStartupReadiness(baseUrl: string): Promise<string> {
  try {
    const response = await fetch(new URL("/startup-ready", baseUrl), {
      method: "GET", redirect: "error", signal: AbortSignal.timeout(STARTUP_READINESS_TIMEOUT_MS),
    });
    const status = `startup-ready HTTP ${response.status}`;
    if (response.status !== 200 && response.status !== 503) {
      void response.body?.cancel().catch(() => undefined);
      return status;
    }
    const fields = allowedStartupReadiness(await readSmallStartupResponse(response));
    return fields.length ? `${status} ${fields.join(" ")}` : `${status} probe unavailable`;
  } catch {
    return "startup-ready probe unavailable";
  }
}
