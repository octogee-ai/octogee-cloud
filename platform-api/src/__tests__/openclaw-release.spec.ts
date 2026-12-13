import express, { type RequestHandler } from "express";
import { describe, expect, it, vi } from "vitest";
import { dispatch } from "./in-process-http.js";
import {
  createOpenClawReleaseRoutes,
  openClawVersionFromImageTag,
  type OpenClawReleaseStore,
} from "../routes/openclaw-release.js";

const DIGEST = `sha256:${"a".repeat(64)}`;
const NOV_12 = Date.UTC(2026, 10, 12, 9, 30);
const NOV_20 = Date.UTC(2026, 10, 20, 16, 0);
const NOV_25 = Date.UTC(2026, 10, 25, 18, 4);

interface GatewayFixture {
  gatewayId: string;
  gatewayClass: "shared" | "isolated";
  desiredStatus?: string;
  liveRelease: number | null;
  releases: Record<number, { imageTag: string; createdAt: number }>;
}

function storeWith(input: {
  platformImageTag?: string | null;
  gateways?: GatewayFixture[];
  users?: Record<string, string | null>;
}): OpenClawReleaseStore {
  const gateways = new Map((input.gateways ?? []).map((gateway) => [gateway.gatewayId, gateway]));
  const root = (gateway: GatewayFixture) => ({
    gatewayId: gateway.gatewayId,
    gatewayClass: gateway.gatewayClass,
    desiredStatus: gateway.desiredStatus ?? "running",
    liveRelease: gateway.liveRelease,
  });
  return {
    users: {
      records: {
        get: async (uid: string) => {
          const gatewayId = input.users?.[uid];
          if (gatewayId === undefined) return null;
          return { uid, gateway: gatewayId === null ? null : { gatewayId } } as never;
        },
      },
    },
    gateways: {
      roots: {
        get: async (gatewayId: string) => {
          const gateway = gateways.get(gatewayId);
          return gateway ? (root(gateway) as never) : null;
        },
        list: async (filter?: { gatewayClass?: string }) =>
          [...gateways.values()]
            .filter((gateway) => !filter?.gatewayClass || gateway.gatewayClass === filter.gatewayClass)
            .map((gateway) => root(gateway) as never),
      },
      releases: {
        get: async (gatewayId: string, release: number) => {
          const stored = gateways.get(gatewayId)?.releases[release];
          if (!stored) return null;
          return {
            gatewayId,
            release,
            createdAt: stored.createdAt,
            payload: { imageRepository: "registry/octogee-gateway", imageTag: stored.imageTag },
          } as never;
        },
      },
    },
    controllerState: {
      platformRelease: {
        get: async () =>
          input.platformImageTag ? ({ imageTag: input.platformImageTag } as never) : null,
      },
    },
  };
}

const signedIn = (uid: string): RequestHandler => (req, _res, next) => {
  req.uid = uid;
  next();
};

function appWith(store: OpenClawReleaseStore, uid = "alice") {
  const log = vi.fn();
  const app = express();
  app.use("/api/openclaw-release", createOpenClawReleaseRoutes({ store, authenticate: signedIn(uid), log }));
  return { app, log };
}

describe("openClawVersionFromImageTag", () => {
  it("reads the OpenClaw version from a digest-pinned build tag", () => {
    expect(openClawVersionFromImageTag(`a0ce842-oc2026.11.10@${DIGEST}`)).toBe("2026.11.10");
    expect(openClawVersionFromImageTag("a0ce842-oc2026.11.10-beta.1")).toBe("2026.11.10-beta.1");
  });

  it("has no version for a tag that does not name OpenClaw", () => {
    expect(openClawVersionFromImageTag(`a0ce842@${DIGEST}`)).toBeNull();
    expect(openClawVersionFromImageTag("latest")).toBeNull();
  });
});

describe("GET /api/openclaw-release", () => {
  it("states the platform's OpenClaw version and when the shared pool first moved to that build", async () => {
    const current = `a0ce842-oc2026.11.10@${DIGEST}`;
    const { app } = appWith(storeWith({
      platformImageTag: current,
      gateways: [
        { gatewayId: "shared-new", gatewayClass: "shared", liveRelease: 1, releases: { 1: { imageTag: current, createdAt: NOV_25 } } },
        { gatewayId: "shared-old", gatewayClass: "shared", liveRelease: 4, releases: { 4: { imageTag: current, createdAt: NOV_20 } } },
        { gatewayId: "shared-lagging", gatewayClass: "shared", liveRelease: 2, releases: { 2: { imageTag: `9999999-oc2026.11.1@${DIGEST}`, createdAt: NOV_12 } } },
        { gatewayId: "alice-builder", gatewayClass: "isolated", liveRelease: 1, releases: { 1: { imageTag: current, createdAt: NOV_12 } } },
      ],
    }));

    const response = await dispatch(app, { method: "GET", path: "/api/openclaw-release" });

    expect(response.status).toBe(200);
    expect(response.headers["cache-control"]).toBe("public, max-age=300");
    expect(response.body).toEqual({
      schemaVersion: 1,
      openclaw: { version: "2026.11.10", updatedAt: new Date(NOV_20).toISOString() },
    });
  });

  it("uses the serving pool after the environment advances beyond bootstrap", async () => {
    const { app } = appWith(storeWith({
      platformImageTag: "bbbbbbb-oc2026.11.1",
      gateways: [
        { gatewayId: "shared-a", gatewayClass: "shared", liveRelease: 1, releases: { 1: { imageTag: "aaaaaaa-oc2026.12.10", createdAt: NOV_25 } } },
        { gatewayId: "shared-b", gatewayClass: "shared", liveRelease: 3, releases: { 3: { imageTag: "aaaaaaa-oc2026.12.10", createdAt: NOV_20 } } },
        { gatewayId: "old", gatewayClass: "shared", desiredStatus: "retired", liveRelease: 2, releases: { 2: { imageTag: "bbbbbbb-oc2026.11.1", createdAt: NOV_12 } } },
      ],
    }));
    const response = await dispatch(app, { method: "GET", path: "/api/openclaw-release" });
    expect(response.status).toBe(200);
    expect(response.body).toEqual({ schemaVersion: 1, openclaw: { version: "2026.12.10", updatedAt: new Date(NOV_20).toISOString() } });
  });

  it("withholds the stamp when a running gateway references a missing release", async () => {
    const { app, log } = appWith(storeWith({
      gateways: [
        { gatewayId: "a", gatewayClass: "shared", liveRelease: 1, releases: { 1: { imageTag: "aaaaaaa-oc2026.12.10", createdAt: NOV_20 } } },
        { gatewayId: "b", gatewayClass: "shared", liveRelease: 2, releases: {} },
      ],
    }));
    expect((await dispatch(app, { method: "GET", path: "/api/openclaw-release" })).status).toBe(503);
    expect(log).toHaveBeenCalledWith("OpenClaw release stamp unavailable", { reason: "missing-live-release" });
  });

  it("does not guess between two different serving builds during rollout", async () => {
    const current = `a0ce842-oc2026.11.10@${DIGEST}`;
    const { app, log } = appWith(storeWith({
      platformImageTag: current,
      gateways: [
        { gatewayId: "shared-old", gatewayClass: "shared", liveRelease: 2, releases: { 2: { imageTag: `9999999-oc2026.11.1@${DIGEST}`, createdAt: NOV_12 } } },
        { gatewayId: "other", gatewayClass: "shared", liveRelease: 1, releases: { 1: { imageTag: "bbbbbbb-oc2026.11.2", createdAt: NOV_20 } } },
        { gatewayId: "shared-paused", gatewayClass: "shared", desiredStatus: "paused", liveRelease: 1, releases: { 1: { imageTag: current, createdAt: NOV_12 } } },
      ],
    }));

    const response = await dispatch(app, { method: "GET", path: "/api/openclaw-release" });

    expect(response.status).toBe(503);
    expect(response.headers["cache-control"]).toBe("no-store");
    expect(response.body).toEqual({ error: "openclaw_release_unavailable" });
    expect(log).toHaveBeenCalledWith("OpenClaw release stamp unavailable", { reason: "no-shared-gateway-serving-platform-release" });
  });

  it("answers unavailable when the platform build does not name an OpenClaw version", async () => {
    const { app, log } = appWith(storeWith({ platformImageTag: `a0ce842@${DIGEST}` }));

    const response = await dispatch(app, { method: "GET", path: "/api/openclaw-release" });

    expect(response.status).toBe(503);
    expect(log).toHaveBeenCalledWith("OpenClaw release stamp unavailable", { reason: "platform-release-has-no-openclaw-version" });
  });

  it("answers unavailable when the platform has not recorded a release", async () => {
    const { app, log } = appWith(storeWith({ platformImageTag: null }));

    const response = await dispatch(app, { method: "GET", path: "/api/openclaw-release" });

    expect(response.status).toBe(503);
    expect(log).toHaveBeenCalledWith("OpenClaw release stamp unavailable", { reason: "no-platform-release" });
  });
});

describe("GET /api/openclaw-release/me", () => {
  it("states the OpenClaw version of the gateway serving the user and when it moved to that build", async () => {
    const { app } = appWith(storeWith({
      users: { alice: "alice-builder" },
      gateways: [{
        gatewayId: "alice-builder",
        gatewayClass: "isolated",
        liveRelease: 3,
        releases: {
          2: { imageTag: `9999999-oc2026.11.1@${DIGEST}`, createdAt: NOV_12 },
          3: { imageTag: `a0ce842-oc2026.11.10@${DIGEST}`, createdAt: NOV_25 },
        },
      }],
    }));

    const response = await dispatch(app, { method: "GET", path: "/api/openclaw-release/me" });

    expect(response.status).toBe(200);
    expect(response.headers["cache-control"]).toBe("private, no-store");
    expect(response.body).toEqual({
      openclaw: { version: "2026.11.10", updatedAt: new Date(NOV_25).toISOString() },
    });
  });

  it("has no stamp for a user who is not on a gateway yet", async () => {
    const { app, log } = appWith(storeWith({ users: { alice: null } }));

    const response = await dispatch(app, { method: "GET", path: "/api/openclaw-release/me" });

    expect(response.status).toBe(200);
    expect(response.body).toEqual({ openclaw: null });
    expect(log).not.toHaveBeenCalled();
  });

  it("has no stamp while the user's gateway has not gone live", async () => {
    const { app } = appWith(storeWith({
      users: { alice: "shared-1" },
      gateways: [{ gatewayId: "shared-1", gatewayClass: "shared", liveRelease: null, releases: {} }],
    }));

    const response = await dispatch(app, { method: "GET", path: "/api/openclaw-release/me" });

    expect(response.status).toBe(200);
    expect(response.body).toEqual({ openclaw: null });
  });

  it("logs and has no stamp when the live release names no OpenClaw version", async () => {
    const { app, log } = appWith(storeWith({
      users: { alice: "shared-1" },
      gateways: [{ gatewayId: "shared-1", gatewayClass: "shared", liveRelease: 1, releases: { 1: { imageTag: `a0ce842@${DIGEST}`, createdAt: NOV_25 } } }],
    }));

    const response = await dispatch(app, { method: "GET", path: "/api/openclaw-release/me" });

    expect(response.status).toBe(200);
    expect(response.body).toEqual({ openclaw: null });
    expect(log).toHaveBeenCalledWith("OpenClaw release stamp unavailable", {
      reason: "live-release-has-no-openclaw-version",
      gatewayId: "shared-1",
      release: 1,
    });
  });

  it("requires a signed-in user", async () => {
    const app = express();
    const deny: RequestHandler = (_req, res) => {
      res.status(401).json({ error: "unauthorized" });
    };
    app.use("/api/openclaw-release", createOpenClawReleaseRoutes({ store: storeWith({}), authenticate: deny, log: vi.fn() }));

    const response = await dispatch(app, { method: "GET", path: "/api/openclaw-release/me" });
    expect(response.status).toBe(401);
  });
});
