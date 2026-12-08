import type {
  PlatformStateStore,
  UserAgentIdentitiesRepository,
  WorkspaceProjectsRepository,
} from "@octogee/core/platform-state";
import { platformStateUserAccountReader, userAccountDocument } from "@octogee/core/platform-state-user-accounts";
import { noUserAccounts, type UserAccountReader } from "@octogee/core/user-account";
import {
  NO_AGENT_IDENTITY,
  type AgentIdentityPatch,
  type AgentIdentityRecords,
  type AgentTextIdentity,
} from "./agent-identity.js";
import { mmApi, mmUploadAvatarBuffer } from "./mattermost.js";
import type { FleetBrokerUsageData } from "@octogee/shared/types/fleet-broker";

import { UNCONFIGURED_MODEL_BROKER_USAGE, type ModelBrokerUsageLedger } from "@octogee/core/model-broker/usage";

type Document = Record<string, unknown>;

export interface UserDocuments {
  account(uid: string): Promise<Document | undefined>;
  accounts(uids: readonly string[]): Promise<ReadonlyMap<string, Document>>;
  agent(uid: string): Promise<Document | undefined>;
  projectRecipes(workspaceSlug: string): Promise<ReadonlyMap<string, string>>;
}

export interface UsageEvent {
  readonly uid: string;
  readonly agentId: string;
  readonly usage: FleetBrokerUsageData;
  readonly gatewayId: string;
  readonly workspaceSlug: string | null;
}

export interface BrokerRecords {
  readonly accounts: UserAccountReader;
  readonly userDocuments: UserDocuments;
  readonly usage: ModelBrokerUsageLedger;
  readonly agentIdentity: AgentIdentityRecords;
  recordUsageEvent(event: UsageEvent): Promise<void>;
}

export const NO_BROKER_RECORDS: BrokerRecords = {
  accounts: noUserAccounts,
  userDocuments: {
    account: async () => undefined,
    accounts: async () => new Map(),
    agent: async () => undefined,
    projectRecipes: async () => new Map(),
  },
  usage: UNCONFIGURED_MODEL_BROKER_USAGE,
  agentIdentity: NO_AGENT_IDENTITY,
  recordUsageEvent: async () => {
    throw new Error("usage events need a product recorder");
  },
};

export interface PlatformStateBrokerStore extends Pick<PlatformStateStore, "users"> {
  readonly workspaces?: {
    readonly agentIdentities?: UserAgentIdentitiesRepository;
    readonly projects?: WorkspaceProjectsRepository;
  };
}

function projectRecipeId(recipe: unknown): string | null {
  if (typeof recipe === "string" && recipe.length > 0) return recipe;
  if (recipe && typeof recipe === "object" && !Array.isArray(recipe)) {
    const id = (recipe as Record<string, unknown>).id;
    if (typeof id === "string" && id.length > 0) return id;
  }
  return null;
}

function readOptionalTextField(record: unknown, key: string): string | null {
  if (!record || typeof record !== "object") return null;
  const value = (record as Record<string, unknown>)[key];
  return typeof value === "string" && value.length > 0 ? value : null;
}

function readOptionalRecordField(record: unknown, key: string): Record<string, unknown> | null {
  if (!record || typeof record !== "object") return null;
  const value = (record as Record<string, unknown>)[key];
  return value && typeof value === "object" && !Array.isArray(value) ? (value as Record<string, unknown>) : null;
}

function agentIdentityFieldsFrom(record: unknown): AgentTextIdentity & { look?: Record<string, unknown> | null } {
  const look = readOptionalRecordField(record, "look");
  return {
    name: readOptionalTextField(record, "name"),
    persona: readOptionalTextField(record, "persona"),
    emoji: readOptionalTextField(record, "emoji"),
    ...(look ? { look } : {}),
  };
}

function buildAgentIdentityPutPayload(
  uid: string,
  mattermostUserId: string | null,
  fields: Record<string, unknown>,
): Parameters<UserAgentIdentitiesRepository["put"]>[0] {
  return {
    uid,
    mattermostUserId,
    at: { serverNow: true },
    ...fields,
  } as Parameters<UserAgentIdentitiesRepository["put"]>[0];
}

function platformStateAgentIdentityRecords(agentIdentities: UserAgentIdentitiesRepository): AgentIdentityRecords {
  return {
    read: async (uid: string): Promise<AgentTextIdentity> => {
      const existing = await agentIdentities.get(uid);
      if (!existing) return { name: null, persona: null, emoji: null };
      const fields = agentIdentityFieldsFrom(existing);
      return { name: fields.name, persona: fields.persona, emoji: fields.emoji };
    },
    sync: async (uid: string, patch: AgentIdentityPatch): Promise<string[]> => {
      const existing = await agentIdentities.get(uid);
      const current = agentIdentityFieldsFrom(existing);
      const changed: string[] = [];
      const nextFields: Record<string, unknown> = {
        name: current.name,
        persona: current.persona,
        emoji: current.emoji,
        ...(current.look !== undefined ? { look: current.look } : {}),
      };
      if (patch.name !== undefined) {
        nextFields.name = patch.name;
        changed.push("name");
      }
      if (patch.persona !== undefined) {
        nextFields.persona = patch.persona;
        changed.push("persona");
      }
      if (patch.emoji !== undefined) {
        nextFields.emoji = patch.emoji;
        changed.push("emoji");
      }
      if (patch.look !== undefined) {
        nextFields.look = patch.look;
        changed.push("look");
      }
      const mattermostUserId = existing?.mattermostUserId ?? null;
      await agentIdentities.put(buildAgentIdentityPutPayload(uid, mattermostUserId, nextFields));
      if (mattermostUserId && patch.name) {
        await mmApi(`/bots/${encodeURIComponent(mattermostUserId)}`, "PUT", { display_name: patch.name });
      }
      if (mattermostUserId && patch.avatarPng) {
        await mmUploadAvatarBuffer(mattermostUserId, patch.avatarPng);
        changed.push("avatar");
      }
      return changed;
    },
    replaceText: async (uid: string, identity: AgentTextIdentity): Promise<void> => {
      const existing = await agentIdentities.get(uid);
      const look = readOptionalRecordField(existing, "look");
      await agentIdentities.put(buildAgentIdentityPutPayload(uid, existing?.mattermostUserId ?? null, {
        name: identity.name,
        persona: identity.persona,
        emoji: identity.emoji,
        ...(look ? { look } : {}),
      }));
    },
  };
}

export function platformStateBrokerRecords(store: PlatformStateBrokerStore): BrokerRecords {
  const agentIdentities = store.workspaces?.agentIdentities;
  const projects = store.workspaces?.projects;
  return {
    ...NO_BROKER_RECORDS,
    accounts: platformStateUserAccountReader(store),
    agentIdentity: agentIdentities ? platformStateAgentIdentityRecords(agentIdentities) : NO_AGENT_IDENTITY,
    userDocuments: {
      ...NO_BROKER_RECORDS.userDocuments,
      account: async (uid) => {
        const record = await store.users.accounts.get(uid);
        return record === null ? undefined : userAccountDocument(record);
      },
      accounts: async (uids) =>
        new Map([...(await store.users.accounts.getMany(uids))].map(([uid, record]) => [uid, userAccountDocument(record)])),
      agent: async (uid) => {
        if (!agentIdentities) return undefined;
        const record = await agentIdentities.get(uid);
        return record === null ? undefined : ({ ...record } as Document);
      },
      projectRecipes: async (workspaceSlug) => {
        if (!projects) return new Map();
        const items = await projects.list(workspaceSlug);
        return new Map(items.flatMap((project) => {
          const recipe = projectRecipeId(project.recipe);
          return recipe !== null ? [[project.projectSlug, recipe] as const] : [];
        }));
      },
    },
  };
}
