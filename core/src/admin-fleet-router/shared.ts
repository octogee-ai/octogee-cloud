import type { Request } from "express";
import { isGatewayRuntimeDoc, type GatewayRuntimeDoc } from "@octogee/shared/types/gateway-releases";
import { asDurableGatewayRoot, type DurableGatewayRoot } from "../gateway-release-append.js";
import type { FleetRegistryRecord } from "../platform-state/fleet-registry.js";
import type { GatewayRoot } from "../platform-state/gateways.js";
import type { NewOperation, OperationRecord } from "../platform-state/operations.js";
import type { PlatformStateStore, PlatformStateTransaction, Stored } from "../platform-state/store.js";

export type ActorRequest = Request & {
  uid?: string;
  user?: { email?: string | null };
};

export type GlmDoc = Record<string, unknown>;

export interface FirestoreDocLike { id: string; data(): GlmDoc }

export interface DurableGatewayRuntime {
  root: DurableGatewayRoot;
  runtime: GatewayRuntimeDoc | null;
  heartbeat: GlmDoc | null;
}

export function recordDoc(id: string, record: object): FirestoreDocLike {
  const { revision: _revision, id: _id, ...data } = record as GlmDoc;
  return { id, data: () => data };
}

export function runtimeRecordDoc(record: FleetRegistryRecord): FirestoreDocLike {
  return recordDoc(record.gatewayId, { docKind: "runtime", ...record });
}

export function isPlainRecord(v: unknown): v is Record<string, unknown> {
  return !!v && typeof v === "object" && !Array.isArray(v);
}

export function exactRuntimeDoc(
  root: DurableGatewayRoot,
  data: unknown,
): GatewayRuntimeDoc | null {
  if (!isGatewayRuntimeDoc(data) || data.gatewayId !== root.gatewayId) {
    return null;
  }
  return data;
}

function runtimeHeartbeat(runtime: GatewayRuntimeDoc | null): GlmDoc | null {
  return runtime && isPlainRecord(runtime.heartbeat) ? runtime.heartbeat : null;
}

export function durableRootOf(stored: GatewayRoot | null, gatewayId: string): DurableGatewayRoot | null {
  return stored === null ? null : asDurableGatewayRoot(recordDoc(gatewayId, stored).data(), gatewayId);
}

export async function readDurableGatewayRuntime(
  store: PlatformStateStore,
  gatewayId: string,
): Promise<DurableGatewayRuntime | null> {
  const [stored, registry] = await Promise.all([
    store.gateways.roots.get(gatewayId),
    store.fleetRegistry.get(gatewayId),
  ]);
  const root = durableRootOf(stored, gatewayId);
  if (!root) return null;
  const runtime = registry === null ? null : exactRuntimeDoc(root, runtimeRecordDoc(registry).data());
  return { root, runtime, heartbeat: runtimeHeartbeat(runtime) };
}

export async function readGatewayRegistrationReadiness(
  store: PlatformStateStore,
  gatewayId: string,
): Promise<{
  registered: boolean;
  status: string | null;
  gatewayClass: DurableGatewayRoot["gatewayClass"] | null;
}> {
  const runtime = await readDurableGatewayRuntime(store, gatewayId);
  return {
    registered: runtime !== null,
    gatewayClass: runtime?.root.gatewayClass ?? null,
    status:
      runtime?.root.desiredStatus === "running"
        ? asStringOrNull(runtime.heartbeat?.status)
        : null,
  };
}

export const ERR_GATEWAY_NOT_FOUND = "gateway not found";

export const ERR_USER_NOT_FOUND = "user not found";

export const ADMIN_FLEET_REQUEST_REASON = "Admin fleet request";

export const OP_KIND_MIGRATE_USER = "migrate-user";

interface NewOperationInput {
  kind:
    | "add-gateway"
    | typeof OP_KIND_MIGRATE_USER
    | "retire-gateway"
    | "restart-gateway"
    | "rollout"
    | "deprovision-user"
    | "suspend-user"
    | "erase-user";
  createdBy: string;
  origin?: "automatic" | "operator";
  input: Record<string, unknown>;
}

export function asStringOrNull(v: unknown): string | null {
  return typeof v === "string" && v.length > 0 ? v : null;
}

function operationGatewayId(input: Record<string, unknown>): string | null {
  for (const field of ["gatewayId", "toGatewayId", "fromGatewayId"]) {
    const value = input[field];
    if (typeof value === "string") return value;
  }
  return null;
}

export async function createOperation(
  store: PlatformStateStore,
  opts: NewOperationInput,
): Promise<string> {
  return store.transaction({ label: "admin.fleet.createOperation" }, (transaction) =>
    transaction.journal.operations.enqueue(operationDoc(opts, Date.now())));
}

function operationDoc(
  opts: NewOperationInput,
  createdAt: number,
): NewOperation {
  const gatewayId = operationGatewayId(opts.input);
  const inputUid =
    typeof opts.input.uid === "string" ? opts.input.uid : null;
  return {
    kind: opts.kind,
    status: "pending",
    createdBy: opts.createdBy,
    ...(opts.origin ? { origin: opts.origin } : {}),
    createdAt,
    startedAt: null,
    completedAt: null,
    input: opts.input,
    steps: [],
    ...(gatewayId !== null ? { gatewayId } : {}),
    ...(inputUid !== null ? { inputUid } : {}),
  };
}

const IN_FLIGHT_OPERATION_STATUSES = ["pending", "running"] as const;

export function inFlightOperationsForUid(
  transaction: Pick<PlatformStateTransaction, "journal">,
  uid: string,
): Promise<readonly Stored<OperationRecord>[]> {
  return transaction.journal.operations.listForUid(uid, { statuses: [...IN_FLIGHT_OPERATION_STATUSES] });
}

export function operationDocs(operations: readonly { readonly id: string }[]): FirestoreDocLike[] {
  return operations.map((operation) => recordDoc(operation.id, operation));
}

export const ROLLED_BACK_STATUS = "rolled-back";

export function coerceNumberOrNull(v: unknown): number | null {
  return typeof v === "number" && Number.isFinite(v) ? v : null;
}
