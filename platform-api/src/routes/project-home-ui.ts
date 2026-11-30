import { fileURLToPath } from "node:url";
import express, { type RequestHandler, type Response } from "express";
import { strictRateLimit } from "@octogee/core/http/security";

const assets = fileURLToPath(new URL("../project-home/", import.meta.url));
const contentSecurityPolicy = [
  "default-src 'none'",
  "script-src 'self'",
  "style-src 'self'",
  "connect-src 'self'",
  "frame-ancestors 'none'",
  "base-uri 'none'",
  "form-action 'none'",
].join("; ");

const mfaChallengeIds = new Set([
  "mfa.validate_token.authenticate.app_error",
  "api.user.check_user_mfa.bad_code.app_error",
]);

const loopback = new Set(["localhost", "127.0.0.1", "[::1]"]);
const verifyBrowserRequest: RequestHandler = (req, res, next) => {
  if (req.get("sec-fetch-site") !== "same-origin" || req.get("x-project-home") !== "1") {
    res.status(403).json({ error: "Open Project home to sign in." });
    return;
  }
  if (!req.secure && !loopback.has(req.hostname)) {
    res.status(403).json({ error: "Use a secure connection to sign in." });
    return;
  }
  next();
};

function mattermostEndpoint(path: "login" | "logout"): string {
  const origin = new URL(process.env.MM_INTERNAL_URL || process.env.MM_URL || "");
  if (
    !["http:", "https:"].includes(origin.protocol) ||
    origin.username || origin.password || origin.pathname !== "/" ||
    origin.search || origin.hash
  ) {
    throw new Error("Mattermost must have a configured HTTP origin");
  }
  return new URL(`/api/v4/users/${path}`, origin).href;
}

const secret = (value: unknown, max: number): value is string =>
  typeof value === "string" && value.length > 0 && value.length <= max;

function loginCredentials({ login, password, mfaCode }: Record<string, unknown>) {
  if (!secret(login, 320) || !secret(password, 1024)) return null;
  if (mfaCode !== undefined && (typeof mfaCode !== "string" || !/^\d{6}$/.test(mfaCode))) return null;
  return { login_id: login, password, token: mfaCode };
}

async function replyWithSession(upstream: globalThis.Response, res: Response): Promise<void> {
  const token = upstream.headers.get("token");
  await upstream.body?.cancel();
  if (!secret(token, 4096) || !/^[a-z0-9_-]+$/i.test(token)) {
    res.status(502).json({ error: "Mattermost did not return a sign-in session." });
    return;
  }
  res.json({ token });
}

export function createProjectHomeUiRoutes(fetchMattermost: typeof fetch = fetch): express.Router {
  const router = express.Router();
  router.use((_req, res, next) => {
    res.set({
      "Cache-Control": "no-store",
      "Content-Security-Policy": contentSecurityPolicy,
      "Referrer-Policy": "no-referrer",
    });
    next();
  });
  router.post("/session", verifyBrowserRequest, strictRateLimit, async (req, res) => {
    const credentials = loginCredentials(req.body ?? {});
    if (!credentials) {
      res.status(400).json({ error: "Enter your Mattermost login and password." });
      return;
    }
    try {
      const response = await fetchMattermost(mattermostEndpoint("login"), {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(credentials),
        redirect: "error",
        signal: AbortSignal.timeout(10_000),
      });
      if (response.ok) {
        await replyWithSession(response, res);
        return;
      }
      if (response.status === 429) {
        await response.body?.cancel();
        res.status(429).json({ error: "Too many sign-in attempts. Try again shortly." });
        return;
      }
      if (response.status >= 500) {
        await response.body?.cancel();
        res.status(502).json({ error: "Mattermost sign-in is temporarily unavailable." });
        return;
      }
      const details = await response.json().catch(() => null);
      const mfaRequired = mfaChallengeIds.has(details?.id);
      res.status(401).json({
        error: mfaRequired ? "Enter a current code from your authenticator." : "Mattermost could not sign you in. Check your login and password.",
        mfaRequired,
      });
    } catch {
      res.status(502).json({ error: "Mattermost sign-in is temporarily unavailable." });
    }
  });
  router.delete("/session", verifyBrowserRequest, strictRateLimit, async (req, res) => {
    const authorization = req.get("authorization");
    if (!authorization || !/^Bearer [a-z0-9_-]{1,4096}$/i.test(authorization)) {
      res.status(401).json({ error: "A Mattermost session is required." });
      return;
    }
    try {
      const response = await fetchMattermost(mattermostEndpoint("logout"), {
        method: "POST",
        headers: { Authorization: authorization },
        redirect: "error",
        signal: AbortSignal.timeout(10_000),
      });
      await response.body?.cancel();
      if (!response.ok && response.status !== 401) {
        res.status(502).json({ error: "Mattermost could not revoke the session." });
        return;
      }
      res.sendStatus(204);
    } catch {
      res.status(502).json({ error: "Mattermost could not revoke the session." });
    }
  });
  router.use(express.static(assets, { dotfiles: "deny", etag: false, lastModified: false, cacheControl: false }));
  return router;
}
