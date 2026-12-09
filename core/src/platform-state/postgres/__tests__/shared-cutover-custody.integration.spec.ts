import { describe, expect, it } from "vitest";
import { commitCutoverAtomic } from "../../../fleet-state.js";
import { dsn } from "./fixtures/harness.js";
import { NOW, useUserFixture } from "./fixtures/users.js";

const uid = "alice";
const agentId = "octogee-alice-coach";

describe.skipIf(!dsn)("PostgreSQL agent store custody at cutover", () => {
  const fixture = useUserFixture();

  async function cutOver(fromGatewayId: string) {
    const { store, records, place, admitted, gateway } = fixture();
    await records.create({ uid, createdAt: NOW });
    await admitted(uid);
    await gateway("shared-green");
    await place(uid, fromGatewayId);
    await store.users.agentStores.put(uid, {
      kind: "agent", agentId, storeId: "default-store", schema: "alice_default", gatewayId: fromGatewayId,
      generation: null, assignmentEpoch: 0, recordedAt: NOW,
    });
    await commitCutoverAtomic({ store, now: () => new Date(NOW + 1_000), readSizingKey: async () => "hobby" }, {
      uid, slug: uid, fromGatewayId, toGatewayId: "shared-green", flipMirror: true, automatic: true,
      assignment: { source: "migrate-user", updatedByOperationId: null },
    });
    expect(await store.gateways.assignments.get("shared-green", uid)).toMatchObject({ state: "serving", epoch: 1 });
    return (await store.users.agentStores.list(uid))[0];
  }

  it("follows the assignment when a user moves between shared gateways", async () => {
    expect(await cutOver("shared-blue")).toMatchObject({ agentId, gatewayId: "shared-green", assignmentEpoch: 1 });
  });

  it("stays with an isolated source that returns its user to a shared gateway", async () => {
    expect(await cutOver("builder-alice")).toMatchObject({ agentId, gatewayId: "builder-alice", assignmentEpoch: 0 });
  });
});
