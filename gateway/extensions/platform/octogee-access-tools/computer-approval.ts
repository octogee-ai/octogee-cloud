import type { OpenClawPluginApi } from "openclaw/plugin-sdk/core";
import { verifyVmApproval, vmContext, type VmBrokerOptions, type VmContext } from "./vm-client.js";

export type VmConfig = Pick<VmBrokerOptions, "brokerUrl" | "tokenPath"> & {
  legacyReviewerGuard?: boolean;
};

type VmToolName = "computer" | "browser" | "nodes";
const APPROVAL_ID_RE = /^[A-Za-z0-9._-]{8,128}$/u;

// eslint-disable-next-line @typescript-eslint/no-unused-vars -- Ambient generic instantiation emits no unused runtime binding.
declare const registerHook: OpenClawPluginApi["on"];
type BeforeToolCallHook = Parameters<typeof registerHook<"before_tool_call">>[1];
type PluginHookToolContext = Parameters<BeforeToolCallHook>[1];
type PluginHookBeforeToolCallResult = Exclude<Awaited<ReturnType<BeforeToolCallHook>>, void>;
type NativeRequireApproval = NonNullable<PluginHookBeforeToolCallResult["requireApproval"]>;

export interface VmApprovalReviewer {
  decision: "allow-once" | "allow-always" | "deny";
  userId?: string;
  deviceId?: string;
  channel?: {
    channel?: string;
    accountId?: string;
    senderId?: string;
  };
}

export interface VmReviewerGuard {
  signal: AbortSignal;
  assertActive: () => void;
  prepare: (reviewer: VmApprovalReviewer) => Promise<(() => void) | null>;
}

type VmRequireApproval = NativeRequireApproval & {
  reviewerGuard?: VmReviewerGuard;
};

interface LegacyAuthenticatedIdentity {
  profileId?: string;
  userId?: string;
}

interface LegacyBrowserRequester {
  getAuthenticatedIdentity?: () => LegacyAuthenticatedIdentity | undefined;
}

function isVmToolName(name: string): name is VmToolName {
  return name === "computer" || name === "browser" || name === "nodes";
}

function channelOwner(
  identity: { channel?: string; accountId?: string; senderId?: string } | undefined,
  facts: VmContext,
): boolean {
  return Boolean(
    identity &&
    identity.channel === "mattermost" &&
    identity.accountId === facts.agentAccountId &&
    facts.ownerMattermostUserId &&
    identity.senderId === facts.ownerMattermostUserId,
  );
}

function sameVm(before: VmContext, after: VmContext): boolean {
  return (
    before.gatewayId === after.gatewayId &&
    before.ownerUid === after.ownerUid &&
    before.computerInstanceId === after.computerInstanceId &&
    before.agentAccountId === after.agentAccountId &&
    before.ownerMattermostUserId === after.ownerMattermostUserId
  );
}

function readLegacyIdentityReader(
  requester: PluginHookToolContext["requester"],
): (() => LegacyAuthenticatedIdentity | undefined) | undefined {
  const candidate = (requester as LegacyBrowserRequester | undefined)?.getAuthenticatedIdentity;
  return typeof candidate === "function" ? candidate.bind(requester) : undefined;
}

function isVerifiedMattermostRequester(
  requester: PluginHookToolContext["requester"],
  facts: VmContext,
): boolean {
  return (
    requester?.channel === "mattermost" &&
    requester.accountId === facts.agentAccountId &&
    typeof requester.senderId === "string" &&
    /^[a-z0-9]{26}$/u.test(requester.senderId)
  );
}

function resolveRequesterIsOwner(
  requester: PluginHookToolContext["requester"],
  browserIdentity: LegacyAuthenticatedIdentity | undefined,
  channelIdentity: boolean,
  facts: VmContext,
): boolean {
  if (browserIdentity) return browserIdentity.userId === facts.ownerUid;
  if (channelIdentity) return channelOwner(requester, facts);
  return false;
}

function requesterAuthority(context: PluginHookToolContext, facts: VmContext, signal: AbortSignal) {
  const requester = context.requester;
  const legacyReader = readLegacyIdentityReader(requester);
  const browserIdentity = legacyReader?.();
  const channelIdentity = isVerifiedMattermostRequester(requester, facts);
  const nativeDeviceIdentity =
    typeof requester?.deviceId === "string" && requester.deviceId.length > 0;
  const hasVerifiedRequester = legacyReader
    ? Boolean(browserIdentity?.userId)
    : (channelIdentity || nativeDeviceIdentity);
  if (!hasVerifiedRequester) {
    throw new Error("Computer control requires a verified requester");
  }
  const assertActive = () => {
    signal.throwIfAborted();
    if (browserIdentity && legacyReader) {
      const current = legacyReader();
      if (current?.profileId !== browserIdentity.profileId || current?.userId !== browserIdentity.userId) {
        throw new Error("VM requester authority changed");
      }
    }
  };
  assertActive();
  return {
    isOwner: resolveRequesterIsOwner(requester, browserIdentity, channelIdentity, facts),
    assertActive,
  };
}

function readApprovalId(params: Record<string, unknown> | undefined): string | null {
  const raw = params?.approvalId;
  return typeof raw === "string" && APPROVAL_ID_RE.test(raw) ? raw : null;
}

export async function verifyVmApprovalReviewer(
  options: VmBrokerOptions,
  facts: VmContext,
  reviewer: VmApprovalReviewer,
  assertActive: () => void,
): Promise<(() => void) | null> {
  assertActive();
  if (reviewer.userId ? reviewer.userId !== facts.ownerUid : !channelOwner(reviewer.channel, facts)) {
    return null;
  }
  const current = await vmContext(options);
  assertActive();
  if (!sameVm(facts, current)) {
    throw new Error("VM owner or instance changed; request approval again");
  }
  return assertActive;
}

async function authorizeViaPlatformApprovalLedger(
  options: VmBrokerOptions,
  facts: VmContext,
  toolName: VmToolName,
  params: Record<string, unknown> | undefined,
  assertActive: () => void,
): Promise<PluginHookBeforeToolCallResult | undefined> {
  const approvalId = readApprovalId(params);
  if (!approvalId) {
    return {
      block: true,
      blockReason: `Another user's ${toolName} action requires an owner-approved platform VM grant (approvalId)`,
    };
  }
  const decision = await verifyVmApproval({
    ...options,
    approvalId,
    toolName,
    expectedComputerInstanceId: facts.computerInstanceId,
  });
  assertActive();
  if (!decision.authorized) {
    return {
      block: true,
      blockReason: `VM approval rejected (${decision.reason})`,
    };
  }
  if (!sameVm(facts, decision)) {
    throw new Error("VM owner or instance changed; request approval again");
  }
  const current = await vmContext(options);
  assertActive();
  if (!sameVm(facts, current)) {
    throw new Error("VM owner or instance changed; request approval again");
  }
  return undefined;
}

function buildLegacyRequireApproval(
  options: VmBrokerOptions,
  facts: VmContext,
  toolName: VmToolName,
  assertActive: () => void,
): PluginHookBeforeToolCallResult {
  const requireApproval: VmRequireApproval = {
    title: "Allow computer control?",
    description: `Another user's agent is requesting a ${toolName} action on your gateway computer. This can use a terminal and install software. Approve this action only if you trust the task.`,
    severity: "warning",
    allowedDecisions: ["allow-once", "deny"],
    timeoutMs: 5 * 60_000,
    reviewerGuard: {
      signal: options.signal,
      assertActive,
      prepare: (reviewer) => verifyVmApprovalReviewer(options, facts, reviewer, assertActive),
    },
  };
  return { requireApproval };
}

export function computerApprovalHook(config: VmConfig) {
  return async (
    event: { toolName: string; params?: Record<string, unknown> },
    context: PluginHookToolContext,
  ): Promise<PluginHookBeforeToolCallResult | undefined> => {
    if (!isVmToolName(event.toolName)) return;
    try {
      if (!context.agentId || !context.runId || !context.abortSignal) {
        throw new Error("Computer control requires an active agent task");
      }
      const options: VmBrokerOptions = {
        brokerUrl: config.brokerUrl,
        tokenPath: config.tokenPath,
        agentId: context.agentId,
        signal: context.abortSignal,
      };
      const facts = await vmContext(options);
      const { isOwner, assertActive } = requesterAuthority(context, facts, options.signal);
      if (isOwner) return;
      if (config.legacyReviewerGuard === true) {
        return buildLegacyRequireApproval(options, facts, event.toolName, assertActive);
      }
      return await authorizeViaPlatformApprovalLedger(options, facts, event.toolName, event.params, assertActive);
    } catch (error) {
      return { block: true, blockReason: error instanceof Error ? error.message : "VM authorization failed" };
    }
  };
}
