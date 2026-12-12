import { describe, expect, it } from "vitest";
import { coachMentionPatch, mountedCoachAccount } from "../lib/coach-mention-policy.js";
import { configuredUserWorkspacePatch } from "../lib/configured-user-project-agents.js";
import { buildMattermostAccounts } from "../lib/openclaw-config-users.js";

const owner = "a".repeat(26);
const id = "b".repeat(26);
const coach = { channelId: id, scope: "workspace", kind: "coach-dm" } as const;
const project = { channelId: "c".repeat(26), scope: "project", kind: "general", projectId: "site" } as const;
const scope = { slug: "alice", customerMmUserId: owner, channels: [coach, project] };
const account = buildMattermostAccounts([{ ...scope, uid: "alice" }], new Map([["alice", "fixture"]]))["alice-coach"];
const defaults = { groups: { "*": {}, [id]: { requireMention: false } } };

function config(root: object = {}, override: object = {}) {
  return { channels: { mattermost: { ...root, accounts: {
    "alice-coach": { ...account, ...override },
    "alice-proj-site": { requireMention: true },
    "other-coach": { chatmode: "oncall" },
  } } } };
}

describe("managed private coach mentions", () => {
  it("mounts a missing channel section without changing the generated access policy", () => {
    expect(mountedCoachAccount({}, scope, account)).toEqual({ ...account, ...defaults });
    expect(account).toMatchObject({ dmPolicy: "disabled", groupAllowFrom: [owner], allowFrom: [owner], groupPolicy: "open" });
  });

  it("repairs retained accounts on configured startup without touching other chats or accounts", () => {
    const current = config();
    const patch = configuredUserWorkspacePatch(current, scope.slug, owner, scope.channels);
    expect(patch.channels).toEqual({ mattermost: { accounts: { "alice-coach": defaults } } });
    expect(configuredUserWorkspacePatch(config({}, defaults), scope.slug, owner, scope.channels).channels).toBeUndefined();
    expect(current).toEqual(config());
  });

  it.each([
    { chatmode: "onchar" }, { chatmode: "oncall" }, { chatmode: "onmessage" },
    { requireMention: true }, { requireMention: false },
    { groups: { "*": { requireMention: true } } }, { groups: { [id]: { requireMention: false } } },
    { groups: { [project.channelId]: {} } }, { groups: {} },
  ])("preserves authored root, account and accepted settings %j", policy => {
    for (const existing of [config(policy), config({}, policy)]) {
      expect(coachMentionPatch(existing, scope)).toEqual({});
      expect(coachMentionPatch(config(), scope, { accepted: existing })).toEqual({});
      expect(mountedCoachAccount(existing, scope, account).groups ?? null).toBeNull();
    }
    if ("groups" in policy) expect(mountedCoachAccount(config({}, policy), scope, account)).not.toHaveProperty("groups");
  });

  it.each([
    { botToken: "external" }, { botToken: { ...account.botToken, id: "/other-coach" } },
    { groupPolicy: "allowlist" }, { groupPolicy: "disabled" }, { dmPolicy: "open" },
    { groupAllowFrom: ["*"] }, { groupAllowFrom: [project.channelId] }, { groupAllowFrom: [] },
  ])("leaves unrelated or differently authorized accounts alone %j", patch => {
    expect(coachMentionPatch(config({}, patch), scope)).toEqual({});
  });

  it("requires an unambiguous broker-owned private workspace channel", () => {
    for (const channels of [[], [project], [coach, coach], [{ ...coach, channelId: "*" }],
      [coach, { ...project, channelId: id }], [{ ...coach, scope: "project" as const }]]) {
      expect(coachMentionPatch(config(), { ...scope, channels })).toEqual({});
    }
    expect(coachMentionPatch(config(), { ...scope, customerMmUserId: null })).toEqual({});
    expect(coachMentionPatch(config(), { ...scope, slug: "other" })).toEqual({});
  });
});
