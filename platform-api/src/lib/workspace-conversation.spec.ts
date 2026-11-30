import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { expect, it, vi } from "vitest";
import { resolveVoiceChannel, resolveVoiceConversationContext, resolveWorkspaceToolControl } from "./workspace-conversation.js";

const channelId = "a".repeat(26);
const threadRootPostId = "b".repeat(26);
const agentMmUserId = "c".repeat(26);

function gateway(gatewayClass: "shared" | "isolated", perUser = false) {
  return {
    gatewayId: "gw-alice", createdAt: 1, createdBy: "test", updatedAt: 1, updatedBy: "test",
    latestRelease: 1, desiredRelease: 1, liveRelease: 1, desiredStatus: "running",
    configSchemaVersion: 1, profile: gatewayClass === "shared" ? "standard" : "isolated",
    gatewayClass, imageProfile: gatewayClass === "shared" ? "standard" : "isolated",
    sizingTier: null, gcpProject: null, gatewayContainerSecurityContext: null, serviceAccountName: null,
    serviceAccount: null, ownerUid: gatewayClass === "shared" ? null : "uid-alice",
    builderSlug: gatewayClass === "shared" ? null : "alice", modelBrokerLimits: null, preemption: null,
    builderAccess: perUser ? { controlUiEnabled: true, controlIdentity: "per-user" } : null,
  };
}

function fixture(gatewayClass: "shared" | "isolated", perUser = false) {
  const docs = new Map<string, Record<string, unknown>>(Object.entries({
    "users/uid-alice": { username: "alice", provisioning: { openclaw: { slug: "alice", gatewayId: "gw-alice" } } },
    "workspaces/alice": { id: "alice", ownerUid: "uid-alice" },
    "gateways/gw-alice": gateway(gatewayClass, perUser),
  }));
  const store = createDocumentFixtureStore(docs);
  const authorize = vi.fn(async () => ({
    forbidden: false as const, token: "user-token", callerMmUserId: "d".repeat(26),
    target: { workspaceSlug: "alice", ownerUid: "uid-alice", agentId: "octogee-alice-coach", agentMmUserId },
  }));
  const readSizingKey = vi.fn(async (): Promise<string | null> => "default");
  const readChannel = vi.fn(async () => ({ id: channelId, type: "P", delete_at: 0 }));
  const readMember = vi.fn(async () => ({ channel_id: channelId, user_id: agentMmUserId }));
  const readPost = vi.fn(async () => ({ id: threadRootPostId, channel_id: channelId, root_id: "", delete_at: 0 }));
  return { docs, store, authorize, readSizingKey, readChannel, readMember, readPost };
}

const claim = { uid: "uid-alice", channelId };

it.each(["shared", "isolated"] as const)("does not require a sizing profile when %s has no per-user native control", async (gatewayClass) => {
  const deps = fixture(gatewayClass);
  await expect(resolveVoiceChannel(deps, claim)).resolves.toMatchObject({
    scope: { gatewayId: "gw-alice", nativeAccess: false },
    context: { channelId, sessionKey: `agent:octogee-alice-coach:mattermost:group:${channelId}` },
  });
  await expect(resolveVoiceConversationContext(deps, { ...claim, threadRootPostId })).resolves.toMatchObject({
    scope: { nativeAccess: false }, context: { threadRootPostId },
  });
  await expect(resolveWorkspaceToolControl(deps, claim)).resolves.toMatchObject({
    scope: { nativeAccess: false },
  });
  expect(deps.readSizingKey).not.toHaveBeenCalled();
  expect(deps.readMember).toHaveBeenCalledWith("user-token", channelId, agentMmUserId);
});

it("keeps per-user native control tied to the owner’s current sizing profile", async () => {
  const deps = fixture("isolated", true);
  await expect(resolveVoiceChannel(deps, claim)).rejects.toThrow(/sizing profile is not configured: default/);
  deps.docs.set("config/orchestrator", { sizingProfiles: { default: { isolation: "shared" } } });
  await expect(resolveVoiceChannel(deps, claim)).resolves.toMatchObject({ scope: { nativeAccess: true } });
  deps.readSizingKey.mockResolvedValueOnce(null);
  await expect(resolveVoiceChannel(deps, claim)).resolves.toMatchObject({ scope: { nativeAccess: false } });
});

it("rechecks the serving owner if an assignment changes during isolated sizing", async () => {
  const deps = fixture("isolated", true);
  deps.docs.set("config/orchestrator", { sizingProfiles: { default: { isolation: "shared" } } });
  deps.readSizingKey.mockImplementationOnce(async () => {
    deps.docs.set("users/uid-alice", { username: "alice", provisioning: { openclaw: { slug: "alice", gatewayId: "another-gateway" } } });
    return "default";
  });
  await expect(resolveVoiceChannel(deps, claim)).resolves.toBeNull();
  expect(deps.readChannel).not.toHaveBeenCalled();
});
