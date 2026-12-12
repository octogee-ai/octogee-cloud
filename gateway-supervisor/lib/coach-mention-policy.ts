import { mattermostAccountSecretRef } from "./mattermost-account-secrets.js";
import type { BindingChannelInput, MattermostAccountEntry } from "./openclaw-config-users.js";

type Config = Record<string, unknown>;
type CoachScope = {
  slug: string;
  customerMmUserId: string | null | undefined;
  channels: readonly BindingChannelInput[];
};

function record(value: unknown): Config {
  return value && typeof value === "object" && !Array.isArray(value) ? value as Config : {};
}

function scopes(config: unknown, accountId: string) {
  const root = record(record(record(config).channels).mattermost);
  return [root, record(record(root.accounts)[accountId])] as const;
}

function hasPolicy(scope: Config): boolean {
  return scope.chatmode !== undefined || scope.requireMention !== undefined || scope.groups != null;
}

function managedCoach(account: Config | MattermostAccountEntry, accountId: string, owner: string): boolean {
  const ref = record(account.botToken);
  const expected = mattermostAccountSecretRef(accountId);
  const senders = account.groupAllowFrom;
  return ref.source === expected.source && ref.provider === expected.provider &&
    (ref.id === expected.id || ref.id === "__OPENCLAW_REDACTED__") &&
    account.dmPolicy === "disabled" && account.groupPolicy === "open" &&
    Array.isArray(senders) && senders.length === 1 && senders[0] === owner;
}

export function mountedCoachAccount(current: unknown, scope: CoachScope, mounting: MattermostAccountEntry) {
  const [, account] = scopes(current, `${scope.slug}-coach`);
  // A null merge-patch would erase the owner's existing channel policy.
  const { groups: _resetGroups, ...fields } = mounting;
  return { ...(account.groups == null ? mounting : fields), ...coachMentionPatch(current, scope, { mounting }) };
}

// A retained Builder can have no Mattermost defaults. Only the broker knows
// which private group is the owner's coach conversation. Boot-time OpenClaw
// peer bindings alone cannot distinguish it from general or project channels.
export function coachMentionPatch(
  current: unknown,
  scope: CoachScope,
  options: { mounting?: MattermostAccountEntry; accepted?: unknown } = {},
): Pick<MattermostAccountEntry, "groups"> {
  const accountId = `${scope.slug}-coach`;
  const [root, account] = scopes(current, accountId);
  const owner = scope.customerMmUserId;
  if (!owner || !/^[a-z0-9]{26}$/u.test(owner) || !managedCoach(options.mounting ?? account, accountId, owner)) return {};
  if ([root, account, ...scopes(options.accepted, accountId)].some(hasPolicy)) return {};
  const coaches = scope.channels.filter(channel => channel.scope === "workspace" && channel.kind === "coach-dm");
  const id = coaches[0]?.channelId;
  if (coaches.length !== 1 || !id || !/^[a-z0-9]{26}$/u.test(id) ||
      scope.channels.some(channel => channel !== coaches[0] && channel.channelId === id)) return {};

  // OpenClaw treats any groups map as an allowlist. Preserve the open account's
  // existing channel admission while making only this one channel mention-free.
  return { groups: { "*": {}, [id]: { requireMention: false } } };
}
