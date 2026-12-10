import type { AgentStoresRepository } from "@octogee/core/platform-state";
import { assertSameAgentStoreCell, effectiveAgentStoreShardId } from "@octogee/shared/types/agent-store-cells";
import { resolveGatewayAgentStoreShardId } from "./gateway-credential-ensurers.js";

type User = { uid: string; slug: string; agentStoreShardId?: string | null };
type Gateway = {
  gatewayClass: "shared" | "isolated";
  ownerUid: string | null;
  builderSlug: string | null;
  agentStoreShardId?: string | null;
};

export interface AgentStoreHandoffAuthority {
  expectedUserUid: string;
  freshRuntimeStores?: true;
  assertCurrent(): Promise<void>;
}

export type PrepareMigrationAgentStores = (gatewayId: string, slug: string, authority?: AgentStoreHandoffAuthority) => Promise<void>;

function assertUserIdentity(user: User, slug: string, expectedUid?: string): void {
  if (!user.uid || user.slug !== slug || (expectedUid !== undefined && user.uid !== expectedUid)) {
    throw new Error("Agent-store handoff user identity changed");
  }
}

function assertGatewayOwner(gateway: Gateway, gatewayId: string, user: User): void {
  if (gateway.gatewayClass === "isolated" && (gateway.ownerUid !== user.uid || gateway.builderSlug !== user.slug)) {
    throw new Error(`Agent-store handoff owner differs on Gateway ${gatewayId}`);
  }
  if (gateway.gatewayClass === "shared" && (gateway.ownerUid || gateway.builderSlug)) {
    throw new Error(`Shared Gateway ${gatewayId} has a user identity`);
  }
}

function assertGatewayUnchanged(current: Gateway | null, expected: Gateway): void {
  if (
    !current ||
    current.gatewayClass !== expected.gatewayClass ||
    current.ownerUid !== expected.ownerUid ||
    current.builderSlug !== expected.builderSlug ||
    effectiveAgentStoreShardId(current.agentStoreShardId) !== effectiveAgentStoreShardId(expected.agentStoreShardId)
  ) {
    throw new Error("Agent-store handoff Gateway identity changed during credential preparation");
  }
}

function isPostgresHandoffTimeout(error: unknown): boolean {
  const pg = error as { code?: unknown; message?: unknown };
  return pg?.code === "55P03" || (pg?.code === "57014" && typeof pg.message === "string" && /statement timeout/i.test(pg.message));
}

function handoffGuard(
  gateway: Gateway,
  user: User,
  authority: AgentStoreHandoffAuthority | undefined,
  check: ((uid: string) => Promise<void>) | undefined,
) {
  if (gateway.gatewayClass !== "shared" || !check || authority?.freshRuntimeStores) {
    return { assertTransfer: authority?.assertCurrent };
  }
  const assertAllowed = () => check(user.uid);
  return {
    assertAllowed,
    async assertTransfer() {
      await Promise.all([authority?.assertCurrent(), assertAllowed()]);
    },
  };
}

type AgentStoreOwnershipTarget = {
  gatewayClass: Gateway["gatewayClass"];
  gatewayId: string;
  agentStoreShardId?: string | null;
  grantReadOnly?: true;
};

async function transferAgentStoreOwnership(
  transfer: (
    user: User,
    target: AgentStoreOwnershipTarget,
    assertCurrent?: () => Promise<void>,
  ) => Promise<void>,
  user: User,
  target: AgentStoreOwnershipTarget,
  assertTransfer?: () => Promise<void>,
): Promise<void> {
  try {
    if (assertTransfer) await transfer(user, target, assertTransfer);
    else await transfer(user, target);
  } catch (error) {
    if (isPostgresHandoffTimeout(error)) {
      throw new Error(`agent-store handoff timeout: ${error instanceof Error ? error.message : String(error)}`, { cause: error });
    }
    throw error;
  }
}

async function verifyCredentialAuthority(
  deps: { readGateway(gatewayId: string): Promise<Gateway | null>; readUserBySlug(slug: string): Promise<User> },
  gateway: Gateway,
  user: User,
  { gatewayId, slug, authority }: { gatewayId: string; slug: string; authority?: AgentStoreHandoffAuthority },
): Promise<void> {
  if (!authority) return;
  const [currentGateway, currentUser] = await Promise.all([deps.readGateway(gatewayId), deps.readUserBySlug(slug)]);
  assertGatewayUnchanged(currentGateway, gateway);
  assertUserIdentity(currentUser, slug, user.uid);
  if (effectiveAgentStoreShardId(currentUser.agentStoreShardId) !== effectiveAgentStoreShardId(user.agentStoreShardId)) {
    throw new Error("Agent-store handoff user cell changed during credential preparation");
  }
  await authority.assertCurrent();
}

export function createMigrationAgentStorePreparer(deps: {
  readGateway(gatewayId: string): Promise<Gateway | null>;
  readUserBySlug(slug: string): Promise<User>;
  ensureCredentials(gatewayId: string): Promise<void>;
  assertSharedHandoffAllowed?(uid: string): Promise<void>;
  transferOwnership(
    user: User,
    target: AgentStoreOwnershipTarget,
    assertCurrent?: () => Promise<void>,
  ): Promise<void>;
}): PrepareMigrationAgentStores {
  return async (gatewayId, slug, authority) => {
    if (authority && !authority.expectedUserUid) throw new Error("Agent-store handoff requires the claimed user identity");
    const [gateway, user] = await Promise.all([deps.readGateway(gatewayId), deps.readUserBySlug(slug)]);
    if (!gateway) throw new Error(`Agent-store handoff requires the desired Gateway ${gatewayId}`);
    assertUserIdentity(user, slug, authority?.expectedUserUid);
    assertGatewayOwner(gateway, gatewayId, user);
    const resolvedGatewayCell = await resolveGatewayAgentStoreShardId(gatewayId, gateway, async () => user);
    const shardId = assertSameAgentStoreCell({
      uid: user.uid,
      userShardId: user.agentStoreShardId,
      targetGatewayId: gatewayId,
      targetShardId: resolvedGatewayCell.shardId,
    });
    await authority?.assertCurrent();
    const { assertAllowed, assertTransfer } = handoffGuard(gateway, user, authority, deps.assertSharedHandoffAllowed);
    await assertAllowed?.();
    await deps.ensureCredentials(gatewayId);
    await verifyCredentialAuthority(deps, gateway, user, { gatewayId, slug, authority });
    const explicitShard = resolvedGatewayCell.explicit || user.agentStoreShardId != null;
    await transferAgentStoreOwnership(
      deps.transferOwnership,
      user,
      {
        gatewayClass: gateway.gatewayClass,
        gatewayId,
        ...(explicitShard ? { agentStoreShardId: shardId } : {}),
        ...(authority?.freshRuntimeStores ? { grantReadOnly: true as const } : {}),
      },
      assertTransfer,
    );
  };
}

export async function readUserAgentStoreInventory(stores: Pick<AgentStoresRepository, "list">, uid: string) {
  return (await stores.list(uid)).flatMap((record) =>
    record.kind === "agent" && record.agentId !== "octogee-unmatched-route"
      ? [{ agentId: record.agentId, storeId: record.storeId, schema: record.schema }]
      : [],
  );
}
