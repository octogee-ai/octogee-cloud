import { Router, type RequestHandler } from "express";
import type { PlatformStateRepositories } from "@octogee/core/platform-state";

type Repositories = PlatformStateRepositories;

export interface OpenClawReleaseStore {
  readonly users: { readonly records: Pick<Repositories["users"]["records"], "get"> };
  readonly gateways: {
    readonly roots: Pick<Repositories["gateways"]["roots"], "get" | "list">;
    readonly releases: Pick<Repositories["gateways"]["releases"], "get">;
  };
  readonly controllerState: {
    readonly platformRelease: Pick<Repositories["controllerState"]["platformRelease"], "get">;
  };
}

interface OpenClawReleaseStamp {
  version: string;
  updatedAt: string;
}

interface PlatformOpenClawReleaseResponse {
  schemaVersion: 1;
  openclaw: OpenClawReleaseStamp;
}

interface UserOpenClawReleaseResponse {
  openclaw: OpenClawReleaseStamp | null;
}

type Log = (message: string, fields: Record<string, unknown>) => void;

const UNAVAILABLE = "OpenClaw release stamp unavailable";
const BUILD_TAG = /^[0-9a-f]{7,40}-oc([a-z0-9][a-z0-9.-]*)$/u;

export function openClawVersionFromImageTag(imageTag: string): string | null {
  const [reference] = imageTag.split("@", 1);
  return BUILD_TAG.exec(reference ?? "")?.[1] ?? null;
}

type PlatformStamp =
  | { kind: "stamp"; stamp: OpenClawReleaseStamp }
  | { kind: "unavailable"; reason: string };

async function platformStamp(store: OpenClawReleaseStore): Promise<PlatformStamp> {
  const shared = await store.gateways.roots.list({ gatewayClass: "shared" });
  const releases = await Promise.all(shared.map(async root => {
    if (root.desiredStatus !== "running" || typeof root.liveRelease !== "number") return undefined;
    return store.gateways.releases.get(root.gatewayId, root.liveRelease);
  }));
  if (releases.includes(null)) return { kind: "unavailable", reason: "missing-live-release" };
  const live = releases.filter(release => release != null);
  const tags = new Set(live.map(release => release.payload.imageTag));
  // The controller bootstrap can outlive multiple environment rollouts. Only use it
  // to identify a serving build when the pool is mixed.
  const imageTag = tags.size === 1 ? live[0]?.payload.imageTag : (await store.controllerState.platformRelease.get())?.imageTag;
  if (!imageTag) return { kind: "unavailable", reason: "no-platform-release" };
  const version = openClawVersionFromImageTag(imageTag);
  if (!version) return { kind: "unavailable", reason: "platform-release-has-no-openclaw-version" };
  const servingSince = live.filter(release => release.payload.imageTag === imageTag).map(release => release.createdAt);
  if (servingSince.length === 0) {
    return { kind: "unavailable", reason: "no-shared-gateway-serving-platform-release" };
  }
  return {
    kind: "stamp",
    stamp: { version, updatedAt: new Date(Math.min(...servingSince)).toISOString() },
  };
}

async function userStamp(store: OpenClawReleaseStore, uid: string, log: Log): Promise<OpenClawReleaseStamp | null> {
  const gatewayId = (await store.users.records.get(uid))?.gateway?.gatewayId;
  if (!gatewayId) return null;
  const root = await store.gateways.roots.get(gatewayId);
  if (!root || typeof root.liveRelease !== "number") return null;
  const release = await store.gateways.releases.get(gatewayId, root.liveRelease);
  if (!release) {
    log(UNAVAILABLE, { reason: "live-release-missing", gatewayId, release: root.liveRelease });
    return null;
  }
  const version = openClawVersionFromImageTag(release.payload.imageTag);
  if (!version) {
    log(UNAVAILABLE, { reason: "live-release-has-no-openclaw-version", gatewayId, release: root.liveRelease });
    return null;
  }
  return { version, updatedAt: new Date(release.createdAt).toISOString() };
}

export function createOpenClawReleaseRoutes(deps: {
  store: OpenClawReleaseStore;
  authenticate: RequestHandler;
  log: Log;
}): Router {
  const router = Router();
  router.get("/", async (_req, res, next) => {
    try {
      const result = await platformStamp(deps.store);
      if (result.kind === "unavailable") {
        deps.log(UNAVAILABLE, { reason: result.reason });
        res.set("Cache-Control", "no-store").status(503).json({ error: "openclaw_release_unavailable" });
        return;
      }
      const body: PlatformOpenClawReleaseResponse = { schemaVersion: 1, openclaw: result.stamp };
      res.set("Cache-Control", "public, max-age=300").json(body);
    } catch (error) {
      next(error);
    }
  });
  router.get("/me", deps.authenticate, async (req, res, next) => {
    try {
      const body: UserOpenClawReleaseResponse = { openclaw: await userStamp(deps.store, req.uid!, deps.log) };
      res.set("Cache-Control", "private, no-store").json(body);
    } catch (error) {
      next(error);
    }
  });
  return router;
}
