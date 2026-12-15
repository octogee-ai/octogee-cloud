import { mattermostAccountIdForAgentId, parseAgentId } from "./identity.js";

type JsonObject = Record<string, unknown>;

export type PlatformAgentMattermostAccountKind = "coach" | "project";

export const PLATFORM_MATTERMOST_BASE_URL = "${MM_URL}";

const MATTERMOST_ID_RE = /^[a-z0-9]{26}$/u;
const PLATFORM_OWNED_CONNECTION_KEYS = ["network", "interactions", "callbackBaseUrl"] as const;

function objectValue(value: unknown): JsonObject | null {
  return value !== null && typeof value === "object" && !Array.isArray(value) ? value as JsonObject : null;
}

export type PlatformResolutionEnv = Readonly<Record<string, string | undefined>>;

function resolvesPlatformBaseUrl(existing: JsonObject | null, env: PlatformResolutionEnv): boolean {
  const platformUrl = env.MM_URL;
  return typeof platformUrl === "string" && platformUrl !== "" && existing?.baseUrl === platformUrl;
}

export function mattermostAccountEndpointsForTarget(
  current: unknown,
  accounts: JsonObject,
  platformOwned: boolean,
  env: PlatformResolutionEnv = process.env,
): JsonObject {
  const channels = objectValue(objectValue(current)?.channels);
  const mattermost = objectValue(channels?.mattermost);
  const currentAccounts = objectValue(mattermost?.accounts);
  return Object.fromEntries(Object.entries(accounts).map(([accountId, rawAccount]) => {
    const account = objectValue(rawAccount);
    if (!account) return [accountId, rawAccount];
    const existing = objectValue(currentAccounts?.[accountId]);
    let baseUrl: unknown = PLATFORM_MATTERMOST_BASE_URL;
    if (platformOwned) {
      if (resolvesPlatformBaseUrl(existing, env)) baseUrl = existing!.baseUrl;
    } else if (existing && Object.prototype.hasOwnProperty.call(existing, "baseUrl")) {
      baseUrl = existing.baseUrl;
    } else if (Object.prototype.hasOwnProperty.call(account, "baseUrl")) {
      baseUrl = account.baseUrl;
    }
    return [accountId, { ...account, baseUrl }];
  }));
}

export function managedMattermostAccounts(config: JsonObject): Map<string, PlatformAgentMattermostAccountKind> {
  const result = new Map<string, PlatformAgentMattermostAccountKind>();
  const agents = objectValue(config.agents);
  if (!agents) return result;
  const addAgent = (agentId: string): void => {
    const parsed = parseAgentId(agentId);
    if (parsed.kind !== "coach" && parsed.kind !== "project") return;
    const accountId = mattermostAccountIdForAgentId(agentId);
    if (accountId) result.set(accountId, parsed.kind);
  };
  if (Array.isArray(agents.list)) {
    for (const entry of agents.list) {
      const agent = objectValue(entry);
      if (typeof agent?.id === "string") addAgent(agent.id);
    }
  }
  const entries = objectValue(agents.entries);
  if (entries) {
    for (const agentId of Object.keys(entries)) addAgent(agentId);
  }
  return result;
}

export function mattermostAccountSecretRef(accountId: string): JsonObject {
  return {
    source: "file",
    provider: "octogee-mattermost",
    id: `/${accountId.replace(/~/gu, "~0").replace(/\//gu, "~1")}`,
  };
}

function singleOwnerAllowFrom(value: unknown): value is [string] {
  return Array.isArray(value) && value.length === 1
    && typeof value[0] === "string" && MATTERMOST_ID_RE.test(value[0]);
}

function allowFromPermitted(account: JsonObject, platformOwned: boolean): boolean {
  if (!Object.prototype.hasOwnProperty.call(account, "allowFrom")) return true;
  if (!singleOwnerAllowFrom(account.allowFrom)) return false;
  if (!platformOwned) return true;
  // Shared preboot requires the mounted owner in both lists. Never infer a
  // missing owner or turn a disabled group back on.
  return account.dmPolicy === "disabled"
    && (account.groupPolicy === "open" || account.groupPolicy === "disabled")
    && singleOwnerAllowFrom(account.groupAllowFrom)
    && account.allowFrom[0] === account.groupAllowFrom[0];
}

function platformAgentAccountPolicySatisfied(account: JsonObject, platformOwned: boolean): boolean {
  return account.dmPolicy === "disabled" && allowFromPermitted(account, platformOwned);
}

function enforcePlatformAgentAccountPolicy(account: JsonObject, platformOwned: boolean): void {
  if (!allowFromPermitted(account, platformOwned)) delete account.allowFrom;
  account.dmPolicy = "disabled";
}

function secretRefMatches(value: unknown, accountId: string): boolean {
  const ref = objectValue(value);
  const expected = mattermostAccountSecretRef(accountId);
  return ref !== null
    && Object.keys(ref).length === Object.keys(expected).length
    && Object.entries(expected).every(([key, expectedValue]) => ref[key] === expectedValue);
}

export function platformAgentMattermostAccountsProjected(
  config: JsonObject,
  accounts: JsonObject,
  platformOwned: boolean,
): boolean {
  const managed = managedMattermostAccounts(config);
  return Object.entries(accounts).every(([accountId, rawAccount]) => {
    const account = objectValue(rawAccount);
    if (!platformOwned) return !managed.has(accountId) || (account !== null && platformAgentAccountPolicySatisfied(account, false));
    return managed.has(accountId)
      && account !== null
      && secretRefMatches(account.botToken, accountId)
      && account.baseUrl === PLATFORM_MATTERMOST_BASE_URL
      && platformAgentAccountPolicySatisfied(account, true)
      && PLATFORM_OWNED_CONNECTION_KEYS.every((key) => !Object.prototype.hasOwnProperty.call(account, key));
  });
}

export function projectPlatformAgentMattermostAccounts(
  config: JsonObject,
  accounts: JsonObject,
  platformOwned: boolean,
): void {
  const managed = managedMattermostAccounts(config);
  for (const [accountId, rawAccount] of Object.entries(accounts)) {
    const account = objectValue(rawAccount);
    if (!platformOwned) {
      if (managed.has(accountId) && account) enforcePlatformAgentAccountPolicy(account, false);
      continue;
    }
    if (!managed.has(accountId) || !account) {
      delete accounts[accountId];
      continue;
    }
    account.botToken = mattermostAccountSecretRef(accountId);
    account.baseUrl = PLATFORM_MATTERMOST_BASE_URL;
    enforcePlatformAgentAccountPolicy(account, true);
    for (const key of PLATFORM_OWNED_CONNECTION_KEYS) delete account[key];
  }
}
