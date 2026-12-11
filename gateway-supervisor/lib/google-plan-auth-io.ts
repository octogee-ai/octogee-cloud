import { readAuthProfileStore, sharedAuthStoreUsable, writeAuthProfileStore } from "./auth-profile-store.js";
import { codexAgentDir, isSafeAgentId, sharedAuthAgentDir } from "./byosub-restore.js";
import type { GooglePlanAuthDeps } from "./google-plan-auth.js";
import { internalFetch } from "./internal-fetch.js";
import { buildGooglePlanAuthProfilesStore } from "./model-credential-materializer.js";

export interface GooglePlanIoConfig {
  openclawDir: string;
  internalServiceKey: string;
  gatewayEdgeBaseUrl?: string;
  log?: (m: string) => void;
}

function stripTrailingSlash(value: string): string {
  let end = value.length;
  while (end > 0 && value[end - 1] === "/") end -= 1;
  return value.slice(0, end);
}

function defaultOctogeeApiBaseUrl(): string {
  const configured = process.env.OCTOGEE_API_URL;
  if (configured) return stripTrailingSlash(configured);
  const ns = process.env.K8S_NAMESPACE ?? "octogee";
  return `http://octogee-api.${ns}.svc.cluster.local:3001`;
}

export function realGooglePlanDeps(cfg: GooglePlanIoConfig): GooglePlanAuthDeps {
  const base = cfg.gatewayEdgeBaseUrl
    ? stripTrailingSlash(cfg.gatewayEdgeBaseUrl)
    : defaultOctogeeApiBaseUrl();
  return {
    now: () => Date.now(),
    log: cfg.log,
    writeAuthProfile: async (agentId: string, credentialJson: string) => {
      if (!isSafeAgentId(agentId)) return;
      const agentDir = (await sharedAuthStoreUsable(cfg.openclawDir))
        ? sharedAuthAgentDir(cfg.openclawDir)
        : codexAgentDir(cfg.openclawDir, agentId);
      const store = await readAuthProfileStore(agentDir);
      const existing =
        store && typeof store === "object" && !Array.isArray(store)
          ? (store as Record<string, unknown>)
          : {};
      const existingProfiles = existing.profiles;
      const next = buildGooglePlanAuthProfilesStore(credentialJson);
      await writeAuthProfileStore(agentDir, {
        ...existing,
        ...next,
        profiles: {
          ...(existingProfiles && typeof existingProfiles === "object" && !Array.isArray(existingProfiles)
            ? (existingProfiles as Record<string, unknown>)
            : {}),
          ...next.profiles,
        },
      });
    },
    postCapture: async (flowId: string, credential: string) => {
      try {
        const r = await internalFetch(
          `${base}/api/model-credentials/subscription/capture`,
          {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ flowId, credential }),
          },
          { internalServiceKey: cfg.internalServiceKey },
        );
        if (!r.ok) {
          const body = (await r.text().catch(() => "")).slice(0, 200);
          return { ok: false, reason: `capture ${r.status} ${body}` };
        }
        return { ok: true };
      } catch (e) {
        return { ok: false, reason: (e as Error).message };
      }
    },
  };
}
