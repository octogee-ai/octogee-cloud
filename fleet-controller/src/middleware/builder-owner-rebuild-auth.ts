import type { RequestHandler } from "express";
import type { IdentityProvider } from "@octogee/core/identity-provider";
import type { KubectlSubprocess } from "../fleet-ingress.js";

const AUDIENCE = "octogee-builder-owner-rebuild";

export function createBuilderOwnerProductReview(namespace: string, runKubectl: KubectlSubprocess) {
  return async (token: string): Promise<boolean> => {
    const response = await runKubectl(["create", "--raw", "/apis/authentication.k8s.io/v1/tokenreviews", "-f", "-"], {
      stdin: JSON.stringify({ apiVersion: "authentication.k8s.io/v1", kind: "TokenReview", spec: { token, audiences: [AUDIENCE] } }),
      timeoutMs: 5_000,
    });
    if (response.code !== 0) throw new Error("Builder owner Product TokenReview failed");
    const { status } = JSON.parse(response.stdout) as {
      status?: { authenticated?: unknown; audiences?: unknown; user?: { username?: string }; error?: unknown };
    };
    return status?.authenticated === true && !status.error &&
      Array.isArray(status.audiences) && status.audiences.includes(AUDIENCE) &&
      status.user?.username === `system:serviceaccount:${namespace}:octogee-product-api`;
  };
}

export function createRequireBuilderOwnerRebuild(input: {
  identity: IdentityProvider;
  review: (token: string) => Promise<boolean>;
  log: (message: string) => void;
}): RequestHandler {
  return async (req, res, next) => {
    const product = req.get("x-octogee-owner-rebuild-service");
    const owner = req.get("authorization");
    if (!product || product.length > 8192 || !owner?.startsWith("Bearer ")) {
      res.status(401).json({ error: "Owner and Product credentials are required" });
      return;
    }
    let trusted: boolean;
    try {
      trusted = await input.review(product);
    } catch {
      input.log("[builder-owner-rebuild] Product identity review unavailable");
      res.status(503).json({ error: "Owner rebuild authorization unavailable" });
      return;
    }
    if (!trusted) {
      res.status(403).json({ error: "Product authority is required" });
      return;
    }
    try {
      const identity = await input.identity.verifyBearer(owner.slice(7));
      if (identity.operatorOnly || identity.operator || !identity.ownerId || identity.ownerId.includes("/")) {
        res.status(403).json({ error: "A customer owner identity is required" });
        return;
      }
      req.uid = identity.ownerId;
    } catch {
      res.status(401).json({ error: "Invalid owner credential" });
      return;
    }
    next();
  };
}
