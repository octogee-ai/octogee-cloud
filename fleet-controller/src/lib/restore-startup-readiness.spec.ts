import { afterEach, describe, expect, it, vi } from "vitest";
import { probeRestoreStartupReadiness } from "./restore-startup-readiness.js";

const target = "http://127.0.0.1:3003";

afterEach(() => vi.unstubAllGlobals());

describe("isolated restore startup readiness", () => {
  it("admits only booleans and known startup enums", async () => {
    const fetch = vi.fn(async () => Response.json({
      ready: false, openclawUp: true, brokerProfilesSettled: "private",
      dashboardBridgeReady: 1, projectedTokenFresh: false,
      runtimeStatus: "booting", prelaunchState: "arbitrary private message", error: "never exported",
    }, { status: 503 }));
    vi.stubGlobal("fetch", fetch);
    await expect(probeRestoreStartupReadiness(target)).resolves.toBe(
      "startup-ready HTTP 503 ready=false openclawUp=true projectedTokenFresh=false runtimeStatus=booting",
    );
    expect(fetch).toHaveBeenCalledExactlyOnceWith(new URL(`${target}/startup-ready`), {
      method: "GET", redirect: "error", signal: expect.any(AbortSignal),
    });
  });

  it.each([
    [() => new Response("not JSON", { status: 503 }), "startup-ready probe unavailable"],
    [() => Response.json({ ready: false, ignored: "x".repeat(4_000) }, { status: 503 }), "startup-ready HTTP 503 probe unavailable"],
    [() => Response.json({ error: "private" }, { status: 500 }), "startup-ready HTTP 500"],
    [() => Response.json({ details: "private" }), "startup-ready HTTP 200 probe unavailable"],
  ] as const)("handles absent or unsuitable readiness evidence", async (response, expected) => {
    vi.stubGlobal("fetch", vi.fn(async () => response()));
    await expect(probeRestoreStartupReadiness(target)).resolves.toBe(expected);
  });

  it("ends an unanswered probe with the bounded signal and exposes no transport detail", async () => {
    vi.stubGlobal("fetch", vi.fn(async (_target: URL, { signal }: RequestInit) => new Promise<Response>((_resolve, reject) => {
      signal!.addEventListener("abort", () => reject(new Error("internal address")), { once: true });
    })));
    await expect(probeRestoreStartupReadiness(target)).resolves.toBe("startup-ready probe unavailable");
  });
});
