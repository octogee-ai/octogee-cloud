import { createInterface } from "node:readline";
import { createDeviceAuthManager } from "../lib/byosub-device-auth.js";
import { realDeviceAuthDeps } from "../lib/byosub-device-auth-io.js";
import { createClaudeSsoManager } from "../lib/claude-sso-auth.js";
import { realClaudeSsoDeps } from "../lib/claude-sso-auth-io.js";
import { createGooglePlanManager } from "../lib/google-plan-auth.js";
import { realGooglePlanDeps } from "../lib/google-plan-auth-io.js";

const config = {
  openclawDir: process.argv[2],
  internalServiceKey: process.env.OPENCLAW_GATEWAY_TOKEN ?? "",
};
const managers = {
  "device-auth": createDeviceAuthManager(realDeviceAuthDeps(config)),
  "claude-sso": createClaudeSsoManager(realClaudeSsoDeps(config)),
  "google-plan": createGooglePlanManager(realGooglePlanDeps(config)),
};

type ProfileRequest = { id: number; method: "profiles"; params: [import("../lib/openclaw-profiles.js").ProfileUpdate] };
type Request = ProfileRequest | {
  id: number;
  method: keyof typeof managers;
  params: [{ action: "start" | "submit" | "status"; agentId: string; flowId: string; code: string }];
};

async function invoke(request: Request) {
  if (request.method === "profiles") {
    const { updateOpenClawProfiles } = await import("../lib/openclaw-profiles.js");
    return updateOpenClawProfiles(config.openclawDir, request.params[0]);
  }
  const { method, params: [input] } = request;
  const manager = managers[method];
  switch (input.action) {
    case "start": return manager.start(input.agentId);
    case "status": return manager.status(input.flowId);
    case "submit":
      if ("submit" in manager) return manager.submit(input.flowId, input.code);
      throw new Error("Unexpected submission");
  }
}

// Go's JSON-RPC client correlates concurrent requests over private process pipes.
// Reserve stdout for JSON-RPC even when an SDK method emits diagnostics.
console.log = console.error;
console.info = console.error;
const input = createInterface({ input: process.stdin, crlfDelay: Infinity });
const idle = setTimeout(() => input.close(), 40 * 60_000);
input.on("close", () => process.exit(0));
input.on("line", async (line) => {
  idle.refresh();
  const request: Request = JSON.parse(line);
  try {
    const value = await invoke(request);
    process.stdout.write(JSON.stringify({ id: request.id, result: { value }, error: null }) + "\n");
  } catch {
    process.stdout.write(JSON.stringify({ id: request.id, result: null, error: "sign-in unavailable" }) + "\n");
  }
});
