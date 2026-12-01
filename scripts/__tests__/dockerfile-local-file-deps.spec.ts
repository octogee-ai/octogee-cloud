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

const dockerfileDeps = dockerfiles.map((file) => dockerfileLocalFileDeps(path.join(root, file), root));

describe("platform image Dockerfiles", () => {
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

  it.each(dockerfiles.map((file, index) => [file, dockerfileDeps[index]] as const))(
    "%s provides every local file dependency before its npm installs",
    (_file, deps) => {
      expect(deps.missing).toEqual([]);
    },
  );

  it("checks the npm installs of every service image", () => {
    const installs = dockerfileDeps.flatMap((deps) => deps.installs.map((install) => install.replace(/^.*\((.*)\)$/u, "$1")));
    expect(installs.filter((dir) => dir === "platform-api")).toHaveLength(2);
    expect(installs.filter((dir) => dir === "gateway-edge")).toHaveLength(2);
    expect(installs.filter((dir) => dir === "llm-broker")).toHaveLength(2);
    expect(installs.filter((dir) => dir === "npm-cache-proxy")).toHaveLength(2);
    expect(installs.filter((dir) => dir === "gateway-router")).toHaveLength(2);
    expect(installs.filter((dir) => dir === "mattermost-callback-router")).toHaveLength(2);
    expect(installs).toEqual(expect.arrayContaining(["fleet-controller", "gateway-supervisor", "shared"]));
  });

  it("re-includes every packed interface in the Docker build context", () => {
    const lines = fs.readFileSync(path.join(root, ".dockerignore"), "utf8").split("\n").map((line) => line.trim());
    const distDirs = [...new Set(dockerfileDeps.flatMap((deps) => deps.distDirs))];
    expect(distDirs).toEqual(expect.arrayContaining(["core/dist", "core-testing/dist", "shared/dist"]));
    for (const distDir of distDirs) {
      expect(lines).toContain(`!${distDir}/`);
      expect(lines).toContain(`!${distDir}/**`);
    }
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

  it("accepts a package copied from a stage derived from the one that built it", () => {
    const deps = scan([...BUILDER, "FROM builder AS packaged", "RUN true", ...consumer(
      "COPY --from=packaged /lib/widget/package.json /lib/widget/",
      "COPY --from=packaged /lib/widget/dist /lib/widget/dist",
    )]);

    expect(deps.missing).toEqual([]);
  });

  it("reports the dist missing when only the manifest is copied from the stage", () => {
    const deps = scan([...BUILDER, ...consumer("COPY --from=builder /lib/widget/package.json /lib/widget/")]);

    expect(deps.missing).toEqual([`${NEEDS}: lib/widget/dist at /lib/widget/dist`]);
  });

  it("reports the package missing when copied from a stage that never built or received it", () => {
    const deps = scan(["FROM node:26 AS empty", "RUN true", ...consumer(
      "COPY --from=empty /lib/widget/package.json /lib/widget/",
      "COPY --from=empty /lib/widget/dist /lib/widget/dist",
    )]);

    expect(deps.missing).toEqual([
      `${NEEDS}: lib/widget/package.json at /lib/widget/package.json`,
      `${NEEDS}: lib/widget/dist at /lib/widget/dist`,
    ]);
  });

  it.each([
    ["no build step", [
      FROM_BUILDER, "WORKDIR /lib/widget",
      "COPY lib/widget/package.json ./", "COPY lib/widget/src/ ./src/",
    ]],
    ["a build that ran before the sources were copied", [
      FROM_BUILDER, "WORKDIR /lib/widget",
      "COPY lib/widget/package.json ./", "RUN npm run build", "COPY lib/widget/src/ ./src/",
    ]],
    ["a typecheck that emits nothing", [
      FROM_BUILDER, "WORKDIR /lib/widget",
      "COPY lib/widget/package.json ./", "COPY lib/widget/src/ ./src/", "RUN npx tsc -p tsconfig.json --noEmit",
    ]],
    ["a build of another directory", [
      FROM_BUILDER, "WORKDIR /lib/widget",
      "COPY lib/widget/package.json ./", "COPY lib/widget/src/ ./src/", "RUN cd /elsewhere && npm run build",
    ]],
  ])("reports a dist missing when the stage copied the package's manifest with %s", (_case, stage) => {
    const deps = scan([...stage, ...consumer(
      "COPY --from=builder /lib/widget/package.json /lib/widget/",
      "COPY --from=builder /lib/widget/dist /lib/widget/dist",
    )]);

    expect(deps.missing).toEqual([`${NEEDS}: lib/widget/dist at /lib/widget/dist`]);
    expect(deps.distDirs).toEqual(["lib/widget/dist"]);
  });

  it.each([
    ["npm run build in the package directory", ["WORKDIR /lib/widget", "RUN npm run build"]],
    ["npm run build with a prefix", ["WORKDIR /", "RUN npm run build --prefix lib/widget"]],
    ["npm --prefix before run build", ["WORKDIR /", "RUN npm --prefix /lib/widget run build"]],
    ["npx tsc after cd", ["WORKDIR /", "RUN cd /lib/widget && npx tsc -p tsconfig.json"]],
    ["tsc --build with a project path", ["WORKDIR /", "RUN node_modules/.bin/tsc --build /lib/widget/tsconfig.json"]],
    ["plain npx tsc", ["WORKDIR /lib/widget", "RUN npx tsc"]],
  ])("accepts a dist built with %s", (_case, build) => {
    const deps = scan([
      FROM_BUILDER, "WORKDIR /lib/widget",
      "COPY lib/widget/package.json ./", "COPY lib/widget/src/ ./src/",
      ...build,
      ...consumer(
        "COPY --from=builder /lib/widget/package.json /lib/widget/",
        "COPY --from=builder /lib/widget/dist /lib/widget/dist",
      ),
    ]);

    expect(deps.missing).toEqual([]);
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
