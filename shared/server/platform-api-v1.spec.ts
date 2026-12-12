import { describe, expect, it } from "vitest";
import { isPlatformResponse, platformApiV1, platformRequest } from "./platform-api-v1.js";

describe("product service protocol v1", () => {
  it("covers distinct operations and rejects malformed success bodies on every JSON route", () => {
    const registered = new Set<string>();
    for (const [name, route] of Object.entries(platformApiV1)) {
      const key = route.method + " " + route.path;
      expect(registered.has(key), key).toBe(false);
      registered.add(key);
      for (const invalid of [null, [], false, 123, "ok"]) {
        expect(route.check(invalid), name).toBe(false);
      }
      expect(route.check(undefined), name).toBe(route.method === "DELETE");
    }
  });

  it("encodes individual identifiers without changing the route or its target", () => {
    expect(platformRequest("getUser", { uid: "u/1" })).toEqual({
      method: "GET", path: "/internal/platform/users/u%2F1", target: "platform",
    });
    expect(platformRequest("getFundedBudget", { ownerUid: "owner", ledgerKey: "a?b/c" })).toEqual({
      method: "GET", path: "/v1/owners/owner/funded-budgets/a%3Fb%2Fc", target: "llmBroker",
    });
  });

  it("checks nested rows and discriminants and tolerates additive fields", () => {
    expect(isPlatformResponse("batchGetUsers", { users: { alice: { uid: "alice" } } })).toBe(false);
    expect(isPlatformResponse("listWorkspaceProjects", { items: [null] })).toBe(false);
    expect(isPlatformResponse("getSecret", { kind: "connector", secretId: "github" })).toBe(false);
    expect(isPlatformResponse("getSizingProfile", { isolation: "shared" })).toBe(true);
    expect(isPlatformResponse("getSizingProfile", { isolation: "isolated" })).toBe(false);
    expect(isPlatformResponse("registerScheduledJob", { registered: true })).toBe(false);
    expect(isPlatformResponse("registerScheduledJob", { registered: false, reason: "inactive", retry: false })).toBe(true);
    expect(isPlatformResponse("getOwnerBalance", { ownerUid: "alice", balanceUsd: "10" })).toBe(false);
    expect(isPlatformResponse("getOwnerBalance", { ownerUid: "alice", balanceUsd: 10, currency: "USD" })).toBe(true);
  });
});
