import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { fileURLToPath } from "node:url";
import { describe, expect, it } from "vitest";
import { cloudBakePlan, PLATFORMS } from "../ci/cloud-build.mjs";
import { dockerfileLocalFileDeps } from "../lib/dockerfile-local-file-deps.js";

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");

const dockerfiles = [...new Set(PLATFORMS.flatMap((platform: string) =>
  Object.values(cloudBakePlan({ registry: "registry.example/octogee/images", sha: "a".repeat(40), platform, root }).target)
    .map((target) => (target as { dockerfile: string }).dockerfile)))].sort();

const CORE_SERVICE_DOCKERFILES = [
  "fleet-controller/Dockerfile",
  "llm-broker/Dockerfile",
  "platform-api/Dockerfile",
  "provisioning-service/Dockerfile",
] as const;

const GO_SERVICE_DOCKERFILES = [
  "gateway-edge/Dockerfile",
] as const;

const SHARED_ONLY_SERVICE_DOCKERFILES = [
  "gateway-router/Dockerfile",
  "mattermost-callback-router/Dockerfile",
  "npm-cache-proxy/Dockerfile",
] as const;

const SERVICE_DOCKERFILES = [
  ...CORE_SERVICE_DOCKERFILES,
  ...SHARED_ONLY_SERVICE_DOCKERFILES,
] as const;

const SHARED_ONLY_SET = new Set<string>(SHARED_ONLY_SERVICE_DOCKERFILES);

describe("platform image Dockerfiles (pnpm workspaces)", () => {
  it("covers every Dockerfile the platform image build uses", () => {
    expect(dockerfiles).toEqual(expect.arrayContaining([
      "fleet-controller/Dockerfile",
      "gateway-edge/Dockerfile",
      "gateway-router/Dockerfile",
      "mattermost-callback-router/Dockerfile",
      "gateway/Dockerfile",
      "gateway/Dockerfile.base",
      "llm-broker/Dockerfile",
      "npm-cache-proxy/Dockerfile",
      "platform-api/Dockerfile",
    ]));
  });

  it.each(SERVICE_DOCKERFILES)(
    "%s installs from pnpm-workspace.yaml + pnpm-lock.yaml and builds workspace deps from source",
    (file) => {
      const source = fs.readFileSync(path.join(root, file), "utf8");
      const serviceDir = path.dirname(file);
      const sharedOnly = SHARED_ONLY_SET.has(file);

      expect(source).toContain("COPY package.json pnpm-workspace.yaml pnpm-lock.yaml ./");
      expect(source).toContain("COPY vendor/picomatch/ ./vendor/picomatch/");
      expect(source).toContain("COPY shared/package.json ./shared/");
      expect(source).toContain(`COPY ${serviceDir}/package.json ./${serviceDir}/`);
      expect(source).toContain(`RUN pnpm install --frozen-lockfile --ignore-scripts --filter @octogee/${serviceDir}...`);
      expect(source).toContain(`RUN pnpm install --frozen-lockfile --prod --ignore-scripts --filter @octogee/${serviceDir}...`);
      expect(source).toContain("pnpm --filter @octogee/shared build");
      expect(source).toContain(`pnpm --filter @octogee/${serviceDir} build`);

      if (sharedOnly) {
        const pkg = JSON.parse(fs.readFileSync(path.join(root, serviceDir, "package.json"), "utf8")) as {
          dependencies?: Record<string, string>;
        };
        expect(pkg.dependencies?.["@octogee/core"]).toBeUndefined();
        expect(source).not.toContain("core/package.json");
        expect(source).not.toContain("@octogee/core");
        expect(source).not.toContain("core/dist");
      } else {
        expect(source).toContain("COPY core/package.json ./core/");
        expect(source).toContain("pnpm --filter @octogee/core build");
      }

      expect(source).not.toContain("COPY core/dist");
      expect(source).not.toContain("COPY shared/dist");
      expect(source).not.toContain("COPY core-testing/dist");
      expect(source).not.toContain("sync-local-file-deps.mjs");
      expect(source).not.toContain("package-lock.json");
    },
  );

  it("builds core-testing before platform-api in platform-api/Dockerfile", () => {
    const source = fs.readFileSync(path.join(root, "platform-api/Dockerfile"), "utf8");
    const builder = source.split(/^FROM /mu).find((part) => part.split("\n", 1)[0].endsWith(" AS builder")) ?? "";
    expect(builder).toContain("COPY core-testing/package.json ./core-testing/");
    expect(builder).toContain("COPY core-testing/tsconfig.json ./core-testing/");
    expect(builder).toContain("COPY core-testing/src/ ./core-testing/src/");
    expect(builder).toContain("pnpm --filter @octogee/core-testing build");
    expect(builder.indexOf("pnpm --filter @octogee/core-testing build"))
      .toBeLessThan(builder.indexOf("pnpm --filter @octogee/platform-api build"));
  });

  it("builds gateway/Dockerfile from pnpm workspace sources without committed dist, package-lock.json, or runtime sources", () => {
    const gateway = fs.readFileSync(path.join(root, "gateway/Dockerfile"), "utf8");
    expect(gateway).toContain("COPY --chown=node:node package.json pnpm-workspace.yaml pnpm-lock.yaml /octogee/");
    expect(gateway).toContain("RUN pnpm install --frozen-lockfile");
    expect(gateway).toContain("RUN pnpm install --frozen-lockfile --prod");
    expect(gateway).toContain("pnpm --filter @octogee/shared build");
    expect(gateway).toContain("pnpm --filter @octogee/core build");
    expect(gateway).toContain("/octogee/core/src");
    expect(gateway).toContain("/octogee/shared/types");
    expect(gateway).not.toContain("COPY core/dist");
    expect(gateway).not.toContain("COPY shared/dist");
    expect(gateway).not.toContain("package-lock.json");
  });

  it("excludes all dist directories from the Docker build context", () => {
    const lines = fs.readFileSync(path.join(root, ".dockerignore"), "utf8").split("\n").map((line) => line.trim());
    expect(lines).toContain("**/dist");
    expect(lines).not.toContain("!core/dist/");
    expect(lines).not.toContain("!shared/dist/");
    expect(lines).not.toContain("!core-testing/dist/");
  });

  it.each(GO_SERVICE_DOCKERFILES)("%s builds from Go without pnpm or Node workspace artifacts", (file) => {
    const source = fs.readFileSync(path.join(root, file), "utf8");
    expect(source).toContain("go build");
    expect(source).not.toContain("pnpm install");
    expect(source).not.toContain("node_modules");
    expect(source).not.toMatch(/^FROM node:/im);
  });
});

const FROM_BUILDER = "FROM node:26 AS builder";

const BUILDER = [
  FROM_BUILDER,
  "WORKDIR /lib/widget",
  "COPY lib/widget/package.json lib/widget/package-lock.json ./",
  "RUN npm ci",
  "COPY lib/widget/src/ ./src/",
  "RUN npm run build",
];

function consumer(...copies: string[]): string[] {
  return [
    "FROM node:26 AS app",
    ...copies,
    "WORKDIR /app/service",
    "COPY app/service/package.json app/service/package-lock.json ./",
    "RUN npm ci",
  ];
}

function scan(lines: string[]) {
  const context = fs.mkdtempSync(path.join(os.tmpdir(), "dockerfile-deps-"));
  const write = (file: string, contents: string) => {
    fs.mkdirSync(path.dirname(path.join(context, file)), { recursive: true });
    fs.writeFileSync(path.join(context, file), contents);
  };
  write("lib/widget/package.json", JSON.stringify({ name: "widget", files: ["dist"] }));
  write("app/service/package.json", JSON.stringify({ name: "service", dependencies: { widget: "file:../../lib/widget" } }));
  write("Dockerfile", `${lines.join("\n")}\n`);
  try {
    return dockerfileLocalFileDeps(path.join(context, "Dockerfile"), context);
  } finally {
    fs.rmSync(context, { recursive: true, force: true });
  }
}

const NEEDS = "app: npm ci (app/service) needs widget (dependencies)";

describe("local packages built in a stage", () => {
  it("accepts a package whose manifest and dist are copied from the stage that built it", () => {
    const deps = scan([...BUILDER, ...consumer(
      "COPY --from=builder /lib/widget/package.json /lib/widget/",
      "COPY --from=builder /lib/widget/dist /lib/widget/dist",
    )]);

    expect(deps.missing).toEqual([]);
    expect(deps.distDirs).toEqual([]);
  });

  it("reports the dist missing when only the manifest is copied from the stage", () => {
    const deps = scan([...BUILDER, ...consumer("COPY --from=builder /lib/widget/package.json /lib/widget/")]);

    expect(deps.missing).toEqual([`${NEEDS}: lib/widget/dist at /lib/widget/dist`]);
  });

  it("ignores a copy from an outside build context or image", () => {
    const deps = scan(consumer(
      "COPY --from=widget-context /lib/widget/package.json /lib/widget/",
      "COPY --from=registry.example/widget:1 /lib/widget/dist /lib/widget/dist",
    ));

    expect(deps.missing).toEqual([
      `${NEEDS}: lib/widget/package.json at /lib/widget/package.json`,
      `${NEEDS}: lib/widget/dist at /lib/widget/dist`,
    ]);
  });
});
