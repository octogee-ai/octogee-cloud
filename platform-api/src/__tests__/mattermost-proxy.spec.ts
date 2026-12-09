import { describe, it, expect, beforeEach, vi } from "vitest";
import express, { type NextFunction, type Request, type Response } from "express";
import request from "supertest";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";

vi.hoisted(() => {
  process.env.API_PUBLIC_URL = "https://api.octogee.test";
});
vi.mock("@octogee/core/http/auth", () => ({
  requireActiveAccount: (_req: Request, _res: Response, next: NextFunction) => next(),
  requireAuthenticatedUid: (req: Request, _res: Response, next: NextFunction) => {
    req.uid = req.get("x-test-uid");
    next();
  },
}));

import {
  createMattermostMintRoutes,
  createMmRestProxyHandler,
  isAllowedMmRestRequest,
  isCreatePostRequest,
  setMmCredsCache,
  mmCredsCache,
  MM_CREDS_CACHE_MAX,
} from "../routes/mattermost-proxy.js";

function mockRes() {
  const res = {
    statusCode: 0,
    body: undefined as unknown,
    status(code: number) {
      this.statusCode = code;
      return this;
    },
    json(payload: unknown) {
      this.body = payload;
      return this;
    },
  };
  return res as unknown as Response & { statusCode: number; body: unknown };
}

describe("mmRestProxyHandler — fail-closed on misconfiguration", () => {
  it("returns 502 when MM_INTERNAL_URL is unset (no env in the test runner)", () => {
    const res = mockRes();
    createMmRestProxyHandler(createDocumentFixtureStore({}))({ method: "GET", url: "/api/v4/users/me", headers: {} } as Request, res);
    expect(res.statusCode).toBe(502);
    expect(res.body).toMatchObject({ error: expect.stringContaining("misconfigured") });
  });

  it("returns 403 for disallowed Mattermost REST routes before forwarding", () => {
    const res = mockRes();
    createMmRestProxyHandler(createDocumentFixtureStore({}))({ method: "POST", url: "/api/v4/commands", headers: {} } as Request, res);
    expect(res.statusCode).toBe(403);
    expect(res.body).toEqual({ error: "Forbidden Mattermost API route" });
  });
});

describe("isAllowedMmRestRequest — strict /api/v4/* allowlist", () => {
  const ID = "a1b2c3d4e5f6g7h8i9j0k1l2m3";

  it.each([
    ["GET", "/api/v4/users/me"],
    ["GET", "/api/v4/users/me?include=teams"],
    ["GET", "/api/v4/users/me/teams"],
    ["GET", `/api/v4/users/me/teams/${ID}/channels`],
    ["GET", `/api/v4/users/me/teams/${ID}/channels/members`],
    ["GET", "/api/v4/users/me/preferences"],
    ["PUT", `/api/v4/users/${ID}/preferences`],
    ["POST", `/api/v4/users/${ID}/preferences/delete`],
    ["GET", `/api/v4/users/${ID}`],
    ["GET", "/api/v4/users/username/lin-coach"],
    ["POST", "/api/v4/users/ids"],
    ["POST", "/api/v4/users/status/ids"],
    ["PUT", "/api/v4/users/me/status"],
    ["PUT", `/api/v4/users/${ID}/status`],
    ["GET", `/api/v4/users/${ID}/image?_=123`],
    ["DELETE", `/api/v4/users/${ID}/posts/${ID}/reactions/+1`],
    ["POST", "/api/v4/channels/direct"],
    ["GET", `/api/v4/channels/${ID}/posts?page=0&per_page=60`],
    ["GET", `/api/v4/channels/${ID}/members/${ID}`],
    ["DELETE", `/api/v4/channels/${ID}/members/${ID}`],
    ["PUT", `/api/v4/channels/${ID}/members/${ID}/notify_props`],
    ["POST", "/api/v4/channels/members/me/view"],
    ["POST", "/api/v4/posts"],
    ["GET", `/api/v4/posts/${ID}`],
    ["PUT", `/api/v4/posts/${ID}/patch`],
    ["DELETE", `/api/v4/posts/${ID}`],
    ["GET", `/api/v4/posts/${ID}/thread`],
    ["GET", `/api/v4/posts/${ID}/files/info`],
    ["POST", `/api/v4/posts/${ID}/actions/confirm_1`],
    ["POST", "/api/v4/files"],
    ["GET", `/api/v4/files/${ID}`],
    ["GET", `/api/v4/files/${ID}/thumbnail`],
    ["GET", `/api/v4/files/${ID}/preview`],
    ["GET", `/api/v4/files/${ID}/info`],
    ["POST", "/api/v4/reactions"],
    ["GET", "/api/v4/emoji?page=0&per_page=200"],
    ["GET", `/api/v4/emoji/${ID}/image`],
  ])("allows %s %s", (method, url) => {
    expect(isAllowedMmRestRequest(method, url)).toBe(true);
  });

  it.each([
    ["GET", "/api/v4/users"],
    ["GET", "/api/v4/users?page=0&per_page=20&active=true"],
    ["POST", "/api/v4/users/search"],
    ["GET", "/api/v4/users/autocomplete"],
    ["GET", "/api/v4/users/stats"],
    ["GET", "/api/v4/users/known"],
    ["POST", "/api/v4/users"],
    ["POST", `/api/v4/users/${ID}/tokens`],
    ["PUT", `/api/v4/users/${ID}/roles`],
    ["GET", "/api/v4/commands"],
    ["POST", "/api/v4/commands"],
    ["PUT", `/api/v4/commands/${ID}`],
    ["DELETE", `/api/v4/commands/${ID}`],
    ["GET", "/api/v4/hooks/incoming"],
    ["POST", "/api/v4/hooks/incoming"],
    ["POST", "/api/v4/hooks/outgoing"],
    ["GET", "/api/v4/config"],
    ["GET", "/api/v4/system/ping"],
    ["POST", "/api/v4/bots"],
    ["GET", "/api/v4/teams"],
    ["POST", "/api/v4/teams"],
    ["DELETE", "/api/v4/users/me"],
    ["GET", "/api/v4/users/me/../../commands"],
    ["GET", "/api/v4/users/me%2f..%2fcommands"],
    ["GET", "/api/v4/users//me"],
    ["GET", "/other/path"],
    [undefined, "/api/v4/users/me"],
    ["GET", undefined],
  ])("blocks %s %s", (method, url) => {
    expect(isAllowedMmRestRequest(method, url)).toBe(false);
  });
});

describe("isCreatePostRequest — which proxied calls feed the user-DM notifier", () => {
  it("matches only POST /api/v4/posts, with or without a query string", () => {
    expect(isCreatePostRequest("POST", "/api/v4/posts")).toBe(true);
    expect(isCreatePostRequest("POST", "/api/v4/posts?set_online=true")).toBe(true);
    expect(isCreatePostRequest("GET", "/api/v4/posts")).toBe(false);
    expect(isCreatePostRequest("POST", "/api/v4/posts/abc/reactions")).toBe(false);
    expect(isCreatePostRequest("POST", "/api/v4/channels/direct")).toBe(false);
    expect(isCreatePostRequest(undefined, undefined)).toBe(false);
  });
});

describe("mmCredsCache — bounded on the cluster singleton", () => {
  beforeEach(() => mmCredsCache.clear());

  it("never grows past MM_CREDS_CACHE_MAX, evicting oldest-inserted first", () => {
    const future = Date.now() + 60_000;
    for (let i = 0; i < MM_CREDS_CACHE_MAX + 250; i++) {
      setMmCredsCache(`uid-${i}`, { mmToken: "t", mmUserId: "u", expiresAt: future });
    }
    expect(mmCredsCache.size).toBeLessThanOrEqual(MM_CREDS_CACHE_MAX);
    
    expect(mmCredsCache.has(`uid-${MM_CREDS_CACHE_MAX + 249}`)).toBe(true);
    expect(mmCredsCache.has("uid-0")).toBe(false);
  });

  it("drops expired entries before evicting live ones on overflow", () => {
    const past = Date.now() - 1;
    const future = Date.now() + 60_000;
    
    for (let i = 0; i < MM_CREDS_CACHE_MAX; i++) {
      setMmCredsCache(`stale-${i}`, { mmToken: "t", mmUserId: "u", expiresAt: past });
    }
    
    setMmCredsCache("fresh", { mmToken: "t", mmUserId: "u", expiresAt: future });
    expect(mmCredsCache.has("fresh")).toBe(true);
    expect(mmCredsCache.size).toBeLessThanOrEqual(MM_CREDS_CACHE_MAX);
  });
});

describe("Mattermost credential mint", () => {
  const MM_USER_ID = "u".repeat(26);

  beforeEach(() => mmCredsCache.clear());

  function mint(documents: Record<string, Record<string, unknown>>, uid: string) {
    const app = express();
    app.use("/mint", createMattermostMintRoutes(createDocumentFixtureStore(documents)));
    return request(app).post("/mint").set("x-test-uid", uid);
  }

  it("returns the user's own Mattermost user and personal token", async () => {
    const res = await mint({
      "users/uid-mira": { mattermost: { userId: MM_USER_ID } },
      "users/uid-mira/secrets/mattermost": { personalToken: "mira-pat" },
    }, "uid-mira");

    expect(res.status).toBe(200);
    expect(res.body).toEqual({ mmUrl: "https://api.octogee.test", mmToken: "mira-pat", mmUserId: MM_USER_ID });
  });

  it("reports chat as not provisioned without a stored personal token", async () => {
    const res = await mint({ "users/uid-mira": { mattermost: { userId: MM_USER_ID } } }, "uid-mira");

    expect(res.status).toBe(502);
    expect(res.body).toEqual({ error: "Chat not provisioned" });
  });

  it("reports the credential lookup as unavailable when the stored token is malformed", async () => {
    const res = await mint({
      "users/uid-mira": { mattermost: { userId: MM_USER_ID } },
      "users/uid-mira/secrets/mattermost": { personalToken: 42 },
    }, "uid-mira");

    expect(res.status).toBe(503);
    expect(res.body).toEqual({ error: "Credential lookup unavailable" });
  });
});
