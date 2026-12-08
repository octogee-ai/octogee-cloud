import * as http from "node:http";
import * as path from "node:path";
export const SURGE_OPENCLAW_PROCESS_SOCKET_FILE = ".surge-openclaw-process-gate.sock";
export const SURGE_OPENCLAW_PROCESS_SUPERVISOR_ACTIONS = [
    "status",
    "hold",
    "rehold",
    "rehold-released-target",
    "claim",
    "finalize-cancellation",
    "release-target",
    "hold-normal",
    "migrate-builder-stores",
    "hydrate",
    "permit",
    "permit-normal",
    "resume",
    "unreserve",
    "settle",
];
export function isSurgeOpenClawProcessSupervisorAction(value) {
    return typeof value === "string" &&
        SURGE_OPENCLAW_PROCESS_SUPERVISOR_ACTIONS.includes(value);
}
export function surgeOpenClawProcessActionNamesMigration(action) {
    return action === "hold" || action === "rehold" || action === "claim" ||
        action === "rehold-released-target" ||
        action === "finalize-cancellation" || action === "release-target" || action === "hydrate" || action === "permit" ||
        action === "resume" || action === "unreserve";
}
function isRecord(value) {
    return value !== null && typeof value === "object" && !Array.isArray(value);
}
export function requireSurgeOpenClawProcessString(value, name) {
    if (typeof value !== "string" || !value.trim() || value.length > 512) {
        throw new Error(`surge OpenClaw process gate has invalid ${name}`);
    }
    return value;
}
function validateOptionalString(value, name) {
    if (value === undefined)
        return undefined;
    return requireSurgeOpenClawProcessString(value, name);
}
const ROLES = ["normal", "source", "target"];
const MODES = ["held", "permitted"];
const PHASES = [
    "held",
    "stopping",
    "completing",
    "cancelling",
    "starting",
    "running",
];
function parseEnum(value, allowed, name) {
    if (!allowed.includes(value)) {
        throw new Error(`surge OpenClaw process gate has invalid ${name}`);
    }
    return value;
}
function parseMigrationIdentity(value, role) {
    const migrationId = validateOptionalString(value.migrationId, "migrationId");
    const slug = validateOptionalString(value.slug, "slug");
    const targetPodUid = validateOptionalString(value.targetPodUid, "targetPodUid");
    const named = migrationId !== undefined || slug !== undefined || targetPodUid !== undefined;
    if (role === "normal" && named) {
        throw new Error("normal surge OpenClaw process gate cannot name a migration");
    }
    if (role !== "normal" && (!migrationId || !slug || !targetPodUid)) {
        throw new Error("migration surge OpenClaw process gate is missing migration identity");
    }
    return {
        ...(migrationId ? { migrationId } : {}),
        ...(slug ? { slug } : {}),
        ...(targetPodUid ? { targetPodUid } : {}),
    };
}
function parseTerminalTarget(value, role) {
    if (value.terminalTarget === undefined)
        return undefined;
    if (role !== "normal" || !isRecord(value.terminalTarget)) {
        throw new Error("surge OpenClaw process gate has invalid terminal target");
    }
    if (value.terminalTarget.completionStarted !== undefined && typeof value.terminalTarget.completionStarted !== "boolean") {
        throw new Error("surge OpenClaw process gate has invalid terminal completion state");
    }
    return {
        migrationId: requireSurgeOpenClawProcessString(value.terminalTarget.migrationId, "terminalTarget.migrationId"),
        slug: requireSurgeOpenClawProcessString(value.terminalTarget.slug, "terminalTarget.slug"),
        targetPodUid: requireSurgeOpenClawProcessString(value.terminalTarget.targetPodUid, "terminalTarget.targetPodUid"),
        ...(value.terminalTarget.completionStarted !== undefined ? { completionStarted: value.terminalTarget.completionStarted } : {}),
    };
}
function assertModePhaseCoherent(mode, phase) {
    if (mode === "held" && phase === "running") {
        throw new Error("held surge OpenClaw process gate cannot be running");
    }
    if (mode === "permitted" && (phase === "held" ||
        phase === "stopping" ||
        phase === "completing" ||
        phase === "cancelling")) {
        throw new Error("permitted surge OpenClaw process gate has invalid phase");
    }
}
export function parseSurgeOpenClawProcessGateState(value) {
    if (!isRecord(value) || value.version !== 1) {
        throw new Error("surge OpenClaw process gate is malformed");
    }
    const podUid = requireSurgeOpenClawProcessString(value.podUid, "podUid");
    const role = parseEnum(value.role, ROLES, "role");
    const mode = parseEnum(value.mode, MODES, "mode");
    const phase = parseEnum(value.phase, PHASES, "phase");
    const terminalTarget = parseTerminalTarget(value, role);
    if (value.completionStarted !== undefined && (role !== "target" || typeof value.completionStarted !== "boolean")) {
        throw new Error("surge OpenClaw process gate has invalid completion state");
    }
    assertModePhaseCoherent(mode, phase);
    return {
        version: 1,
        podUid,
        role,
        mode,
        phase,
        ...parseMigrationIdentity(value, role),
        ...(typeof value.completionStarted === "boolean" ? { completionStarted: value.completionStarted } : {}),
        ...(terminalTarget ? { terminalTarget } : {}),
    };
}
export function assertSurgeOpenClawProcessRequest(input) {
    requireSurgeOpenClawProcessString(input.podUid, "podUid");
    requireSurgeOpenClawProcessString(input.migrationId, "migrationId");
    requireSurgeOpenClawProcessString(input.slug, "slug");
    requireSurgeOpenClawProcessString(input.targetPodUid, "targetPodUid");
}
export function surgeOpenClawProcessSocketPath(openclawDir) {
    return path.join(openclawDir, SURGE_OPENCLAW_PROCESS_SOCKET_FILE);
}
function parseSupervisorResponse(statusCode, response) {
    let parsed;
    try {
        parsed = response ? JSON.parse(response) : null;
    }
    catch {
        throw new Error("surge OpenClaw process supervisor returned invalid JSON");
    }
    if (statusCode !== 200) {
        throw new Error(isRecord(parsed) && typeof parsed.error === "string"
            ? parsed.error
            : `surge OpenClaw process supervisor returned HTTP ${statusCode ?? 0}`);
    }
    return parseSurgeOpenClawProcessGateState(parsed);
}
function collectSupervisorResponse(res, resolve, reject) {
    let response = "";
    res.setEncoding("utf8");
    res.on("data", (chunk) => { response += chunk; });
    res.on("end", () => {
        try {
            resolve(parseSupervisorResponse(res.statusCode, response));
        }
        catch (error) {
            reject(error);
        }
    });
}
// Mutations take no deadline: abandoning one loses the transition it applies.
export const SURGE_OPENCLAW_PROCESS_READ_TIMEOUT_MS = 5_000;
export function createSurgeOpenClawProcessSupervisorClient(openclawDir, deps = {}) {
    const socketPath = deps.socketPath ?? surgeOpenClawProcessSocketPath(openclawDir);
    const call = (input, timeoutMs) => {
        if (!isSurgeOpenClawProcessSupervisorAction(input.action)) {
            return Promise.reject(new Error("invalid surge OpenClaw process supervisor action"));
        }
        const body = JSON.stringify(input);
        const request = deps.request ?? http.request;
        return new Promise((resolve, reject) => {
            const req = request({
                socketPath,
                agent: false,
                path: "/",
                method: "POST",
                headers: {
                    "content-type": "application/json",
                    "content-length": Buffer.byteLength(body),
                },
            }, (res) => collectSupervisorResponse(res, resolve, reject));
            if (timeoutMs !== undefined) {
                req.setTimeout(timeoutMs, () => {
                    req.destroy(new Error(`surge OpenClaw process supervisor ${input.action} timed out after ${timeoutMs}ms`));
                });
            }
            req.once("error", reject);
            req.end(body);
        });
    };
    return {
        status: (options) => call({ action: "status" }, options?.timeoutMs ?? SURGE_OPENCLAW_PROCESS_READ_TIMEOUT_MS),
        migrateUserStores: (expectedPodUid) => call({ action: "migrate-builder-stores", expectedPodUid }),
        hold: (input) => call({ action: "hold", ...input }),
        rehold: (input) => call({ action: "rehold", ...input }),
        reholdReleasedTarget: (input) => call({ action: "rehold-released-target", ...input }),
        claimTargetCompletion: (input) => call({ action: "claim", ...input }),
        finalizeTargetCancellation: (input) => call({ action: "finalize-cancellation", ...input }),
        releaseTarget: (input) => call({ action: "release-target", ...input }),
        holdNormal: () => call({ action: "hold-normal" }),
        hydrate: (input) => call({ action: "hydrate", ...input }),
        permitNormal: (options) => call({
            action: "permit-normal",
            ...(options?.awaitReady === false ? { awaitReady: false } : {}),
        }),
        permit: (input) => call({ action: "permit", ...input }),
        resume: (input) => call({ action: "resume", ...input }),
        unreserve: (input) => call({ action: "unreserve", ...input }),
        settle: () => call({ action: "settle" }),
    };
}
