import { isGatewayRuntimeDoc } from "@octogee/shared/types/gateway-releases";
import { asDurableGatewayRoot } from "../gateway-release-append.js";
export function recordDoc(id, record) {
    const { revision: _revision, id: _id, ...data } = record;
    return { id, data: () => data };
}
export function runtimeRecordDoc(record) {
    return recordDoc(record.gatewayId, { docKind: "runtime", ...record });
}
export function isPlainRecord(v) {
    return !!v && typeof v === "object" && !Array.isArray(v);
}
export function exactRuntimeDoc(root, data) {
    if (!isGatewayRuntimeDoc(data) || data.gatewayId !== root.gatewayId) {
        return null;
    }
    return data;
}
function runtimeHeartbeat(runtime) {
    return runtime && isPlainRecord(runtime.heartbeat) ? runtime.heartbeat : null;
}
export function durableRootOf(stored, gatewayId) {
    return stored === null ? null : asDurableGatewayRoot(recordDoc(gatewayId, stored).data(), gatewayId);
}
export async function readDurableGatewayRuntime(store, gatewayId) {
    const [stored, registry] = await Promise.all([
        store.gateways.roots.get(gatewayId),
        store.fleetRegistry.get(gatewayId),
    ]);
    const root = durableRootOf(stored, gatewayId);
    if (!root)
        return null;
    const runtime = registry === null ? null : exactRuntimeDoc(root, runtimeRecordDoc(registry).data());
    return { root, runtime, heartbeat: runtimeHeartbeat(runtime) };
}
export async function readGatewayRegistrationReadiness(store, gatewayId) {
    const runtime = await readDurableGatewayRuntime(store, gatewayId);
    return {
        registered: runtime !== null,
        gatewayClass: runtime?.root.gatewayClass ?? null,
        status: runtime?.root.desiredStatus === "running"
            ? asStringOrNull(runtime.heartbeat?.status)
            : null,
    };
}
export const ERR_GATEWAY_NOT_FOUND = "gateway not found";
export const ERR_USER_NOT_FOUND = "user not found";
export const ADMIN_FLEET_REQUEST_REASON = "Admin fleet request";
export const OP_KIND_MIGRATE_USER = "migrate-user";
export function asStringOrNull(v) {
    return typeof v === "string" && v.length > 0 ? v : null;
}
function operationGatewayId(input) {
    for (const field of ["gatewayId", "toGatewayId", "fromGatewayId"]) {
        const value = input[field];
        if (typeof value === "string")
            return value;
    }
    return null;
}
export async function createOperation(store, opts) {
    return store.transaction({ label: "admin.fleet.createOperation" }, (transaction) => transaction.journal.operations.enqueue(operationDoc(opts, Date.now())));
}
function operationDoc(opts, createdAt) {
    const gatewayId = operationGatewayId(opts.input);
    const inputUid = typeof opts.input.uid === "string" ? opts.input.uid : null;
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
const IN_FLIGHT_OPERATION_STATUSES = ["pending", "running"];
export function inFlightOperationsForUid(transaction, uid) {
    return transaction.journal.operations.listForUid(uid, { statuses: [...IN_FLIGHT_OPERATION_STATUSES] });
}
export function operationDocs(operations) {
    return operations.map((operation) => recordDoc(operation.id, operation));
}
export const ROLLED_BACK_STATUS = "rolled-back";
export function coerceNumberOrNull(v) {
    return typeof v === "number" && Number.isFinite(v) ? v : null;
}
