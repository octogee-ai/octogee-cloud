import type { Request, Response } from "express";
import { expect, it, vi } from "vitest";
import { createBuilderOwnerProductReview, createRequireBuilderOwnerRebuild } from "./builder-owner-rebuild-auth.js";

it.each([
  ["no-service", 401],
  ["no-owner", 401],
  ["wrong-service", 403],
  ["operator-credential", 403],
  ["owner", 200],
] as const)("requires both narrow Product service authority and an independently verified owner: %s", async (scenario, status) => {
  const review = vi.fn(async () => scenario !== "wrong-service");
  const verifyBearer = vi.fn(async () => ({ ownerId: "actual-owner", email: null, operator: false, operatorOnly: scenario === "operator-credential" }));
  const middleware = createRequireBuilderOwnerRebuild({ review, identity: { issuers: [], verifyBearer }, log: vi.fn() });
  const req = { get: (name: string) => name === "authorization"
    ? (scenario === "no-owner" ? undefined : "Bearer user-proof")
    : (scenario === "no-service" ? undefined : "projected-proof"), body: { uid: "victim" } } as unknown as Request;
  const res = { status: vi.fn().mockReturnThis(), json: vi.fn() } as unknown as Response;
  const next = vi.fn();
  await middleware(req, res, next);
  if (status === 200) {
    expect(next).toHaveBeenCalledOnce();
    expect(req.uid).toBe("actual-owner");
    expect(req.isAdmin).toBeUndefined();
    expect(verifyBearer).toHaveBeenCalledWith("user-proof");
  } else {
    expect(res.status).toHaveBeenCalledWith(status);
    expect(next).not.toHaveBeenCalled();
  }
});

it.each([
  ["octogee-test", ["octogee-builder-owner-rebuild"], true],
  ["other", ["octogee-builder-owner-rebuild"], false],
  ["octogee-test", ["octogee-api"], false],
] as const)("limits Product credential to its namespace and audience: %s %j", async (namespace, audiences, expected) => {
  const response = { status: { authenticated: true, audiences, user: { username: `system:serviceaccount:${namespace}:octogee-product-api` } } };
  const review = vi.fn(async () => ({ stdout: JSON.stringify(response), stderr: "", code: 0 }));
  const verify = createBuilderOwnerProductReview("octogee-test", review);
  expect(await verify("projected-proof")).toBe(expected);
  expect(review).toHaveBeenCalledWith(["create", "--raw", "/apis/authentication.k8s.io/v1/tokenreviews", "-f", "-"], {
    stdin: expect.stringContaining('"audiences":["octogee-builder-owner-rebuild"]'), timeoutMs: 5000,
  });
});
