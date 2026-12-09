import type { OpenClawPluginApi } from "openclaw/plugin-sdk/core";
import { vmContext, type VmBrokerOptions, type VmContext } from "./vm-client.js";

type VmConfig = Pick<VmBrokerOptions, "brokerUrl" | "tokenPath">;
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
  nativeDeviceIdentity: boolean,
  facts: VmContext,
): boolean {
  if (browserIdentity) return browserIdentity.userId === facts.ownerUid;
  if (channelIdentity) return channelOwner(requester, facts);
  return nativeDeviceIdentity && requester?.senderIsOwner === true;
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
    isOwner: resolveRequesterIsOwner(requester, browserIdentity, channelIdentity, nativeDeviceIdentity, facts),
    assertActive,
  };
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

export function computerApprovalHook(config: VmConfig) {
  return async (
    event: { toolName: string },
    context: PluginHookToolContext,
  ): Promise<PluginHookBeforeToolCallResult | undefined> => {
    if (event.toolName !== "computer" && event.toolName !== "browser" && event.toolName !== "nodes") return;
    try {
      if (!context.agentId || !context.runId || !context.abortSignal) {
        throw new Error("Computer control requires an active agent task");
      }
      const options: VmBrokerOptions = { ...config, agentId: context.agentId, signal: context.abortSignal };
      const facts = await vmContext(options);
      const { isOwner, assertActive } = requesterAuthority(context, facts, options.signal);
      if (isOwner) return;
      const requireApproval: VmRequireApproval = {
        title: "Allow computer control?",
        description: `Another user's agent is requesting a ${event.toolName} action on your gateway computer. This can use a terminal and install software. Approve this action only if you trust the task.`,
        severity: "warning",
        allowedDecisions: ["allow-once", "deny"],
        timeoutMs: 5 * 60_000,
        async onResolution(decision) {
          if (decision !== "allow-once") return;
          assertActive();
          const current = await vmContext(options);
          assertActive();
          if (!sameVm(facts, current)) {
            throw new Error("VM owner or instance changed; request approval again");
          }
        },
        reviewerGuard: {
          signal: options.signal,
          assertActive,
          prepare: (reviewer) => verifyVmApprovalReviewer(options, facts, reviewer, assertActive),
        },
      };
      return { requireApproval };
    } catch (error) {
      return { block: true, blockReason: error instanceof Error ? error.message : "VM authorization failed" };
    }
  };
}
