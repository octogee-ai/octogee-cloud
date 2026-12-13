import * as fs from "node:fs";
import * as path from "node:path";
import { fileURLToPath } from "node:url";
import { describe, expect, it } from "vitest";

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");

const workspaceDependencies = [
  ["core", "@octogee/shared", "dependencies"],
  ["gateway-edge", "@octogee/core", "dependencies"],
  ["gateway-edge", "@octogee/shared", "dependencies"],
  ["fleet-controller", "@octogee/core", "dependencies"],
  ["fleet-controller", "@octogee/shared", "dependencies"],
  ["platform-api", "@octogee/core", "dependencies"],
  ["platform-api", "@octogee/shared", "dependencies"],
  ["scripts", "@octogee/core", "dependencies"],
  ["scripts", "@octogee/shared", "dependencies"],
  ["gateway-supervisor", "@octogee/core", "dependencies"],
  ["gateway-supervisor", "@octogee/shared", "dependencies"],
] as const;

function readJson(filePath: string): Record<string, any> {
  return JSON.parse(fs.readFileSync(path.join(root, filePath), "utf8"));
}

function dockerfile(pathname: string): string {
  return fs.readFileSync(path.join(root, pathname), "utf8");
}

function dockerStage(contents: string, name: string): string {
  const stage = contents.split(/^FROM /mu).find((part) => part.split("\n", 1)[0].endsWith(` AS ${name}`));
  if (!stage) throw new Error(`Docker stage is missing: ${name}`);
  return stage;
}

function expectBefore(contents: string, earlier: string, later: string): void {
  expect(contents.indexOf(earlier)).toBeGreaterThanOrEqual(0);
  expect(contents.indexOf(later)).toBeGreaterThanOrEqual(0);
  expect(contents.indexOf(earlier)).toBeLessThan(contents.indexOf(later));
}

describe("workspace dependency repository contract", () => {
  it("declares every internal package as a workspace:* dependency", () => {
    for (const [consumer, packageName, section] of workspaceDependencies) {
      const packageJson = readJson(`${consumer}/package.json`);
      expect(packageJson[section][packageName]).toBe("workspace:*");
    }
    expect(readJson("core/package.json").peerDependencies["@octogee/shared"]).toBe("^1.0.0");
  });

  it("enforces the 7-day release-age cooldown and explicit build-script policy in pnpm-workspace.yaml", () => {
    const workspace = fs.readFileSync(path.join(root, "pnpm-workspace.yaml"), "utf8");
    expect(workspace).toContain("minimumReleaseAge: 10080");
    expect(workspace).toContain("allowBuilds:");
    expect(workspace).toContain("re2: false");
  });

  it("copies workspace manifests before pnpm install and builds libraries from source in service Dockerfiles", () => {
    const sharedOnly = new Set(["npm-cache-proxy", "gateway-router", "mattermost-callback-router"]);
    for (const service of [
      "platform-api",
      "llm-broker",
      "npm-cache-proxy",
      "gateway-router",
      "mattermost-callback-router",
      "gateway-edge",
      "provisioning-service",
    ]) {
      const image = dockerfile(`${service}/Dockerfile`);
      const builder = dockerStage(image, "builder");
      const install = `RUN pnpm install --frozen-lockfile --ignore-scripts --filter @octogee/${service}...`;
      expectBefore(builder, "COPY package.json pnpm-workspace.yaml pnpm-lock.yaml ./", install);
      expectBefore(builder, "COPY shared/package.json ./shared/", install);
      if (sharedOnly.has(service)) {
        expect(builder).not.toContain("COPY core/package.json ./core/");
        expect(builder).not.toContain("pnpm --filter @octogee/core build");
      } else {
        expectBefore(builder, "COPY core/package.json ./core/", install);
      }
      expectBefore(builder, `COPY ${service}/package.json ./${service}/`, install);
      expectBefore(builder, install, "pnpm --filter @octogee/shared build");
    }

    const fleetBuilder = dockerStage(dockerfile("fleet-controller/Dockerfile"), "builder");
    expectBefore(fleetBuilder, "COPY core/go/go.mod core/go/go.sum ./core/go/", "RUN cd fleet-controller/go && go mod download");
    expectBefore(fleetBuilder, "COPY fleet-controller/go/go.mod fleet-controller/go/go.sum ./fleet-controller/go/", "RUN cd fleet-controller/go && go mod download");
    expectBefore(fleetBuilder, "RUN cd fleet-controller/go && go mod download", "COPY fleet-controller/go/ ./fleet-controller/go/");
  });

  it.each(["platform-api", "llm-broker", "npm-cache-proxy", "gateway-router", "mattermost-callback-router"])(
    "builds the %s image without the product tree or an overlay",
    (service) => {
      expect(dockerfile(`${service}/Dockerfile`)).not.toMatch(/--from=(?:product|overlay)\b/);
    },
  );

  it("builds every service image without a vestigial overlay stage", () => {
    for (const service of [
      "platform-api",
      "llm-broker",
      "npm-cache-proxy",
      "gateway-router",
      "mattermost-callback-router",
      "gateway-edge",
      "fleet-controller",
      "provisioning-service",
    ]) {
      const image = dockerfile(`${service}/Dockerfile`);
      expect(image).not.toMatch(/^FROM\s+scratch\s+AS\s+overlay\b/mu);
      expect(image).not.toMatch(/--from=overlay\b/u);
    }
  });

  it("retires tarball transport, sync-local-file-deps, and verify-committed-dist", () => {
    for (const filePath of [
      "core/octogee-core.tgz",
      "shared/octogee-shared.tgz",
      "scripts/ops/rebase-resolve-tarballs.mjs",
      "scripts/ops/sync-local-file-deps.mjs",
      "scripts/ops/verify-committed-dist.mjs",
      "scripts/ops/overlay.mjs",
    ]) {
      expect(fs.existsSync(path.join(root, filePath))).toBe(false);
    }
  });
});
