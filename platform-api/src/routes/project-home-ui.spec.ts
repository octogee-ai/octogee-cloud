import express from "express";
import request from "supertest";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { createProjectHomeUiRoutes } from "./project-home-ui.js";

const fetchMattermost = vi.fn<typeof fetch>();
const login = { login: "teammate", password: "test-password" };
const browserHeaders = { "Sec-Fetch-Site": "same-origin", "X-Project-Home": "1", Host: "localhost" };
const token = "mock-user-session";

function app() {
  const application = express();
  application.use(express.json());
  application.use("/project-home", createProjectHomeUiRoutes(fetchMattermost));
  return application;
}

describe("stock project home UI", () => {
  beforeEach(() => {
    fetchMattermost.mockReset();
    vi.stubEnv("MM_INTERNAL_URL", "http://mattermost.local:8065");
  });
  afterEach(() => {
    vi.unstubAllEnvs();
  });

  it("redirects to the asset base and serves the project home with a restrictive CSP", async () => {
    const application = app();
    await request(application).get("/project-home").expect(301).expect("Location", "/project-home/");
    const page = await request(application).get("/project-home/").expect(200).expect("Content-Type", /text\/html/);
    expect(page.text).toContain("Sign in to your projects");
    expect(page.headers["content-security-policy"]).toContain("connect-src 'self'");
    expect(page.headers["content-security-policy"]).toContain("form-action 'none'");
    await request(application).get("/project-home/project-home.js").expect(200).expect("Content-Type", /javascript/);
    await request(application).get("/project-home/project-home.css").expect(200).expect("Content-Type", /text\/css/);
  });

  it("exchanges the caller's credentials only with configured Mattermost and returns an uncacheable bearer", async () => {
    fetchMattermost.mockResolvedValueOnce(new Response(null, {
      headers: { Token: token, "Set-Cookie": "MMSESSION=unexpected" },
    }));
    const result = await request(app()).post("/project-home/session").set(browserHeaders).send(login)
      .expect(200).expect("Cache-Control", "no-store");
    expect(result.body).toEqual({ token });
    expect(result.headers["set-cookie"]).toBeUndefined();
    expect(fetchMattermost).toHaveBeenCalledWith("http://mattermost.local:8065/api/v4/users/login", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ login_id: login.login, password: login.password }),
      redirect: "error",
      signal: expect.any(AbortSignal),
    });
  });

  it("rejects cross-origin browser requests and plaintext external hosts before forwarding credentials", async () => {
    await request(app()).post("/project-home/session")
      .set({ ...browserHeaders, "Sec-Fetch-Site": "same-site" }).send(login).expect(403);
    await request(app()).post("/project-home/session")
      .set({ ...browserHeaders, Host: "public.example.test" }).send(login).expect(403);
    expect(fetchMattermost).not.toHaveBeenCalled();
  });

  it("recognizes a Mattermost MFA challenge and forwards a submitted code", async () => {
    fetchMattermost.mockResolvedValueOnce(Response.json({
      id: "mfa.validate_token.authenticate.app_error", message: "Debug detail",
    }, { status: 401 }));
    const application = app();
    const challenge = await request(application).post("/project-home/session").set(browserHeaders).send(login).expect(401);
    expect(challenge.body).toMatchObject({ mfaRequired: true });
    expect(challenge.text).not.toContain("Debug detail");

    fetchMattermost.mockResolvedValueOnce(new Response(null, { headers: { Token: token } }));
    await request(application).post("/project-home/session").set(browserHeaders)
      .send({ ...login, mfaCode: "123456" }).expect(200);
    expect(fetchMattermost.mock.calls.at(-1)?.[1]?.body).toBe(JSON.stringify({
      login_id: login.login, password: login.password, token: "123456",
    }));
  });

  it("revokes the user bearer through Mattermost without returning upstream headers", async () => {
    fetchMattermost.mockResolvedValueOnce(Response.json({ status: "OK" }));
    await request(app()).delete("/project-home/session").set(browserHeaders)
      .set("Authorization", `Bearer ${token}`).expect(204).expect("Cache-Control", "no-store");
    expect(fetchMattermost).toHaveBeenCalledWith("http://mattermost.local:8065/api/v4/users/logout", {
      method: "POST",
      headers: { Authorization: `Bearer ${token}` },
      redirect: "error",
      signal: expect.any(AbortSignal),
    });
  });
});
