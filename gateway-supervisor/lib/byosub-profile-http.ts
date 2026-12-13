import { execFile } from "node:child_process";
import { promisify } from "node:util";
import type { Express } from "express";
import { isValidUsername } from "@octogee/shared/types/identity";
import { denyByosubRequest } from "./byosub-device-auth-http.js";

async function sync(owner: string, provider: string): Promise<void> {
  await promisify(execFile)("/usr/local/bin/octogee-supervisor", ["sync-subscription-profiles", owner, provider], {
    timeout: 24_000,
  });
}

// While the bundled provisioner owns port 3003, delegate only the profile
// operation to Go. No request-supplied agent IDs, secrets, or paths.
export function mountProfileSync(app: Express, key: string, run = sync) {
  let busy = false;
  app.post("/internal/byosub/reconcile", async (req, res) => {
    if (denyByosubRequest(req, res, key)) return;
    const { username, provider = "" } = req.body ?? {};
    if (typeof username !== "string" || !isValidUsername(username) ||
        !["", "openai", "anthropic", "google"].includes(provider)) {
      res.status(400).json({ error: "invalid model owner or provider" });
      return;
    }
    if (busy) {
      res.status(503).json({ error: "subscription profiles busy" });
      return;
    }
    busy = true;
    try {
      await run(username, provider);
      res.json({ ready: true });
    } catch (error) {
      if ((error as { code?: number } | undefined)?.code === 3) {
        res.status(403).json({ error: "forbidden" });
        return;
      }
      res.status(503).json({ error: "subscription profile sync failed" });
    } finally {
      busy = false;
    }
  });
}
