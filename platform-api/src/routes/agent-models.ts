import { authenticatedRequestLimit, authenticationFailureLimit } from "@octogee/core/http/authenticated-request-limit";
import { Router, Request, Response, NextFunction } from "express";
import { requireActiveAccount, requireAuthenticatedUid } from "@octogee/core/http/auth";
import { platformStateStore } from "@octogee/core/identity/platform-state-store";
import { logger } from "@octogee/core/http/logging";
import { triggerGatewayModelCredentialSync } from "../lib/byot-sync-trigger.js";
import { readGatewayAuthorizationInStore } from "@octogee/core/gateway-live-release";
import { byotSnapshotProjection, readAgentModelSelections } from "@octogee/core/user-snapshot-mapping";
import { readSubscriptionIntegration } from "@octogee/core/model-credential-records";
import type { ModelCredentialRecord } from "@octogee/core/platform-state";
import {
  agentIdBelongsToSlug,
  parseAgentModelSelection,
  platformModelRefs,
  type AgentModelSelection,
  type AgentModelSelections,
} from "@octogee/shared/types/agent-models";
import { resolveUserByosubCredentialRefs } from "@octogee/shared/types/model-credentials";
import { agentModelCatalog, houseModelOption } from "../lib/agent-model-catalog.js";
import type { ProductModelAccessReader } from "../lib/product-model-access.js";
import { userEntitlements } from "@octogee/shared/types/user-entitlements";
import {
  userAgentModelDefaultFromDoc,
} from "@octogee/shared/types/platform-config";

function agentIdParam(req: Request): string {
  const value = req.params.agentId;
  return typeof value === "string" ? value : "";
}

function slugFromRequest(req: Request): string | null {
  const user = req.user as { username?: unknown; defaultWorkspaceId?: unknown } | undefined;
  const slug = user?.username ?? user?.defaultWorkspaceId;
  return typeof slug === "string" && slug.length > 0 ? slug : null;
}

function gatewayIdFromRequest(req: Request): string | null {
  const gatewayId = (req.user as { provisioning?: { openclaw?: { gatewayId?: unknown } } } | undefined)
    ?.provisioning?.openclaw?.gatewayId;
  return typeof gatewayId === "string" && gatewayId.length > 0 ? gatewayId : null;
}

async function readModelCredential(uid: string): Promise<ModelCredentialRecord | null> {
  return platformStateStore.users.modelCredentials.get(uid);
}

// The operator's user Agent default dial — what an agent with no explicit
// pick runs, so the picker can show the effective selection instead of an
// empty "Choose a model…". An unreadable doc serves the compiled default.
async function platformAgentModelDefault(
  logWarn: (msg: string) => void,
) {
  try {
    const config = (await platformStateStore.config.platform.get("models"))?.value;
    return { platformDefault: userAgentModelDefaultFromDoc(config), houseModel: houseModelOption(config?.freeTierModelRef) };
  } catch (err) {
    logWarn(
      `[agent-models] platform default dial read failed — serving the compiled default: ${
        err instanceof Error ? err.message : String(err)
      }`,
    );
    return { platformDefault: userAgentModelDefaultFromDoc(undefined), houseModel: houseModelOption(undefined) };
  }
}

async function readSubscriptionProviders(uid: string) {
  const integration = await readSubscriptionIntegration(platformStateStore.users, uid);
  const { refs, skipped } = resolveUserByosubCredentialRefs(uid, integration);
  if (skipped.length > 0) logger.warn(`[agent-models] ${uid}: ${skipped.join("; ")}`);
  return refs.map((ref) => ref.provider);
}

async function isIsolatedRuntime(req: Request): Promise<boolean> {
  const gatewayId = gatewayIdFromRequest(req);
  if (!gatewayId) return false;
  const authorization = await readGatewayAuthorizationInStore(platformStateStore, gatewayId);
  return authorization?.kind === "durable" && authorization.config.gatewayClass === "isolated";
}

// The picker's live-flip path: persist the pick, then push the FULL selection
// map (plus the credential projection) to the gateway so byot-sync re-asserts
// every agent — the same payload shape the boot re-assert derives from the
// mount snapshot.
function triggerAgentModelSync(args: {
  req: Request;
  uid: string;
  slug: string;
  credential: ModelCredentialRecord | null;
  agentModels: AgentModelSelections;
}): void {
  const gatewayId = gatewayIdFromRequest(args.req);
  if (!gatewayId) {
    logger.warn(`[agent-models] sync trigger skipped for ${args.slug}: missing gatewayId`);
    return;
  }
  const projection = byotSnapshotProjection(args.credential, args.agentModels);
  const user = (args.req.user ?? {}) as Record<string, unknown>;
  triggerGatewayModelCredentialSync({
    ownerUid: args.uid,
    gatewayId,
    userData: {
      byotActive: projection.byotActive,
      username: args.slug,
      provisioning: { openclaw: { status: "complete" } },
      ...userEntitlements().previousImageFields("model-pick-push", user),
      planInputs: userEntitlements().pickInputs(user),
      systemConfig: projection.systemConfig,
    },
  });
}

type SelectionGate =
  | { ok: true; slug: string; selection: AgentModelSelection | null; credential: ModelCredentialRecord | null }
  | { ok: false; status: number; error: string };

async function gateSelectionRequest(
  req: Request,
  opts: { requireSelection: boolean; readProductModelAccess?: ProductModelAccessReader },
): Promise<SelectionGate> {
  const uid = req.uid!;
  const slug = slugFromRequest(req);
  if (!slug) return { ok: false, status: 409, error: "No workspace slug on account" };
  const agentId = agentIdParam(req);
  if (!agentIdBelongsToSlug(agentId, slug)) {
    return { ok: false, status: 403, error: `Agent ${agentId} is not yours` };
  }
  const modelAccess = await selectionModelAccess(req, opts.readProductModelAccess);
  if (!modelAccess) return { ok: false, status: 503, error: "Model access is unavailable." };
  const subscriptionProviders = await readSubscriptionProviders(uid);
  const byosub = subscriptionProviders.length > 0 && await isIsolatedRuntime(req);
  if (modelAccess === "house_only" && !byosub) {
    return { ok: false, status: 402, error: "Model selection is locked on the Free allowance." };
  }

  if (!opts.requireSelection) {
    return { ok: true, slug, selection: null, credential: await readModelCredential(uid) };
  }

  const selection = parseAgentModelSelection(req.body);
  if (!selection) {
    return { ok: false, status: 400, error: "primary (and optional fallbacks) must be valid model refs" };
  }
  const credential = await readModelCredential(uid);
  if (!byosub) {
    const allowed = new Set(platformModelRefs());
    const strangers = [selection.primary, ...selection.fallbacks].filter((ref) => !allowed.has(ref));
    if (strangers.length > 0) {
      return {
        ok: false,
        status: 400,
        error: `Not in the platform catalog: ${strangers.join(", ")}`,
      };
    }
  }
  return { ok: true, slug, selection, credential };
}

async function selectionModelAccess(req: Request, readProductModelAccess?: ProductModelAccessReader) {
  if (!readProductModelAccess) return userEntitlements().policy(req.user ?? {}).modelAccess;
  try {
    return await readProductModelAccess(req.uid!);
  } catch (error) {
    logger.warn("Agent model access unavailable", { uid: req.uid, error: error instanceof Error ? error.message : String(error) });
    return null;
  }
}

export function createAgentModelRoutes(readProductModelAccess?: ProductModelAccessReader): Router {
  const router = Router();
  router.get("/", authenticationFailureLimit, requireAuthenticatedUid, authenticatedRequestLimit(120), requireActiveAccount, async (req: Request, res: Response, next: NextFunction) => {
    try {
      const uid = req.uid!;
      const [selections, defaults, subscriptionProviders] = await Promise.all([
        readAgentModelSelections(platformStateStore.users, uid),
        platformAgentModelDefault((m) => logger.warn(m)),
        readSubscriptionProviders(uid),
      ]);
      const policy = userEntitlements().policy(req.user ?? {});
      const modelAccess = await selectionModelAccess(req, readProductModelAccess);
      if (!modelAccess) { res.status(503).json({ error: "Model access is unavailable." }); return; }
      const slug = slugFromRequest(req);
      const byosub = subscriptionProviders.length > 0 && await isIsolatedRuntime(req);
      res.json({
        ...userEntitlements().productProjection?.agentModels(req.user ?? {}),
        modelAccess: byosub ? "catalog" : modelAccess,
        builderTools: policy.toolAccess,
        ...(slug ? { coachAgentId: `octogee-${slug}-coach` } : {}),
        byosub,
        subscriptionProviders,
        catalog: agentModelCatalog(subscriptionProviders),
        selections,
        platformDefault: defaults.platformDefault,
        ...(modelAccess === "house_only" && !byosub ? { lockedModel: defaults.houseModel } : {}),
      });
    } catch (e) { next(e); }
  });

  router.put("/:agentId", authenticationFailureLimit, requireAuthenticatedUid, authenticatedRequestLimit(30), requireActiveAccount, async (req: Request, res: Response, next: NextFunction) => {
    try {
      const uid = req.uid!;
      const agentId = agentIdParam(req);
      const gate = await gateSelectionRequest(req, { requireSelection: true, readProductModelAccess });
      if (!gate.ok) { res.status(gate.status).json({ error: gate.error }); return; }
      const selection = gate.selection!;
      await platformStateStore.users.agentModels.put({
        uid,
        agentId,
        primary: selection.primary,
        fallbacks: selection.fallbacks,
        updatedAt: { serverNow: true },
      });

      const agentModels = await readAgentModelSelections(platformStateStore.users, uid);
      triggerAgentModelSync({ req, uid, slug: gate.slug, credential: gate.credential, agentModels });
      logger.info(
        `[agent-models] ${gate.slug}: ${agentId} → ${selection.primary}` +
          (selection.fallbacks.length ? ` (fallback ${selection.fallbacks.join(", ")})` : ""),
      );

      res.json({ ok: true, agentId, selection });
    } catch (e) { next(e); }
  });

  router.delete("/:agentId", authenticationFailureLimit, requireAuthenticatedUid, authenticatedRequestLimit(30), requireActiveAccount, async (req: Request, res: Response, next: NextFunction) => {
    try {
      const uid = req.uid!;
      const agentId = agentIdParam(req);
      const gate = await gateSelectionRequest(req, { requireSelection: false, readProductModelAccess });
      if (!gate.ok) { res.status(gate.status).json({ error: gate.error }); return; }

      await platformStateStore.users.agentModels.delete(uid, agentId);

      const agentModels = await readAgentModelSelections(platformStateStore.users, uid);
      triggerAgentModelSync({ req, uid, slug: gate.slug, credential: gate.credential, agentModels });
      logger.info(
        `[agent-models] ${gate.slug}: ${agentId} pick removed — class default re-asserts on next sync`,
      );

      res.json({ ok: true, agentId });
    } catch (e) { next(e); }
  });

  return router;
}

export default createAgentModelRoutes();
