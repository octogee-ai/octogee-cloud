import { createHash, createPrivateKey, createPublicKey, sign, verify } from "node:crypto";
import { isValidGatewayId } from "../types/glm.js";

const PROOF_WINDOW_MS = 30_000;

export interface AgentControlRouterProof {
  gatewayId: string;
  timestamp: string;
  signature: string;
}

export function validAgentControlRouterPublicKey(key: string): boolean {
  try {
    return createPublicKey(key).asymmetricKeyType === "ed25519" && key.includes("BEGIN PUBLIC KEY");
  } catch {
    return false;
  }
}

function routerSigningKey(key: string) {
  try {
    const parsed = createPrivateKey(key);
    if (parsed.asymmetricKeyType === "ed25519") return parsed;
  } catch {
    throw new Error("AGENT_CONTROL_ROUTER_KEY must be an Ed25519 private key");
  }
  throw new Error("AGENT_CONTROL_ROUTER_KEY must be an Ed25519 private key");
}

export function assertAgentControlRouterSigningKey(key: string): void {
  routerSigningKey(key);
}

function bodySha256(body: Buffer): string {
  return createHash("sha256").update(body).digest("hex");
}

function proofPayload(body: Buffer, gatewayId: string, timestamp: string): string {
  return `v1\n${gatewayId}\n${timestamp}\n${bodySha256(body)}`;
}

function commandProofPayload(body: Buffer, command: string, timestamp: string): string {
  return `v1-mattermost-command\n${command}\n${timestamp}\n${bodySha256(body)}`;
}

export function signAgentControlRouterRequest(
  body: Buffer,
  gatewayId: string,
  timestamp: string,
  key: string,
): string {
  return sign(null, Buffer.from(proofPayload(body, gatewayId, timestamp)), routerSigningKey(key)).toString("hex");
}

export const CONTROL_UI_COMMAND = "control-ui";
export const CONTROL_UI_COMMAND_PATH = "/internal/mattermost/commands/control-ui";

export interface MattermostCommandProof {
  command: string;
  timestamp: string;
  signature: string;
}

export function signMattermostCommandRequest(
  body: Buffer,
  command: string,
  timestamp: string,
  key: string,
): string {
  return sign(null, Buffer.from(commandProofPayload(body, command, timestamp)), routerSigningKey(key)).toString("hex");
}

function freshTimestamp(timestamp: string, now: number): boolean {
  if (!/^\d+$/.test(timestamp)) return false;
  const value = Number(timestamp);
  return Number.isSafeInteger(value) && Math.abs(now - value) <= PROOF_WINDOW_MS;
}

export function verifyMattermostCommandRequest(
  body: Buffer,
  proof: MattermostCommandProof,
  key: string,
  now: number,
): boolean {
  if (!validAgentControlRouterPublicKey(key)) return false;
  if (proof.command !== CONTROL_UI_COMMAND || !freshTimestamp(proof.timestamp, now)) return false;
  if (!/^[a-f0-9]{128}$/i.test(proof.signature)) return false;
  return verify(null, Buffer.from(commandProofPayload(body, proof.command, proof.timestamp)), key, Buffer.from(proof.signature, "hex"));
}

export function verifyAgentControlRouterRequest(
  body: Buffer,
  proof: AgentControlRouterProof,
  key: string,
  now: number,
): boolean {
  if (!validAgentControlRouterPublicKey(key)) return false;
  if (!isValidGatewayId(proof.gatewayId) || !/^\d+$/.test(proof.timestamp)) return false;
  const timestamp = Number(proof.timestamp);
  if (!Number.isSafeInteger(timestamp) || Math.abs(now - timestamp) > PROOF_WINDOW_MS) return false;
  if (!/^[a-f0-9]{128}$/i.test(proof.signature)) return false;
  return verify(null, Buffer.from(proofPayload(body, proof.gatewayId, proof.timestamp)), key, Buffer.from(proof.signature, "hex"));
}
