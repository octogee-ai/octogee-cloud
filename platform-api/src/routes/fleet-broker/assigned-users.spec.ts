import express from "express";
import { describe, expect, it, vi } from "vitest";
import { gatewayRoot } from "@octogee/core-testing/admin-dry-run-app";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { logger } from "@octogee/core/http/logging";
import { installDefaultUserEntitlements } from "@octogee/shared/types/user-entitlements";
import { NO_BROKER_RECORDS, type BrokerRecords } from "../../lib/broker-records.js";
import type { BoundTenant } from "../../lib/sa-to-tenant.js";
import { createFleetBrokerRoutes } from "./index.js";

installDefaultUserEntitlements();

const GATEWAY_ID = "shared-blue";

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((res) => {
    resolve = res;
  });
  return { promise, resolve };
}

function flushMicrotasks(): Promise<void> {
  return new Promise((resolve) => {
    setTimeout(resolve, 0);
  });
}

function invokeRouter(
  router: express.Router,
  path: string,
  body: Record<string, unknown>,
): Promise<{ status: number; body: unknown }> {
  return new Promise((resolve, reject) => {
    const req = {
      method: "POST",
      url: path,
      originalUrl: `/internal/fleet${path}`,
      headers: {},
      body,
      boundTenant: { kind: "gateway", gatewayId: GATEWAY_ID } as BoundTenant,
    } as unknown as express.Request;
    let statusCode = 200;
    const res = {
      status(code: number) {
        statusCode = code;
        return this;
      },
      json(payload: unknown) {
        resolve({ status: statusCode, body: payload });
        return this;
      },
      end() {
        resolve({ status: statusCode, body: undefined });
        return this;
      },
    } as unknown as express.Response;
    (router as unknown as (req: express.Request, res: express.Response, next: (err?: unknown) => void) => void)(
      req,
      res,
      (err?: unknown) => {
        if (err) reject(err);
        else reject(new Error(`Route did not handle ${path}`));
      },
    );
  });
}

describe("POST /internal/fleet/assigned-users", () => {
  it("fetches model dials and gateway root concurrently", async () => {
    const store = createDocumentFixtureStore({
      [`gateways/${GATEWAY_ID}`]: gatewayRoot(GATEWAY_ID, { liveRelease: 1 }),
    });
    const originalPlatformGet = store.config.platform.get.bind(store.config.platform);
    const originalGatewayGet = store.gateways.roots.get.bind(store.gateways.roots);

    const platformGates: Array<ReturnType<typeof deferred<null>>> = [];
    const gatewayGate = deferred<Awaited<ReturnType<typeof originalGatewayGet>>>();
    let gatewayStarted = false;

    let gatewayCalls = 0;

    store.config.platform.get = ((key) => {
      const gate = deferred<null>();
      platformGates.push(gate);
      return originalPlatformGet(key).then(() => gate.promise);
    }) as typeof store.config.platform.get;
    store.gateways.roots.get = async (id) => {
      const result = await originalGatewayGet(id);
      gatewayCalls += 1;
      if (id === GATEWAY_ID && gatewayCalls > 1) {
        gatewayStarted = true;
        return gatewayGate.promise.then(() => result);
      }
      return result;
    };

    const router = createFleetBrokerRoutes({ store, provisioningService: null });
    const responsePromise = invokeRouter(router, "/assigned-users", {});
    await flushMicrotasks();

    expect(platformGates).toHaveLength(2);
    expect(gatewayStarted).toBe(true);

    gatewayGate.resolve(null);
    for (const gate of platformGates) gate.resolve(null);

    const response = await responsePromise;
    expect(response.status).toBe(200);
    expect(response.body).toEqual({ users: [] });
  });

  it("loads assigned users concurrently with bounded concurrency, preserves order, and warns on missing accounts", async () => {
    const userSpecs = Array.from({ length: 10 }, (_, i) => {
      const num = String(i + 1).padStart(2, "0");
      return { uid: `uid-u${num}`, slug: `user${num}` };
    });
    const seed: Record<string, Record<string, unknown>> = {
      [`gateways/${GATEWAY_ID}`]: gatewayRoot(GATEWAY_ID, { liveRelease: 1 }),
      "users/uid-unnamed": {
        provisioning: {
          status: "complete",
          openclaw: { gatewayId: GATEWAY_ID, status: "complete", agentIds: [] },
        },
      },
    };
    for (const { uid, slug } of userSpecs) {
      seed[`users/${uid}`] = {
        username: slug,
        provisioning: {
          status: "complete",
          openclaw: {
            gatewayId: GATEWAY_ID,
            slug,
            status: "complete",
            agentIds: [`octogee-${slug}-coach`],
          },
        },
      };
    }
    const store = createDocumentFixtureStore(seed);
    const missingAccountUids = new Set(["uid-u02", "uid-u05"]);

    const gates = new Map<string, ReturnType<typeof deferred<Record<string, unknown> | undefined>>>();
    const started: string[] = [];
    let inFlight = 0;
    let maxInFlight = 0;

    const records: BrokerRecords = {
      ...NO_BROKER_RECORDS,
      userDocuments: {
        ...NO_BROKER_RECORDS.userDocuments,
        accounts: async (uids) => {
          const map = new Map<string, Record<string, unknown>>();
          for (const uid of uids) {
            if (!missingAccountUids.has(uid)) {
              map.set(uid, { username: uid, displayName: `Display ${uid}` });
            }
          }
          return map;
        },
        agent: async (uid) => {
          const gate = deferred<Record<string, unknown> | undefined>();
          gates.set(uid, gate);
          started.push(uid);
          inFlight += 1;
          maxInFlight = Math.max(maxInFlight, inFlight);
          try {
            return await gate.promise;
          } finally {
            inFlight -= 1;
          }
        },
      },
    };

    const warnSpy = vi.spyOn(logger, "warn").mockImplementation(() => {});
    try {
      const router = createFleetBrokerRoutes({ store, records, provisioningService: null });
      const responsePromise = invokeRouter(router, "/assigned-users", { completeOnly: true });
      await flushMicrotasks();

      expect(started).toHaveLength(8);
      expect(maxInFlight).toBe(8);

      for (const uid of [...started].reverse()) {
        gates.get(uid)!.resolve({ name: `Agent ${uid}` });
      }
      await flushMicrotasks();

      expect(started).toHaveLength(10);
      for (const uid of started.slice(8)) {
        gates.get(uid)!.resolve({ name: `Agent ${uid}` });
      }

      const response = await responsePromise;
      expect(response.status).toBe(200);
      const users = (response.body as { users: Array<{ uid: string; ownerName: string }> }).users;
      const expectedOrder = (await store.users.records.listByGateway(GATEWAY_ID, { openclawStatus: "complete" }))
        .filter((record) => record.slug)
        .map((record) => record.uid);
      expect(users.map((u) => u.uid)).toEqual(expectedOrder);
      expect(users.find((u) => u.uid === "uid-u02")?.ownerName).toBe("user02");
      expect(users.find((u) => u.uid === "uid-u01")?.ownerName).toBe("Display uid-u01");
      expect(maxInFlight).toBe(8);

      const missingWarnings = warnSpy.mock.calls.filter(
        ([message]) => message === "[fleet-broker] assigned user account document missing; falling back to empty account metadata",
      );
      expect(missingWarnings.map(([, meta]) => (meta as { uid: string }).uid).sort()).toEqual([
        "uid-u02",
        "uid-u05",
      ]);
      for (const [, meta] of missingWarnings) {
        expect(meta).toMatchObject({ gatewayId: GATEWAY_ID });
      }
    } finally {
      warnSpy.mockRestore();
    }
  });
});
