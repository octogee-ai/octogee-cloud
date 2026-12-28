import fs from "node:fs";
import path from "node:path";
import os from "node:os";
import { randomUUID } from "node:crypto";
import { WebSocket } from "ws";
import { OPENCLAW_PROTOCOL_VERSION } from "@octogee/shared/types/openclaw-wire";
import { sendWsRequest, startConnectChallengeTracker, waitForWsOpen } from "@octogee/shared/types/openclaw-wire-core";
import { OPENCLAW_EDGE_SERVICE_IDENTITY, OPENCLAW_PROVISIONER_SERVICE_IDENTITY, openClawProxyIdentityHeaders, openClawProxyOrigin } from "@octogee/shared/types/openclaw-proxy-identity";
import { userClaimOwnerUid } from "@octogee/shared/server/user-claim";
import { isIsolatedGatewayClassValue } from "@octogee/shared/types/glm";

interface BootstrapIdentity { uid: string; role: "admin" | "service" }
interface BootstrapJournal { ownerUid: string }
interface NativeProfile { id: string; role?: string | null }
type NativeRequest = <T>(method: string, params: Record<string, unknown>, options: { scopes: string[] }) => Promise<T>;

function enabled(env: NodeJS.ProcessEnv): boolean {
  return isIsolatedGatewayClassValue(env.GATEWAY_CLASS) && env.OPENCLAW_CONTROL_IDENTITY === "per-user";
}

function files(env: NodeJS.ProcessEnv) {
  if (!env.OPENCLAW_DIR || !env.GATEWAY_ID) throw new Error("Workspace identity initialization requires gateway and state directory");
  return {
    boot: path.join(env.OPENCLAW_DIR, "workspace-identity-boot"),
    ready: path.join(env.OPENCLAW_DIR, "workspace-identity-ready"),
    journal: path.join(env.OPENCLAW_DIR, "workspace-identity-bootstrap.json"),
    owner: path.join(env.OPENCLAW_DIR, "workspace-identity-owner"),
  };
}

function atomicWrite(file: string, value: string): void {
  const temp = `${file}.${randomUUID()}.tmp`;
  fs.writeFileSync(temp, value, { mode: 0o600 });
  fs.renameSync(temp, file);
}

async function readSignedInProfile(ws: WebSocket, uid: string): Promise<NativeProfile> {
  const self = await sendWsRequest({ ws, id: randomUUID(), method: "users.self", timeoutMs: 5000, params: {} }) as { profile?: Partial<NativeProfile> } | undefined;
  const profile = self?.profile;
  if (typeof profile?.id !== "string" || !profile.id) throw new Error(`OpenClaw returned no profile for ${uid}`);
  return { id: profile.id, role: profile.role ?? null };
}

async function signIn(uid: string, env: NodeJS.ProcessEnv): Promise<NativeProfile> {
  const address = Object.values(os.networkInterfaces()).flatMap(entries => entries ?? []).find(entry => !entry.internal && entry.family === "IPv4")?.address;
  if (!address) throw new Error("Workspace identity initialization requires the pod address");
  const url = new URL(env.OPENCLAW_GATEWAY_URL ?? "http://127.0.0.1:18789");
  if (!["127.0.0.1", "localhost", "[::1]"].includes(url.hostname) || url.protocol !== "http:" || url.pathname !== "/" || url.username || url.password || url.search || url.hash) throw new Error("Workspace identity initialization requires a bare loopback HTTP origin");
  url.protocol = "ws:";
  const ws = new WebSocket(url, { headers: { ...openClawProxyIdentityHeaders({ user: uid, clientAddress: address }), origin: openClawProxyOrigin(env) } });
  ws.on("error", () => {});
  const challenge = startConnectChallengeTracker(ws);
  try {
    await waitForWsOpen(ws, 5000);
    await challenge.wait(5000);
    await sendWsRequest({ ws, id: randomUUID(), method: "connect", timeoutMs: 5000, params: {
      minProtocol: OPENCLAW_PROTOCOL_VERSION, maxProtocol: OPENCLAW_PROTOCOL_VERSION,
      client: { id: "openclaw-control-ui", mode: "backend", version: "1.0.0", platform: process.platform }, role: "operator",
    } });
    return await readSignedInProfile(ws, uid);
  } finally { ws.terminate(); }
}

function recordOwnerJournal(journalPath: string, ownerUid: string): void {
  if (!fs.existsSync(journalPath)) {
    atomicWrite(journalPath, JSON.stringify({ ownerUid }));
    return;
  }
  const journal: BootstrapJournal = JSON.parse(fs.readFileSync(journalPath, "utf8"));
  if (journal.ownerUid !== ownerUid) throw new Error("Workspace identity initialization journal does not match this owner");
}

export async function bootstrapWorkspaceIdentities(args: {
  request: NativeRequest; env?: NodeJS.ProcessEnv;
  signIn?: (uid: string, env: NodeJS.ProcessEnv) => Promise<NativeProfile>;
}): Promise<void> {
  const env = args.env ?? process.env;
  if (!enabled(env)) return;
  const state = files(env);
  const ownerUid = userClaimOwnerUid(env);
  if (!ownerUid) throw new Error("Workspace identity initialization requires this user's claimed owner");
  const boot = fs.readFileSync(state.boot, "utf8");
  const identities: BootstrapIdentity[] = [
    { uid: OPENCLAW_EDGE_SERVICE_IDENTITY, role: "service" },
    { uid: OPENCLAW_PROVISIONER_SERVICE_IDENTITY, role: "service" },
    { uid: ownerUid, role: "admin" },
  ];
  recordOwnerJournal(state.journal, ownerUid);
  for (const identity of identities) {
    const profile = await (args.signIn ?? signIn)(identity.uid, env);
    if ((profile.role ?? null) !== identity.role) {
      await args.request("users.setRole", { profileId: profile.id, role: identity.role }, { scopes: ["operator.admin"] });
    }
  }
  if (fs.readFileSync(state.boot, "utf8") !== boot) throw new Error("Workspace identity boot changed during initialization");
  atomicWrite(state.ready, boot);
  atomicWrite(state.owner, ownerUid);
}
