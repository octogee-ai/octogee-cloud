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

  it("ships the Go platform API with Project Home and only the obsidian-headless Node CLI", () => {
    const source = fs.readFileSync(path.join(root, "platform-api/Dockerfile"), "utf8");
    const runtime = source.split(/^FROM /mu).at(-1)!;
    expect(source).not.toContain("pnpm");
    expect(source).not.toContain("COPY core/src/");
    expect(source).not.toContain("COPY core/package.json");
    expect(source).not.toContain("COPY shared/");
    expect(source).not.toContain("COPY core-testing/");
    expect(source).not.toContain("/workspace/platform-api/dist");
    expect(source).not.toContain("project-seeds.mjs");
    expect(runtime).toContain("COPY --from=go-builder /out/octogee-api /usr/local/bin/octogee-api");
    expect(runtime).toContain("COPY platform-api/project-home/ ./project-home/");
    expect(runtime).toContain("test -r node_modules/obsidian-headless/cli.js");
    expect(runtime).toContain("test -r project-home/index.html");
    expect(runtime).toContain('CMD ["/usr/local/bin/octogee-api"]');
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
