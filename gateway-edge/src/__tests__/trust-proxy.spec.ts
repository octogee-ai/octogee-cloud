import request from "supertest";
import { afterEach, describe, expect, it } from "vitest";

const { createApp, trustProxyHopsFromEnv } = await import("../index.js");

describe("gateway-edge app trust proxy — express-rate-limit must key on the real client behind GCLB + gateway-router", () => {
  afterEach(() => {
    delete process.env.OCTOGEE_TRUST_PROXY_HOPS;
  });

  it("trusts exactly 2 hops (router socket + GCLB entry) so req.ip is the GCLB-appended client, never client-supplied XFF junk", async () => {
    const app = createApp();
    expect(app.get("trust proxy")).toBe(2);

    app.get("/__test/trust-proxy-ip", (req, res) => {
      res.json({ ip: req.ip });
    });

    const res = await request(app)
      .get("/__test/trust-proxy-ip")
      .set("X-Forwarded-For", "6.6.6.6, 203.0.113.9, 130.211.0.10");

    expect(res.status).toBe(200);
    expect(res.body.ip).toBe("203.0.113.9");
  });

  it("trusts the hop count OCTOGEE_TRUST_PROXY_HOPS sets for a deployment with a different proxy chain", async () => {
    process.env.OCTOGEE_TRUST_PROXY_HOPS = "1";
    const app = createApp();
    expect(app.get("trust proxy")).toBe(1);

    app.get("/__test/trust-proxy-ip", (req, res) => {
      res.json({ ip: req.ip });
    });

    const res = await request(app)
      .get("/__test/trust-proxy-ip")
      .set("X-Forwarded-For", "6.6.6.6, 203.0.113.9, 130.211.0.10");

    expect(res.body.ip).toBe("130.211.0.10");
  });

  it.each([
    [undefined, 2],
    ["", 2],
    [" 3 ", 3],
    ["0", 0],
  ])("reads OCTOGEE_TRUST_PROXY_HOPS=%j as %i hops", (raw, hops) => {
    expect(trustProxyHopsFromEnv(raw)).toBe(hops);
  });

  it.each(["-1", "1.5", "two", "2abc", "1e3", "99999999999999999999"])(
    "refuses OCTOGEE_TRUST_PROXY_HOPS=%j instead of guessing a hop count",
    (raw) => {
      expect(() => trustProxyHopsFromEnv(raw)).toThrow("OCTOGEE_TRUST_PROXY_HOPS must be a non-negative integer");
    },
  );

  it("fails app creation on an invalid OCTOGEE_TRUST_PROXY_HOPS", () => {
    process.env.OCTOGEE_TRUST_PROXY_HOPS = "-1";
    expect(() => createApp()).toThrow("OCTOGEE_TRUST_PROXY_HOPS must be a non-negative integer");
  });
});
