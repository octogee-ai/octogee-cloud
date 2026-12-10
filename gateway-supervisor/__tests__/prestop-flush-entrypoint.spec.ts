import { describe, expect, it, vi } from "vitest";
import {
  announcePreStopToSupervisor,
  createPreStopGiteaKeyRelease,
  createPreStopSessionQuiesce,
  createPreStopSystemConfigFlush,
  PRESTOP_SESSION_QUIESCE_TIMEOUT_MS,
  resolvePreStopFlushConfig,
} from "../entrypoints/prestop-flush.js";
import { withUserClaim } from "./helpers/user-claim.js";

describe("prestop-flush announcement to the supervisor", () => {
  it("marks that the flush started", () => {
    const mark = vi.fn();

    announcePreStopToSupervisor(mark);

    expect(mark).toHaveBeenCalledOnce();
  });

  it("goes on with the flush when the mark cannot be written", () => {
    expect(() => announcePreStopToSupervisor(() => {
      throw new Error("read-only file system");
    })).not.toThrow();
  });
});

describe("prestop-flush entrypoint config", () => {
  it("normalizes the local gateway id to default", () => {
    expect(resolvePreStopFlushConfig(
      withUserClaim({}, "alice"),
      { gatewayClass: "standard", gatewayId: "local" },
    )).toEqual({
      gatewayId: "default",
      gatewayClass: "standard",
      builderSlug: "alice",
    });
  });

  it("keeps dedicated gateway ids and leaves the user slug empty when the pod is shared", () => {
    expect(resolvePreStopFlushConfig(
      {},
      { gatewayClass: "dedicated", gatewayId: "gw-alice" },
    )).toEqual({
      gatewayId: "gw-alice",
      gatewayClass: "dedicated",
      builderSlug: "",
    });
  });

  it("requires an accepted durable system config checkpoint", async () => {
    const sync = vi.fn(() => ({
      committed: true,
      pushed: false,
      pending: true,
      errorCode: "push-failed",
    }));
    const flush = createPreStopSystemConfigFlush("alice", () => {}, sync);

    await expect(flush?.()).rejects.toThrow("push-failed");
    expect(sync).toHaveBeenCalledWith("alice", expect.objectContaining({
      durablePolicy: true,
      source: "auto-watch",
    }));
  });

  it("reports the dedicated user's accepted system config commit", async () => {
    const acceptedCommit = "a".repeat(40);
    const sync = vi.fn(() => ({
      committed: true,
      pushed: true,
      pending: false,
      acceptedCommit,
    }));
    const flush = createPreStopSystemConfigFlush("alice", () => {}, sync);

    await expect(flush?.()).resolves.toEqual({ acceptedCommit });
  });

  it("skips system config on shared gateways", () => {
    const sync = vi.fn();

    expect(createPreStopSystemConfigFlush("", () => {}, sync)).toBeUndefined();
    expect(sync).not.toHaveBeenCalled();
  });

  it("quiesces only the dedicated user before its preStop checkpoint", async () => {
    const quiesce = vi.fn(async () => ({ drained: true, runningCount: 0 }));
    const run = createPreStopSessionQuiesce("alice", {
      listUserSlugs: () => ["alice", "bob"],
      quiesce,
    });

    await run();

    expect(quiesce).toHaveBeenCalledTimes(1);
    expect(quiesce).toHaveBeenCalledWith("alice", expect.objectContaining({
      timeoutMs: PRESTOP_SESSION_QUIESCE_TIMEOUT_MS,
    }));
  });

  it("attempts every shared user and fails loud after bounded quiescence", async () => {
    const quiesce = vi.fn(async (slug: string) => slug === "alice"
      ? { drained: false, runningCount: 2 }
      : { drained: true, runningCount: 0 });
    const run = createPreStopSessionQuiesce("", {
      listUserSlugs: () => ["alice", "bob"],
      quiesce,
    });

    await expect(run()).rejects.toThrow(/alice.*2 session/u);
    expect(quiesce).toHaveBeenCalledTimes(2);
  });

  it("builds exact-key cleanup for a retiring tenant-bound pod", async () => {
    const releaseKey = vi.fn(async () => {});
    const release = createPreStopGiteaKeyRelease("alice", {
      readLocalUserPubKey: () => "ssh-ed25519 OLD predecessor",
      releaseKey,
    });

    await release?.();
    expect(releaseKey).toHaveBeenCalledWith("alice", "ssh-ed25519 OLD predecessor");
  });

  it("treats an absent local SSH public key as a clean no-op on Wave 2 HTTP-auth isolated pods", async () => {
    const releaseKey = vi.fn(async () => {});
    const release = createPreStopGiteaKeyRelease("alice", {
      readLocalUserPubKey: () => null,
      listLocalUserPubKeys: () => [],
      releaseKey,
    });
    await expect(release?.()).resolves.toBeUndefined();
    expect(releaseKey).not.toHaveBeenCalled();
  });

  it("releases every exact local user key from a retiring shared gateway", async () => {
    const releaseKey = vi.fn(async () => {});
    const release = createPreStopGiteaKeyRelease("", {
      readLocalUserPubKey: () => null,
      listLocalUserPubKeys: () => [
        { slug: "alice", pubKey: "ssh-ed25519 ALICE predecessor" },
        { slug: "bob", pubKey: "ssh-ed25519 BOB predecessor" },
      ],
      releaseKey,
    });

    await release?.();
    expect(releaseKey.mock.calls).toEqual([
      ["alice", "ssh-ed25519 ALICE predecessor"],
      ["bob", "ssh-ed25519 BOB predecessor"],
    ]);
  });

  it("reports shared-gateway key cleanup failure after attempting every local user", async () => {
    const releaseKey = vi.fn(async (slug: string) => {
      if (slug === "alice") throw new Error("broker unavailable");
    });
    const release = createPreStopGiteaKeyRelease("", {
      readLocalUserPubKey: () => null,
      listLocalUserPubKeys: () => [
        { slug: "alice", pubKey: "ssh-ed25519 ALICE predecessor" },
        { slug: "bob", pubKey: "ssh-ed25519 BOB predecessor" },
      ],
      releaseKey,
    });

    await expect(release?.()).rejects.toThrow(/alice.*broker unavailable/i);
    expect(releaseKey).toHaveBeenCalledTimes(2);
  });
});
