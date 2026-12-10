import { describe, it, expect, vi } from "vitest";
import {
  canonicalPayload,
  FLEET_HTTP_SIGNATURE_WINDOW_MS,
  gatewayScopedJobId,
  sendSignedFleetHttpWithLegacyFallback,
  signFleetHttpRequest,
  signFleetRequest,
  verifyFleetHttpRequest,
  verifyFleetRequest,
} from "./fleet-signature.js";
import { FLEET_KEY_PAIR, OTHER_FLEET_KEY_PAIR } from "./fixtures/fleet-keys.js";

const { privateKey: PRIVATE_KEY, publicKey: PUBLIC_KEY } = FLEET_KEY_PAIR;

describe("canonicalPayload", () => {
  it("joins jobId + body with a single newline separator", () => {
    expect(canonicalPayload("abc", "body")).toBe("abc\nbody");
  });

  it("preserves raw body content byte-for-byte (no trimming, no normalization)", () => {
    expect(canonicalPayload("j", "  padded  ")).toBe("j\n  padded  ");
    expect(canonicalPayload("j", "line1\nline2")).toBe("j\nline1\nline2");
  });
});

describe("signFleetRequest / verifyFleetRequest", () => {
  it("produces a stable base64url Ed25519 signature across calls", () => {
    const a = signFleetRequest(PRIVATE_KEY, "job1", "body");
    const b = signFleetRequest(PRIVATE_KEY, "job1", "body");
    expect(a).toBe(b);
    expect(a).toMatch(/^[A-Za-z0-9_-]+$/);
    expect(Buffer.from(a, "base64url")).toHaveLength(64);
  });

  it("round-trips: a signature made with the private key verifies with the public key", () => {
    const sig = signFleetRequest(PRIVATE_KEY, "job1", "{}");
    expect(verifyFleetRequest(PUBLIC_KEY, "job1", "{}", sig)).toBe(true);
  });

  it("accepts base64-wrapped PEM key material from env-style values", () => {
    const privateWrapped = Buffer.from(PRIVATE_KEY, "utf8").toString("base64");
    const publicWrapped = Buffer.from(PUBLIC_KEY, "utf8").toString("base64url");
    const sig = signFleetRequest(privateWrapped, "job1", "{}");
    expect(verifyFleetRequest(publicWrapped, "job1", "{}", sig)).toBe(true);
  });

  it("rejects a tampered body", () => {
    const sig = signFleetRequest(PRIVATE_KEY, "job1", "{}");
    expect(verifyFleetRequest(PUBLIC_KEY, "job1", '{"extra":1}', sig)).toBe(false);
  });

  it("rejects a tampered jobId", () => {
    const sig = signFleetRequest(PRIVATE_KEY, "job1", "{}");
    expect(verifyFleetRequest(PUBLIC_KEY, "job2", "{}", sig)).toBe(false);
  });

  it("rejects a signature made with a different private key", () => {
    const sig = signFleetRequest(OTHER_FLEET_KEY_PAIR.privateKey, "job1", "{}");
    expect(verifyFleetRequest(PUBLIC_KEY, "job1", "{}", sig)).toBe(false);
  });

  it("does not accept old symmetric-HMAC style material as a verifier key", () => {
    const sig = signFleetRequest(PRIVATE_KEY, "job1", "{}");
    expect(verifyFleetRequest("test-secret-do-not-use-in-prod", "job1", "{}", sig)).toBe(false);
  });

  it("rejects when the header is missing or empty", () => {
    expect(verifyFleetRequest(PUBLIC_KEY, "job1", "{}", undefined)).toBe(false);
    expect(verifyFleetRequest(PUBLIC_KEY, "job1", "{}", "")).toBe(false);
  });

  it("rejects when the header is the wrong length (pre-comparison guard)", () => {
    expect(verifyFleetRequest(PUBLIC_KEY, "job1", "{}", "deadbeef")).toBe(false);
  });

  it("rejects garbage header bytes without throwing", () => {
    expect(verifyFleetRequest(PUBLIC_KEY, "job1", "{}", "zzzz".repeat(16))).toBe(
      false,
    );
  });
});

describe("gatewayScopedJobId", () => {
  it("binds a signature to the gateway it addresses", () => {
    const rawBody = JSON.stringify({ migrationId: "m1", slug: "alice" });
    const signature = signFleetRequest(
      PRIVATE_KEY,
      gatewayScopedJobId("m1", "builder-jack"),
      rawBody,
    );

    expect(verifyFleetRequest(
      PUBLIC_KEY,
      gatewayScopedJobId("m1", "builder-jack"),
      rawBody,
      signature,
    )).toBe(true);
  });

  it("refuses the same body and signature replayed at another gateway", () => {
    const rawBody = JSON.stringify({ migrationId: "m1", slug: "alice" });
    const signature = signFleetRequest(
      PRIVATE_KEY,
      gatewayScopedJobId("m1", "builder-jack"),
      rawBody,
    );

    expect(verifyFleetRequest(
      PUBLIC_KEY,
      gatewayScopedJobId("m1", "shared-a"),
      rawBody,
      signature,
    )).toBe(false);
    expect(verifyFleetRequest(PUBLIC_KEY, "m1", rawBody, signature)).toBe(false);
  });
});

describe("signFleetHttpRequest / verifyFleetHttpRequest", () => {
  const NOW = 1_800_000_000_000;
  const rawBody = JSON.stringify({ migrationId: "m1", slug: "alice" });
  const quiesce = {
    method: "POST",
    path: "/quiesce/builder-jack",
    jobId: gatewayScopedJobId("m1", "builder-jack"),
    rawBody,
  };

  it("accepts a fresh signature for the exact method, path, job and body", () => {
    const header = signFleetHttpRequest(PRIVATE_KEY, quiesce, NOW);
    expect(verifyFleetHttpRequest(PUBLIC_KEY, quiesce, header, NOW)).toBe(true);
    expect(verifyFleetHttpRequest(PUBLIC_KEY, { ...quiesce, method: "post" }, header, NOW + 1_000)).toBe(true);
  });

  it("refuses a quiesce signature replayed on another migration route", () => {
    const header = signFleetHttpRequest(PRIVATE_KEY, quiesce, NOW);
    for (const route of ["resume", "verify", "unmount", "restore", "abort-rsync-import"]) {
      expect(verifyFleetHttpRequest(PUBLIC_KEY, { ...quiesce, path: `/${route}/builder-jack` }, header, NOW)).toBe(false);
    }
  });

  it("refuses a method mismatch", () => {
    const header = signFleetHttpRequest(PRIVATE_KEY, quiesce, NOW);
    expect(verifyFleetHttpRequest(PUBLIC_KEY, { ...quiesce, method: "PUT" }, header, NOW)).toBe(false);
  });

  it("refuses a tampered body or job", () => {
    const header = signFleetHttpRequest(PRIVATE_KEY, quiesce, NOW);
    expect(verifyFleetHttpRequest(PUBLIC_KEY, { ...quiesce, rawBody: "{}" }, header, NOW)).toBe(false);
    expect(verifyFleetHttpRequest(PUBLIC_KEY, { ...quiesce, jobId: gatewayScopedJobId("m1", "shared-a") }, header, NOW)).toBe(false);
  });

  it("refuses signatures outside the freshness window in either direction", () => {
    const header = signFleetHttpRequest(PRIVATE_KEY, quiesce, NOW);
    expect(verifyFleetHttpRequest(PUBLIC_KEY, quiesce, header, NOW + FLEET_HTTP_SIGNATURE_WINDOW_MS)).toBe(true);
    expect(verifyFleetHttpRequest(PUBLIC_KEY, quiesce, header, NOW + FLEET_HTTP_SIGNATURE_WINDOW_MS + 1)).toBe(false);
    expect(verifyFleetHttpRequest(PUBLIC_KEY, quiesce, header, NOW - FLEET_HTTP_SIGNATURE_WINDOW_MS - 1)).toBe(false);
    expect(FLEET_HTTP_SIGNATURE_WINDOW_MS).toBe(60_000);
  });

  it("refuses a re-stamped timestamp on an old signature", () => {
    const header = signFleetHttpRequest(PRIVATE_KEY, quiesce, NOW);
    const signature = header.split(".")[1];
    expect(verifyFleetHttpRequest(PUBLIC_KEY, quiesce, `${NOW + 5_000}.${signature}`, NOW + 5_000)).toBe(false);
  });

  it("refuses a document signature presented as an HTTP signature", () => {
    const documentSignature = signFleetRequest(PRIVATE_KEY, quiesce.jobId, rawBody);
    expect(verifyFleetHttpRequest(PUBLIC_KEY, quiesce, documentSignature, NOW)).toBe(false);
    expect(verifyFleetHttpRequest(PUBLIC_KEY, quiesce, `${NOW}.${documentSignature}`, NOW)).toBe(false);
  });

  it("refuses empty or CR/LF jobIds even when signed with the trusted key", () => {
    for (const badJobId of ["", "   ", "m1\ninjected", "m1\rinjected"]) {
      const bad = { ...quiesce, jobId: badJobId };
      const header = signFleetHttpRequest(PRIVATE_KEY, bad, NOW);
      expect(verifyFleetHttpRequest(PUBLIC_KEY, bad, header, NOW)).toBe(false);
    }
  });

  it("refuses missing, malformed and foreign-key headers without throwing", () => {
    expect(verifyFleetHttpRequest(PUBLIC_KEY, quiesce, undefined, NOW)).toBe(false);
    expect(verifyFleetHttpRequest(PUBLIC_KEY, quiesce, "", NOW)).toBe(false);
    expect(verifyFleetHttpRequest(PUBLIC_KEY, quiesce, "not-a-number.abc", NOW)).toBe(false);
    expect(verifyFleetHttpRequest(PUBLIC_KEY, quiesce, `${NOW}.zzzz`, NOW)).toBe(false);
    const foreign = signFleetHttpRequest(OTHER_FLEET_KEY_PAIR.privateKey, quiesce, NOW);
    expect(verifyFleetHttpRequest(PUBLIC_KEY, quiesce, foreign, NOW)).toBe(false);
  });
});

describe("sendSignedFleetHttpWithLegacyFallback", () => {
  const request = {
    method: "POST",
    path: "/fleet-state/builder-jack",
    jobId: "req-1",
    rawBody: JSON.stringify({ requestId: "req-1", gatewayId: "builder-jack" }),
  };

  it("sends v1 first and does not retry or drain on 200", async () => {
    const signatures: string[] = [];
    const drain = vi.fn(async () => undefined);
    const result = await sendSignedFleetHttpWithLegacyFallback(PRIVATE_KEY, request, async (signature) => {
      signatures.push(signature);
      return { status: 200, result: "ok", drain };
    });

    expect(result).toBe("ok");
    expect(signatures).toHaveLength(1);
    expect(verifyFleetHttpRequest(PUBLIC_KEY, request, signatures[0])).toBe(true);
    expect(drain).not.toHaveBeenCalled();
  });

  it("drains a 401 response and retries once with a legacy signature for the same jobId and body", async () => {
    const signatures: string[] = [];
    const drain = vi.fn(async () => undefined);
    const result = await sendSignedFleetHttpWithLegacyFallback(PRIVATE_KEY, request, async (signature) => {
      signatures.push(signature);
      if (verifyFleetRequest(PUBLIC_KEY, request.jobId, request.rawBody, signature)) {
        return { status: 200, result: "legacy-ok" };
      }
      return { status: 401, result: "unauthorized", drain };
    });

    expect(result).toBe("legacy-ok");
    expect(signatures).toHaveLength(2);
    expect(verifyFleetHttpRequest(PUBLIC_KEY, request, signatures[0])).toBe(true);
    expect(verifyFleetRequest(PUBLIC_KEY, request.jobId, request.rawBody, signatures[0])).toBe(false);
    expect(verifyFleetRequest(PUBLIC_KEY, request.jobId, request.rawBody, signatures[1])).toBe(true);
    expect(drain).toHaveBeenCalledTimes(1);
  });

  it.each([400, 403, 404, 500])("does not retry or drain on non-401 status %i", async (status) => {
    const drain = vi.fn(async () => undefined);
    const send = vi.fn(async () => ({ status, result: `err-${status}`, drain }));

    const result = await sendSignedFleetHttpWithLegacyFallback(PRIVATE_KEY, request, send);

    expect(result).toBe(`err-${status}`);
    expect(send).toHaveBeenCalledTimes(1);
    expect(drain).not.toHaveBeenCalled();
  });

  it("retries at most once on double 401 and returns the second 401 result", async () => {
    const drainFirst = vi.fn(async () => undefined);
    const drainSecond = vi.fn(async () => undefined);
    let calls = 0;
    const result = await sendSignedFleetHttpWithLegacyFallback(PRIVATE_KEY, request, async () => {
      calls += 1;
      return calls === 1
        ? { status: 401, result: "first-401", drain: drainFirst }
        : { status: 401, result: "second-401", drain: drainSecond };
    });

    expect(calls).toBe(2);
    expect(result).toBe("second-401");
    expect(drainFirst).toHaveBeenCalledTimes(1);
    expect(drainSecond).not.toHaveBeenCalled();
  });

  it("disables the legacy retry when FLEET_HTTP_LEGACY_SIGNATURE_FALLBACK is false or option disables it", async () => {
    const drain = vi.fn(async () => undefined);
    const send = vi.fn(async () => ({ status: 401, result: "unauthorized", drain }));

    const optionDisabled = await sendSignedFleetHttpWithLegacyFallback(
      PRIVATE_KEY,
      request,
      send,
      { allowLegacyFallback: false },
    );
    expect(optionDisabled).toBe("unauthorized");
    expect(send).toHaveBeenCalledTimes(1);
    expect(drain).not.toHaveBeenCalled();

    const prev = process.env.FLEET_HTTP_LEGACY_SIGNATURE_FALLBACK;
    process.env.FLEET_HTTP_LEGACY_SIGNATURE_FALLBACK = "false";
    try {
      send.mockClear();
      const envDisabled = await sendSignedFleetHttpWithLegacyFallback(PRIVATE_KEY, request, send);
      expect(envDisabled).toBe("unauthorized");
      expect(send).toHaveBeenCalledTimes(1);
      expect(drain).not.toHaveBeenCalled();
    } finally {
      if (prev === undefined) delete process.env.FLEET_HTTP_LEGACY_SIGNATURE_FALLBACK;
      else process.env.FLEET_HTTP_LEGACY_SIGNATURE_FALLBACK = prev;
    }
  });
});
