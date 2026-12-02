import type { FleetBrokerUserSnapshot } from "@octogee/shared/types/fleet-broker";

const MATTERMOST_ID = /^[a-z0-9]{26}$/u;

interface ConversationReader {
  getCurrentUserId(): Promise<string>;
  getJson(segments: readonly string[]): Promise<unknown>;
  listChannelPosts(channelId: string, before: undefined, perPage: number): Promise<{ posts: readonly { root_id: string }[] }>;
}

function object(value: unknown): Record<string, unknown> | undefined {
  return value !== null && typeof value === "object" && !Array.isArray(value) ? value as Record<string, unknown> : undefined;
}

function validParticipantIds(owner: string | null | undefined, coach: string | null | undefined): owner is string {
  return Boolean(owner && coach && owner !== coach && MATTERMOST_ID.test(owner) && MATTERMOST_ID.test(coach));
}

function privateWorkspaceChannel(bindings: FleetBrokerUserSnapshot["channels"]): string {
  const channels = bindings.filter(channel => channel.scope === "workspace" && channel.kind === "coach-dm");
  const channelId = channels[0]?.channelId;
  if (channels.length !== 1 || !channelId || !MATTERMOST_ID.test(channelId)) {
    throw new Error("Restored Mattermost conversation has no unique workspace binding");
  }
  return channelId;
}

export async function verifyRestoredConversation(
  snapshot: Pick<FleetBrokerUserSnapshot, "customerMmUserId" | "coachMmUserId" | "channels">,
  client: ConversationReader,
): Promise<void> {
  const { customerMmUserId: owner, coachMmUserId: coach } = snapshot;
  if (!validParticipantIds(owner, coach) || await client.getCurrentUserId() !== coach) {
    throw new Error("Restored Mattermost agent identity does not match the owner binding");
  }
  const channelId = privateWorkspaceChannel(snapshot.channels);
  const channel = object(await client.getJson(["channels", channelId]));
  if (channel?.id !== channelId || channel.type !== "P") {
    throw new Error("Restored Mattermost agent cannot access the private workspace coach channel");
  }
  const membership = object(await client.getJson(["channels", channelId, "members", owner]));
  if (membership?.channel_id !== channelId || membership.user_id !== owner) {
    throw new Error("Restored Mattermost channel has no current owner membership");
  }
  const page = await client.listChannelPosts(channelId, undefined, 1);
  const threadId = page.posts[0]?.root_id;
  if (!threadId) return;
  const root = object(await client.getJson(["posts", threadId]));
  if (root?.id !== threadId || root.channel_id !== channelId) {
    throw new Error("Restored Mattermost thread differs from the owner's private channel");
  }
}
