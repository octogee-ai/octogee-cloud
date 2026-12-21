import { readdirSync, readFileSync, realpathSync } from "node:fs";
import { dirname, join, relative, resolve } from "node:path";
import { describe, expect, it } from "vitest";
import { cloudBakePlan } from "../ci/cloud-build.mjs";
import {
  NODE_BASE_DOCKERFILE,
  NODE_BASE_IMAGE,
  nodeBaseContext,
  nodeBaseRecipe,
  nodeBaseTag,
} from "../ci/image-build.mjs";

// The product overlay symlinks platform directories. Scan the actual Cloud tree once.
const repoRoot = dirname(realpathSync(resolve(import.meta.dirname, "../../docker")));

const SERVICE_DOCKERFILES = [
  "platform-api/Dockerfile",
] as const;

const SERVICE_IMAGES = [
  "octogee-api",
] as const;

const GO_SERVICE_IMAGES = [
  "glm-controller",
  "llm-broker",
  "gateway-router",
  "mattermost-callback-router",
  "npm-cache-proxy",
  "provisioning-service",
] as const;

const GO_DEBIAN_SERVICE_DOCKERFILES = [
  "gateway-edge/Dockerfile",
] as const;

const GO_DEBIAN_SERVICE_IMAGES = [
  "gateway-edge",
] as const;

const SKIP_DIRS = new Set([".git", "node_modules", "dist", "coverage", "vendor"]);

function findFiles(dir: string, predicate: (rel: string) => boolean): string[] {
  const results: string[] = [];
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    if (SKIP_DIRS.has(entry.name)) continue;
    const full = join(dir, entry.name);
    const rel = relative(repoRoot, full);
    if (entry.isDirectory()) {
      results.push(...findFiles(full, predicate));
    } else if (predicate(rel)) {
      results.push(rel);
    }
  }
  return results.sort();
}

const read = (rel: string) => readFileSync(join(repoRoot, rel), "utf8");

describe("centralized octogee-node-base Dockerfile", () => {
  it("applies npm-12.2.1.patch and runs all npm-distribution controls once on a digest-pinned node slim base", () => {
    const source = read(NODE_BASE_DOCKERFILE);
    const fromLines = source.split("\n").filter((line) => /^FROM\s+/i.test(line));

    expect(fromLines).toHaveLength(2);
    for (const line of fromLines) {
      expect(line).toMatch(/^FROM node:26\.15\.1-slim@sha256:[a-f0-9]{64}(?:\s+AS\s+platform-npm)?$/);
    }
    expect(source).toContain("ARG NPM_VERSION=12.2.1");
    expect(source).toContain("ARG PNPM_VERSION=12.23.0");
    expect(source).toContain("COPY gateway/openclaw-tarball/npm-12.2.1.patch gateway/openclaw-tarball/npm-distribution.test.mjs /tmp/");
    expect(source).toContain("patch --batch --forward --directory=/usr/local/lib/node_modules/npm -p1 < /tmp/npm-12.2.1.patch");
    expect(source).toContain("node /tmp/npm-distribution.test.mjs /usr/local/lib/node_modules/npm");
    expect(source).toContain('test "$(npm --version)" = "$NPM_VERSION"');
    expect(source).toContain('test "$(npx --version)" = "$NPM_VERSION"');
    expect(source).toContain("node /usr/local/lib/node_modules/pnpm/install.js");
    expect(source).toContain('test "$(pnpm --version)" = "$PNPM_VERSION"');
    expect(source).toContain("COPY --from=platform-npm /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/npm");
    expect(source).toContain("COPY --from=platform-npm /usr/local/lib/node_modules/pnpm /usr/local/lib/node_modules/pnpm");
    const finalStage = source.slice(source.lastIndexOf("\nFROM "));
    expect(finalStage).not.toContain("apt-get");
    expect(finalStage).not.toContain("npm-12.2.1.patch");
  });

  it("allows zero duplicated patch npm-12.2.1.patch blocks outside docker/octogee-node-base/Dockerfile and pack-fork-tarball.sh", () => {
    const dockerfiles = findFiles(
      repoRoot,
      (rel) => !rel.startsWith("tests/fixtures/") && /(?:^|\/)Dockerfile(?:\.[^/]+)?$/.test(rel),
    );
    const patchingDockerfiles = dockerfiles.filter((file) => /patch\b[^\n]*npm-12\.2\.1\.patch/.test(read(file)));
    expect(patchingDockerfiles).toEqual([NODE_BASE_DOCKERFILE]);

    const scriptsAndDockerfiles = findFiles(
      repoRoot,
      (rel) =>
        !rel.startsWith("tests/")
        && !rel.includes("/__tests__/")
        && !rel.endsWith(".md")
        && (/(?:^|\/)Dockerfile(?:\.[^/]+)?$/.test(rel) || /\.(?:sh|mjs|js|ts|ya?ml)$/.test(rel)),
    );
    const patchCallers = scriptsAndDockerfiles.filter((file) =>
      /(?:patch|git apply)\b[^\n]*npm-(?:12\.2\.1|\$\{?NPM_PACKAGE_VERSION\}?)\.patch/.test(read(file)),
    );
    expect(patchCallers).toEqual([
      NODE_BASE_DOCKERFILE,
      "gateway/openclaw-tarball/pack-fork-tarball.sh",
    ]);
  });

  it.each(SERVICE_DOCKERFILES)("%s consumes octogee-node-base via ARG NODE_BASE_IMAGE without re-patching npm", (file) => {
    const source = read(file);
    expect(source).toMatch(/^ARG NODE_BASE_IMAGE=octogee-node-base$/m);
    expect(source).toMatch(/^FROM \$\{NODE_BASE_IMAGE\} AS platform-npm$/m);
    expect(source).toContain("COPY --from=platform-npm /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/npm");
    expect(source).not.toContain("npm-12.2.1.patch");
    expect(source).not.toContain("npm-distribution.test.mjs");
    expect(source).not.toMatch(/npm install --global npm@/);

    const nodeFromLines = source.split("\n").filter((line) => /^FROM node:/i.test(line));
    expect(nodeFromLines.length).toBeGreaterThan(0);
    for (const line of nodeFromLines) {
      expect(line).toMatch(/^FROM node:26\.15\.1-slim@sha256:[a-f0-9]{64}(?:\s+AS\s+\S+)?$/);
    }
  });

  it("tracks all octogee-node-base fingerprint inputs and wires one shared bake target across all Node services", () => {
    expect(nodeBaseRecipe(repoRoot).sort()).toEqual([
      ".dockerignore",
      NODE_BASE_DOCKERFILE,
      "gateway/openclaw-tarball/npm-12.2.1.patch",
      "gateway/openclaw-tarball/npm-distribution.test.mjs",
    ]);
    const tag = nodeBaseTag(repoRoot);
    expect(tag).toMatch(/^inputs-[a-f0-9]{64}$/);
    expect(nodeBaseContext("ghcr.io/octogee-ai/octogee-cloud", tag)).toEqual({
      [NODE_BASE_IMAGE]: `docker-image://ghcr.io/octogee-ai/octogee-cloud/${NODE_BASE_IMAGE}:${tag}`,
    });

    const plan = cloudBakePlan({
      registry: "ghcr.io/octogee-ai/octogee-cloud",
      sha: "a".repeat(40),
      platform: "linux/amd64",
      root: repoRoot,
    });
    expect(plan.target[NODE_BASE_IMAGE]).toMatchObject({
      dockerfile: NODE_BASE_DOCKERFILE,
      output: ["type=cacheonly"],
      platforms: ["linux/amd64"],
    });
    expect(plan.group.default.targets).not.toContain(NODE_BASE_IMAGE);
    for (const image of SERVICE_IMAGES) {
      expect(plan.target[image].contexts).toEqual({
        [NODE_BASE_IMAGE]: `target:${NODE_BASE_IMAGE}`,
      });
    }
    for (const image of [...GO_SERVICE_IMAGES, ...GO_DEBIAN_SERVICE_IMAGES]) {
      expect(plan.target[image].contexts).toBeUndefined();
    }

    const vmOnly = cloudBakePlan({
      registry: "ghcr.io/octogee-ai/octogee-cloud",
      sha: "a".repeat(40),
      platform: "linux/amd64",
      root: repoRoot,
      images: ["vm-bridge"],
    });
    expect(vmOnly.target[NODE_BASE_IMAGE]).toBeUndefined();
  });

  it.each(GO_SERVICE_IMAGES)("%s builds a static Go binary onto distroless without Node or octogee-node-base", (image) => {
    const source = read(`${image === "glm-controller" ? "fleet-controller" : image}/Dockerfile`);
    expect(source).toMatch(/^FROM golang:\d+\.\d+\.\d+-alpine@sha256:[a-f0-9]{64}\s+AS\s+builder$/m);
    expect(source).toContain("CGO_ENABLED=0");
    expect(source).toContain("go build");
    expect(source).toMatch(/^FROM gcr\.io\/distroless\/static-debian12:nonroot@sha256:[a-f0-9]{64}$/m);
    expect(source).toMatch(/^USER 1000:1000$/m);
    expect(source).not.toContain("pnpm");
    expect(source).not.toContain("node_modules");
    expect(source).not.toContain("NODE_BASE_IMAGE");
    expect(source).not.toMatch(/^FROM node:/im);
  });

  it.each(GO_DEBIAN_SERVICE_DOCKERFILES)("%s builds a static Go binary on a digest-pinned Debian slim runtime without Node", (file) => {
    const source = read(file);
    expect(source).toMatch(/^FROM golang:\d+\.\d+\.\d+-alpine@sha256:[a-f0-9]{64} AS go-builder$/m);
    expect(source).toContain("CGO_ENABLED=0");
    expect(source).toContain("go build");
    expect(source).toMatch(/^FROM debian:bookworm-slim@sha256:[a-f0-9]{64}$/m);
    expect(source).toContain("git");
    expect(source).toContain("openssh-client");
    expect(source).toContain("curl");
    expect(source).toContain("ca-certificates");
    expect(source).toContain("tini");
    expect(source).toContain("USER 1000:1000");
    expect(source).not.toContain("NODE_BASE_IMAGE");
    expect(source).not.toContain("pnpm install");
    expect(source).not.toContain("node_modules");
    expect(source).not.toMatch(/^FROM node:/im);
  });
});
