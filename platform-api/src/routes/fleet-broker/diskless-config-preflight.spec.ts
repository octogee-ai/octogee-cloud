import type { Request, Response } from "express";
import type { PlatformStateStore } from "@octogee/core/platform-state";
import { describe, expect, it, vi } from "vitest";
import { readBrokeredDisklessConfigPreflight } from "./diskless-config-preflight.js";

const COMMIT = "a".repeat(40);
const INPUT = { uid: "uid-alice", slug: "alice", migrationId: "mig-spot", fromGatewayId: "builder-alice",
  expectedSystemConfigCommit: COMMIT, claimStartedAt: 10_000,
  targetRelease: { release: 1, payloadHash: "b".repeat(64), openclawSourceSha: "c".repeat(40) } };
const desired = { agents: { entries: {
  "octogee-alice-coach": { name: "Alice", workspace: "/old/host/path", identity: { name: "Alice", emoji: "🐙", theme: "old" } },
  "octogee-other-coach": { name: "Other" },
} }, channels: { mattermost: { botToken: "private" } } };
const mocks = vi.hoisted(() => ({ read: vi.fn(), git: vi.fn(), projects: vi.fn() }));
vi.mock("@octogee/core/fleet-state", () => ({ readDisklessSharedFreshPreflight: mocks.read }));
vi.mock("@octogee/core/git-host/gitea-client", () => ({ giteaApi: mocks.git }));
vi.mock("@octogee/core/user-snapshot-mapping", () => ({ collectStoredProjectAgentStates: mocks.projects }));

async function call(podUid: string) {
  const result = { status: 200, body: undefined as unknown };
  const req = { body: { disklessConfigPreflight: INPUT } } as Request;
  const res = { status: (code: number) => { result.status = code; return res; },
    json: (body: unknown) => { result.body = body; return res; } } as Response;
  await readBrokeredDisklessConfigPreflight({} as PlatformStateStore,
    { kind: "gateway", gatewayId: "shared-blue", podUid, podName: "gateway-shared-blue" }, req, res);
  return result;
}

describe("brokered Shared diskless config preflight", () => {
  it("never reads Gitea for a different Shared pod", async () => {
    mocks.git.mockReset();
    mocks.read.mockResolvedValue({ configRevision: COMMIT, targetPodUid: "current" });
    expect((await call("other")).status).toBe(403);
    expect(mocks.git).not.toHaveBeenCalled();
  });

  it("limits acknowledged config to the exact tenant's portable fields", async () => {
    mocks.read.mockResolvedValue({ configRevision: COMMIT, targetPodUid: "current" });
    mocks.projects.mockResolvedValue([]);
    mocks.git.mockImplementation(async (_org, endpoint: string) => endpoint.endsWith("/branches/main")
      ? { commit: { id: COMMIT } }
      : { type: "file", encoding: "base64", content: Buffer.from(JSON.stringify(desired)).toString("base64") });
    expect(await call("current")).toEqual({ status: 200, body: {
      configRevision: COMMIT, agentIds: ["octogee-alice-coach"], desired: { agents: { entries: {
        "octogee-alice-coach": { name: "Alice", identity: { name: "Alice", emoji: "🐙" } },
      } } },
    } });
  });
});
