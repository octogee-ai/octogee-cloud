import { rmSync } from "node:fs";
import { homedir } from "node:os";
import { sharedAuthStoreUsable, SHARED_MAIN_AGENT_ID } from "@octogee/core/auth-profile-store";
import {
  claudeCliNativeCredentialsPath,
  codexAgentDir,
  removeStaleCodexAuthJson,
  removeSubscriptionProfiles,
  restoreByosubCredentials,
  sharedAuthAgentDir,
  type ByosubProvider,
} from "@octogee/core/byosub-restore";
import { ISOLATED_CODEX_APP_SERVER } from "@octogee/core/byot-sync";
import { applyOauthRuntimeModelAllowlist } from "@octogee/core/byot-sync-runtime";

export interface ProfileUpdate {
  action: "reconcile";
  agentId: string;
  agentIds: string[];
  credentials: Array<{ provider: ByosubProvider; secretName: string; credential: string }>;
  disconnected: ByosubProvider[];
}

function isExpiredClaudeSsoCredential(raw: string, nowMs: number): boolean {
  const trimmed = raw.trim();
  if (!trimmed.startsWith("{")) return false;
  try {
    const parsed = JSON.parse(trimmed) as { claudeAiOauth?: { expiresAt?: unknown } };
    const expiresAt = parsed?.claudeAiOauth?.expiresAt;
    return typeof expiresAt === "number" && Number.isFinite(expiresAt) && expiresAt > 0 && Math.floor(expiresAt) <= nowMs;
  } catch {
    return false;
  }
}

// Adapter to the OpenClaw auth store, including its SQLite and Postgres owners.
// Go resolves the local claim, authorization, roster and broker response.
export async function updateOpenClawProfiles(openclawDir: string, input: ProfileUpdate, home = homedir(), nowMs = Date.now()) {
  const shared = await sharedAuthStoreUsable(openclawDir);
  const expired: ByosubProvider[] = [];
  const activeCredentials = input.credentials.filter(({ provider, credential }) => {
    if (provider === "anthropic" && isExpiredClaudeSsoCredential(credential, nowMs)) {
      expired.push(provider);
      return false;
    }
    return true;
  });
  const disconnected = Array.from(new Set<ByosubProvider>([...input.disconnected, ...expired]));
  const providers = activeCredentials.map(({ provider }) => provider);
  const result = await restoreByosubCredentials({
    plan: activeCredentials.map(({ provider, secretName }) => ({
      provider, secretName, openclawDir, agentId: shared ? SHARED_MAIN_AGENT_ID : input.agentId,
    })),
    fetchSecret: async (name) => {
      const entry = activeCredentials.find(item => item.secretName === name);
      if (!entry) throw new Error("missing profile input");
      return entry.credential;
    },
    claudeCliNativeHomeDir: home,
  });
  if (result.failed) throw new Error("profile restoration failed");
  let removed = shared && await removeSubscriptionProfiles(sharedAuthAgentDir(openclawDir), disconnected);
  for (const agentId of input.agentIds) {
    const dir = codexAgentDir(openclawDir, agentId);
    if (await removeSubscriptionProfiles(dir, disconnected)) removed = true;
    if (shared && providers.length) await removeSubscriptionProfiles(dir, providers);
    if (shared || disconnected.includes("openai")) removeStaleCodexAuthJson(openclawDir, agentId);
  }
  if (removed && disconnected.includes("anthropic")) {
    rmSync(claudeCliNativeCredentialsPath(home), { force: true });
  }
  if (!providers.length) return { ready: true, expired };
  const patch = await applyOauthRuntimeModelAllowlist(providers, ISOLATED_CODEX_APP_SERVER, { logFn: () => {} });
  return { ready: patch.patched, restartRequired: patch.restartRequired, expired };
}
