import { expect, it, vi } from "vitest";
import { verifyRestoredConversation } from "../lib/durable-conversation-restore.js";

const owner = "a".repeat(26);
const coach = "b".repeat(26);
const id = "c".repeat(26);
const thread = "d".repeat(26);
const account = { customerMmUserId: owner, coachMmUserId: coach, channels: [{ scope: "workspace" as const, kind: "coach-dm", channelId: id }] };

function client(current = coach, channelId = id) {
  return {
    getCurrentUserId: vi.fn(async () => current),
    getJson: vi.fn(async (segments: readonly string[]) => {
      if (segments.includes("members")) return { channel_id: id, user_id: segments.at(-1) };
      if (segments.includes("channels")) return { type: "P", id };
      return { id: thread, channel_id: channelId };
    }),
    listChannelPosts: vi.fn(async () => ({ posts: [{ root_id: thread }], reachedEnd: true })),
  };
}

it("reads the provisioned private coach channel and thread root with the restored agent identity", async () => {
  const mm = client();
  await verifyRestoredConversation(account, mm);
  expect(mm.getJson.mock.calls).toEqual([[["channels", id]], [["channels", id, "members", owner]], [["posts", thread]]]);
  expect(mm.listChannelPosts).toHaveBeenCalledWith(id, undefined, 1);
});

it("refuses mismatched agent credentials before looking up any conversation", async () => {
  const mm = client(owner);
  await expect(verifyRestoredConversation(account, mm)).rejects.toThrow(/identity/);
  expect(mm.getJson).not.toHaveBeenCalled();
});

it("refuses a thread root from outside the bound private channel", async () => {
  await expect(verifyRestoredConversation(account, client(coach, "x".repeat(26)))).rejects.toThrow(/thread/);
});
