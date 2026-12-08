import { isBlobObjectVersion } from "@octogee/shared/types/fleet-broker";
import { Router } from "express";
import { MANIFEST_OBJECT_SUFFIX } from "@octogee/core/workspace-manifest";
import { readFreshRebuildRestoreSubject } from "./fresh-runtime-stores.js";
import { requireAssignedSlug } from "./auth.js";
import type { ResolvedFleetBrokerRouteDeps } from "./deps.js";
import { finiteNonNegative, objectBody, runBrokered } from "./shared.js";

const BLOB_SYNC_MAX_SIZE = 100 * 1024 * 1024;

function validBlobRelativePath(value: unknown): string {
  if (typeof value !== "string") return "";
  const p = value.trim();
  if (p.length === 0 || p.length > 1024) return "";
  if (p.startsWith("/") || p.includes("\\") || p.includes("\0")) return "";
  const parts = p.split("/");
  if (parts.some((part) => part.length === 0 || part === "." || part === ".." || part.startsWith("."))) {
    return "";
  }
  if (parts[0] === "runtime-state") return "";
  return p;
}

function validGenerationPrecondition(value: unknown): string | null {
  if (typeof value !== "string" || !/^(?:\d{1,20}|"[a-f0-9]{32}(?:-\d+)?")$/u.test(value)) return null;
  return value;
}

function validContentType(value: unknown): string {
  if (typeof value !== "string") return "application/octet-stream";
  const p = value.trim();
  if (p.length === 0 || p.length > 200 || /[\r\n]/.test(p)) {
    return "application/octet-stream";
  }
  return p;
}

function gcsPathForBlob(slug: string, relativePath: string): string {
  return `customers/${slug}/${relativePath}`;
}

function gcsPathForWorkspaceManifest(slug: string): string {
  return `customers/${slug}/${MANIFEST_OBJECT_SUFFIX}`;
}

function installWorkspaceManifestRoutes(
  router: Router,
  deps: ResolvedFleetBrokerRouteDeps,
): void {
  const { createBlobSignedUrl } = deps;

  router.post("/blob/manifest/read-url", async (req, res) => {
    const assigned = await requireAssignedSlug(deps.store, req, res);
    if (!assigned) return;
    const project = objectBody(req).projectSlug;
    if (project !== undefined && (typeof project !== "string" || !/^[a-z0-9][a-z0-9-]*$/u.test(project))) {
      res.status(400).json({ error: "invalid_project" }); return;
    }
    await runBrokered(res, async () => {
      const signed = await createBlobSignedUrl({
        gcsPath: project ? `customers/${assigned.slug}/projects/${project}/${MANIFEST_OBJECT_SUFFIX}` : gcsPathForWorkspaceManifest(assigned.slug),
        action: "read",
      });
      res.json(signed);
    });
  });

  router.post("/blob/manifest/write-url", async (req, res) => {
    const assigned = await requireAssignedSlug(deps.store, req, res);
    if (!assigned) return;
    const precondition = validGenerationPrecondition(objectBody(req).ifGenerationMatch);
    if (precondition === null) {
      res.status(400).json({ error: "invalid_generation" });
      return;
    }
    await runBrokered(res, async () => {
      const signed = await createBlobSignedUrl({
        gcsPath: gcsPathForWorkspaceManifest(assigned.slug),
        action: "write",
        contentType: "application/json",
        ifGenerationMatch: precondition,
      });
      res.json(signed);
    });
  });

}

function installBlobMaterializationRoute(router: Router, deps: ResolvedFleetBrokerRouteDeps): void {
  router.post("/blob/project/upload-url", async (req, res) => {
    const assigned = await requireAssignedSlug(deps.store, req, res);
    if (!assigned) return;
    const body = objectBody(req);
    const { projectSlug, sha256, size, md5Hash } = body;
    if (typeof projectSlug !== "string" || !/^[a-z0-9][a-z0-9-]*$/u.test(projectSlug) ||
      typeof sha256 !== "string" || !/^[a-f0-9]{64}$/u.test(sha256) ||
      typeof size !== "number" || !Number.isSafeInteger(size) || size < 0 || size > 512 * 1024 * 1024 ||
      typeof md5Hash !== "string" || !/^[A-Za-z0-9+/]{22}==$/u.test(md5Hash)) {
      res.status(400).json({ error: "invalid_project_asset" }); return;
    }
    await runBrokered(res, async () => {
      res.json(await deps.createBlobSignedUrl({
        gcsPath: `customers/${assigned.slug}/projects/${projectSlug}/.objects/${sha256}`,
        action: "write", contentType: validContentType(body.mimeType), ifGenerationMatch: 0,
        contentMd5: md5Hash, contentLength: size,
      }));
    });
  });
  router.post("/blob/materialization/manifest/read-url", async (req, res) => {
    const assigned = await requireAssignedSlug(deps.store, req, res, true);
    if (!assigned) return;
    const project = objectBody(req).projectSlug;
    if (typeof project !== "string" || !/^[a-z0-9][a-z0-9-]*$/u.test(project)) {
      res.status(400).json({ error: "invalid_project" }); return;
    }
    await runBrokered(res, async () => {
      const signed = await deps.createBlobSignedUrl({ gcsPath: `customers/${assigned.slug}/projects/${project}/${MANIFEST_OBJECT_SUFFIX}`, action: "read" });
      res.json(signed);
    });
  });
  router.post("/blob/materialization/read-url", async (req, res) => {
    const body = objectBody(req);
    const workspace = body.workspace === true;
    const assigned = await requireAssignedSlug(deps.store, req, res, !workspace, (bound, slug) => readFreshRebuildRestoreSubject(deps.store, bound, slug));
    if (!assigned) return;
    const relativePath = validBlobRelativePath(body.path);
    const size = body.size;
    const sha256 = body.sha256;
    if (sha256 !== undefined && (typeof sha256 !== "string" || !/^[a-f0-9]{64}$/u.test(sha256))) {
      res.status(400).json({ error: "invalid_materialization" }); return;
    }
    const project = /^projects\/([a-z0-9][a-z0-9-]*)\/.+/u.exec(relativePath)?.[1];
    if (!relativePath || (!workspace && !project) || typeof size !== "number" || !Number.isSafeInteger(size) || size < 0 || size > 512 * 1024 * 1024) {
      res.status(400).json({ error: "invalid_materialization" }); return;
    }
    await runBrokered(res, async () => {
      const repoPrefix = workspace ? `customers/${assigned.slug}` : `customers/${assigned.slug}/projects/${project}`;
      const gcsPath = sha256 ? `${repoPrefix}/.objects/${sha256}` : gcsPathForBlob(assigned.slug, relativePath);
      const metadata = await deps.readBlobMetadata(gcsPath);
      const generation = typeof metadata.generation === "string" ? metadata.generation : "";
      const objectSize = typeof metadata.size === "string" && /^(0|[1-9]\d*)$/u.test(metadata.size) ? Number(metadata.size) : NaN;
      const md5Hash = typeof metadata.md5Hash === "string" ? metadata.md5Hash : "";
      if (!isBlobObjectVersion(generation, metadata.storage) || objectSize !== size || !/^[A-Za-z0-9+/]{22}==$/u.test(md5Hash)) {
        res.status(409).json({ error: "blob_identity_changed" }); return;
      }
      const download = await deps.createBlobSignedUrl({ gcsPath, action: "read", generation });
      res.json({ download, generation, size, md5Hash });
    });
  });
}

export function installBlobRoutes(router: Router, deps: ResolvedFleetBrokerRouteDeps): void {
  const { createBlobSignedUrl } = deps;

  router.post("/blob/download-url", async (req, res) => {
    const assigned = await requireAssignedSlug(deps.store, req, res);
    if (!assigned) return;
    const relativePath = validBlobRelativePath(objectBody(req).path);
    if (!relativePath) {
      res.status(400).json({ error: "invalid_path" });
      return;
    }
    await runBrokered(res, async () => {
      const signed = await createBlobSignedUrl({
        gcsPath: gcsPathForBlob(assigned.slug, relativePath),
        action: "read",
      });
      res.json(signed);
    });
  });

  router.post("/blob/upload-url", async (req, res) => {
    const assigned = await requireAssignedSlug(deps.store, req, res);
    if (!assigned) return;
    const body = objectBody(req);
    const relativePath = validBlobRelativePath(body.path);
    if (!relativePath || ((process.env.BLOB_STORE_BACKEND ?? "s3") === "s3" && relativePath.split("/")[0] === "projects")) {
      res.status(400).json({ error: "invalid_path" });
      return;
    }
    const size = finiteNonNegative(body.size);
    if (size === null || size > BLOB_SYNC_MAX_SIZE) {
      res.status(400).json({ error: "invalid_size" });
      return;
    }
    await runBrokered(res, async () => {
      const signed = await createBlobSignedUrl({
        gcsPath: gcsPathForBlob(assigned.slug, relativePath),
        action: "write",
        contentType: validContentType(body.mimeType),
      });
      res.json(signed);
    });
  });

  installWorkspaceManifestRoutes(router, deps);
  installBlobMaterializationRoute(router, deps);
}
