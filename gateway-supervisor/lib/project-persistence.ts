import { readFile } from "node:fs/promises";
import { isValidUsername } from "@octogee/shared/types/identity";
import { userClaimSlug } from "@octogee/shared/server/user-claim";

interface PersistenceClientDeps {
  env: NodeJS.ProcessEnv;
  fetch: typeof fetch;
  readToken: (path: string) => Promise<string>;
}
const defaults: PersistenceClientDeps = {
  env: process.env, fetch, readToken: path => readFile(path, "utf8"),
};

export async function persistUserProjects(slug: string, deps: PersistenceClientDeps = defaults): Promise<void> {
  if (!isValidUsername(slug) || userClaimSlug(deps.env) !== slug) throw new Error("project flush requires this user's slug");
  return persistUserFiles(slug, deps);
}

export async function persistSharedUserFiles(slug: string, deps: PersistenceClientDeps = defaults): Promise<void> {
  if (deps.env.GATEWAY_CLASS !== "shared" || !isValidUsername(slug)) throw new Error("Shared checkpoint requires its gateway identity and user slug");
  return persistUserFiles(slug, deps);
}

export async function autosaveSharedUserFiles(slug: string, deps: PersistenceClientDeps = defaults): Promise<void> {
  if (deps.env.GATEWAY_CLASS !== "shared" || !isValidUsername(slug)) throw new Error("Shared autosave requires its gateway identity and user slug");
  return persistUserFiles(slug, deps, "autosave");
}

export async function checkpointBuilderWorkspace(slug: string, deps: PersistenceClientDeps = defaults): Promise<void> {
  if (!isValidUsername(slug) || userClaimSlug(deps.env) !== slug) throw new Error("workspace checkpoint requires this user's slug");
  return persistUserFiles(slug, deps, "checkpoint");
}

export async function sharedPersistenceIdle(slug: string, deps: PersistenceClientDeps = defaults): Promise<boolean> {
  if (deps.env.GATEWAY_CLASS !== "shared" || !isValidUsername(slug)) return false;
  try {
    const response = await requestPersistence(slug, deps, "idle");
    return response.ok && (await response.json() as { idle?: unknown }).idle === true;
  } catch {
    // Missing or incompatible edge, failed authentication or timeout. Require the ordinary full flush.
    return false;
  }
}

type SaveMode = "flush" | "checkpoint" | "autosave";

async function requestPersistence(slug: string, deps: PersistenceClientDeps, mode: SaveMode | "idle"): Promise<Response> {
  const token = (await deps.readToken(deps.env.OCTOGEE_API_SA_TOKEN_PATH || "/var/run/secrets/octogee-gateway-broker/token")).trim();
  if (!token) throw new Error("project flush has no gateway credential");
  const route = mode === "autosave" ? "flush" : mode;
  return deps.fetch(`${(deps.env.GATEWAY_EDGE_INTERNAL_URL || "http://127.0.0.1:3001").replace(/\/$/u, "")}/internal/projects/${route}`, {
    method: "POST", headers: { "content-type": "application/json", "x-k8s-sa-token": token },
    body: JSON.stringify(mode === "autosave" ? { slug, autosave: true } : { slug }), signal: AbortSignal.timeout(mode === "idle" ? 5_000 : 10 * 60_000),
  });
}

async function persistUserFiles(slug: string, deps: PersistenceClientDeps, mode: SaveMode = "flush"): Promise<void> {
  const response = await requestPersistence(slug, deps, mode);
  if (!response.ok) {
    if (mode === "checkpoint") throw new Error("Workspace checkpoint could not be verified. Save pending workspace changes before retrying.");
    throw new Error(`project remote save failed: HTTP ${response.status}; retain local work`);
  }
  checkPersistenceReceipt(await response.json(), mode);
}

function checkPersistenceReceipt(result: {
  projects?: unknown; workspaceCheckpoint?: unknown; deferred?: unknown;
}, mode: SaveMode): void {
  // A background tick can defer to the next roster read. Never acknowledge a deferred explicit flush.
  if (mode === "autosave" && result.deferred === true && result.projects === 0) return;
  if (result.deferred !== undefined || !Number.isSafeInteger(result.projects) || Number(result.projects) < 0 ||
      (mode === "checkpoint" && result.workspaceCheckpoint !== true)) {
    throw new Error("project remote save acknowledgement is invalid");
  }
}

// Broker assignment can predate the replacement pod's handoff and local checkouts.
// Explicit migration and shutdown flushes still require a verified save.
export async function persistAssignedSharedUsers(deps: {
  released: () => Promise<boolean>;
  mounted: (slug: string) => boolean;
  readUsers: () => Promise<readonly { slug: string }[]>;
  persist: (slug: string) => Promise<void>;
  log: (message: string) => void;
}): Promise<void> {
  const released = async () => {
    if (await deps.released()) return true;
    deps.log("[project-autosave] deferred until handoff is released for this pod");
    return false;
  };
  if (!await released()) return;
  let deferred = 0;
  for (const user of await deps.readUsers()) {
    if (!await released()) return;
    if (!deps.mounted(user.slug)) {
      deferred++;
      continue;
    }
    try { await deps.persist(user.slug); }
    catch (error) { deps.log(`[project-autosave:${user.slug}] ${String(error)}; local work retained`); }
  }
  if (deferred) deps.log(`[project-autosave] deferred ${deferred} assigned saves pending local mount`);
}

export function startProjectAutosave(deps: {
  save: () => Promise<void>;
  log: (message: string) => void;
  startImmediately?: boolean;
}, intervalMs = 30_000) {
  let closed = false;
  let pending = false;
  let running = false;
  async function saveOnce() {
    if (closed) return;
    pending = true;
    if (running) return;
    running = true;
    try {
      while (pending && !closed) {
        pending = false;
        try { await deps.save(); }
        catch (error) { deps.log(`[project-autosave] ${String(error)}; local work retained`); }
      }
    } finally {
      running = false;
    }
  }
  const timer = setInterval(saveOnce, intervalMs);
  timer.unref();
  if (deps.startImmediately) void saveOnce();
  return {
    wake: () => { void saveOnce(); },
    close: () => { closed = true; clearInterval(timer); },
  };
}
