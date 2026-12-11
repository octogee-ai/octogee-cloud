import fs from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { FinishRsyncImportRequestBody } from "@octogee/shared/types/fleet-controller";
import { readBuilderHandoff, recordBuilderHandoff } from "../lib/fleet-http-migration/builder-handoff.js";
import type { MigrationHandlerDeps } from "../lib/fleet-http-migration/shared.js";
import { ensureBuilderHandoffSystemConfigCommit } from "../lib/system-config.js";
import type { UserLifecycleAdapter } from "../lib/user-lifecycle.js";

vi.mock("../lib/system-config.js", () => ({ ensureBuilderHandoffSystemConfigCommit: vi.fn(() => "c".repeat(40)) }));

const request: FinishRsyncImportRequestBody = {
  migrationId: "mig-op", slug: "alice", rpcPhase: "finish-rsync-import", mode: "final",
  acknowledgeBuilderHandoff: true, transferAttemptId: "transfer-1",
};

const roots: string[] = [];
afterEach(async () => {
  vi.unstubAllEnvs();
  vi.clearAllMocks();
  await Promise.all(roots.splice(0).map(root => fs.rm(root, { recursive: true, force: true })));
});

async function fixture() {
  const root = await fs.mkdtemp(path.join(os.tmpdir(), "builder-handoff-"));
  roots.push(root);
  vi.stubEnv("OPENCLAW_STATE_DIR", root);
  vi.stubEnv("POD_UID", "builder-pod");
  const authority = {
    custody: { uid: "uid-alice", gatewayId: "builder-alice", podUid: "builder-pod" },
    migration: { migrationId: request.migrationId, sourceGatewayId: "shared-blue", sourceEpoch: 7, claimStartedAt: 123 },
    anchors: [
      { agentId: "octogee-alice-coach", storeId: "coach-store", schema: "coach" },
      { agentId: "octogee-alice-proj-car-coach", storeId: "car-store", schema: "car" },
    ],
  };
  const readAuthority = vi.fn(async () => authority);
  const deps: MigrationHandlerDeps = {
    publicKey: "", gatewayId: authority.custody.gatewayId,
    adapter: { targetMigrationIdentityCustody: readAuthority } as unknown as UserLifecycleAdapter,
  };
  return { authority, deps, readAuthority };
}

describe("Builder handoff acknowledgment", () => {
  it("durably replays the final acknowledgment only for the same transfer, boot and source claim", async () => {
    const { authority, deps, readAuthority } = await fixture();
    const receipt = await recordBuilderHandoff(deps, request, authority, new AbortController().signal);
    expect(receipt).toMatchObject({ ...authority.migration, systemConfigCommit: "c".repeat(40), anchors: authority.anchors });
    expect(await readBuilderHandoff(deps, request)).toEqual(receipt);
    expect(ensureBuilderHandoffSystemConfigCommit).toHaveBeenCalledOnce();
    expect(await readBuilderHandoff(deps, { ...request, transferAttemptId: "transfer-2" })).toBeUndefined();
    readAuthority.mockResolvedValue({ ...authority, migration: { ...authority.migration, claimStartedAt: 124 } });
    expect(await readBuilderHandoff(deps, request)).toBeUndefined();
    vi.stubEnv("POD_UID", "replacement-builder-pod");
    expect(await readBuilderHandoff(deps, request)).toBeUndefined();
  });

  it("does not acknowledge anchors whose authority changed during import", async () => {
    const { authority, deps, readAuthority } = await fixture();
    readAuthority.mockResolvedValue({ ...authority, anchors: authority.anchors.slice(1) });
    await expect(recordBuilderHandoff(deps, request, authority, new AbortController().signal))
      .rejects.toThrow("authority changed");
    expect(await readBuilderHandoff(deps, request)).toBeUndefined();
  });
});
