import { describe, expect, it } from "vitest";
import { readFileSync } from "node:fs";
import path from "node:path";

const repoRoot = path.resolve(__dirname, "../..");
const read = (relativePath: string) => readFileSync(path.join(repoRoot, relativePath), "utf8");
const readJson = (relativePath: string) => JSON.parse(read(relativePath)) as Record<string, any>;

const gatewayDockerfile = read("gateway/Dockerfile");
const workspaceYaml = read("pnpm-workspace.yaml");
const scriptsPackageJson = readJson("gateway-supervisor/package.json");

const serviceImagesWithIgnoredScripts = [
  "gateway-edge/Dockerfile",
  "llm-broker/Dockerfile",
  "provisioning-service/Dockerfile",
  "gateway-router/Dockerfile",
  "mattermost-callback-router/Dockerfile",
  "npm-cache-proxy/Dockerfile",
  "platform-api/Dockerfile",
];

const goStaticServiceImages = [
  "fleet-controller/Dockerfile",
];

const SMOKE_CHECK_RUN = "RUN node /octogee/scripts/ops/verify-native-modules.mjs";
const SMOKE_CHECK_COPY =
  "COPY --chown=node:node gateway-supervisor/ops/verify-native-modules.mjs /octogee/scripts/ops/";
const GATEWAY_INSTALL = "RUN pnpm install --frozen-lockfile";
const GATEWAY_PROD_INSTALL = "RUN pnpm install --frozen-lockfile --prod";

describe("pnpm workspace build-script policy (allowBuilds)", () => {
  it("records an explicit decision for each declared native dependency", () => {
    expect(scriptsPackageJson.nativeModules).toEqual([]);
  });

  it("enforces an explicit allowBuilds decision for every lifecycle-script package in pnpm-workspace.yaml", () => {
    expect(workspaceYaml).toContain("allowBuilds:");
    expect(workspaceYaml).toContain('"@firebase/util": true');
    expect(workspaceYaml).toContain("better-sqlite3: true");
    expect(workspaceYaml).toContain("esbuild: true");
    expect(workspaceYaml).toContain("fsevents: true");
    expect(workspaceYaml).toContain("protobufjs: true");
    expect(workspaceYaml).toContain("re2: false");
  });

  it("enforces the 7-day release-age cooldown in pnpm-workspace.yaml", () => {
    expect(workspaceYaml).toContain("minimumReleaseAge: 10080");
  });
});

describe("gateway image validates declared native modules", () => {
  it("keeps allowBuilds-governed install scripts enabled for the gateway supervisor install", () => {
    expect(gatewayDockerfile).toContain(GATEWAY_INSTALL);
    expect(gatewayDockerfile).toContain(GATEWAY_PROD_INSTALL);
    expect(gatewayDockerfile).not.toContain("--dangerously-allow-all-scripts");
  });

  it("stages the native-module smoke check into the image", () => {
    expect(gatewayDockerfile).toContain(SMOKE_CHECK_COPY);
    expect(gatewayDockerfile.indexOf(SMOKE_CHECK_COPY)).toBeLessThan(
      gatewayDockerfile.indexOf(SMOKE_CHECK_RUN),
    );
  });

  it("requires every native module at build time after prod dependencies are copied", () => {
    expect(gatewayDockerfile).toContain(SMOKE_CHECK_RUN);
    expect(gatewayDockerfile.indexOf(GATEWAY_PROD_INSTALL)).toBeGreaterThan(-1);
    expect(gatewayDockerfile.indexOf(GATEWAY_PROD_INSTALL)).toBeLessThan(
      gatewayDockerfile.indexOf(SMOKE_CHECK_RUN),
    );
  });

  it("never softens the smoke check into a warning", () => {
    const smokeLine = gatewayDockerfile
      .split("\n")
      .find((line) => line.includes("verify-native-modules.mjs") && line.startsWith("RUN"));
    expect(smokeLine).toBe(SMOKE_CHECK_RUN);
  });
});

describe.each(serviceImagesWithIgnoredScripts)("%s opts out of dependency install scripts", (file) => {
  it("passes --ignore-scripts on every pnpm install", () => {
    const dependencyInstalls = read(file)
      .split("\n")
      .filter((line) => /^RUN pnpm install\b/.test(line));

    expect(dependencyInstalls.length).toBeGreaterThan(0);
    for (const line of dependencyInstalls) {
      expect(line, `${file}: "${line}" must pass --ignore-scripts`).toContain("--ignore-scripts");
    }
  });
});

describe.each(goStaticServiceImages)("%s compiles a static Go binary without Node or npm install scripts", (file) => {
  it("uses CGO_ENABLED=0 onto distroless with zero pnpm/node stages", () => {
    const dockerfile = read(file);
    expect(dockerfile).toContain("CGO_ENABLED=0");
    expect(dockerfile).toContain("gcr.io/distroless/static-debian12:nonroot");
    expect(dockerfile).not.toContain("pnpm install");
    expect(dockerfile).not.toMatch(/^FROM node:/im);
  });
});

describe("octogee-api Obsidian Headless native dependency", () => {
  const dockerfile = read("platform-api/Dockerfile");

  it("compiles only the pinned SQLite binding without a network and copies it into an inert runtime install", () => {
    expect(dockerfile).toContain("RUN pnpm install --frozen-lockfile --prod --ignore-scripts --filter @octogee/platform-api...");
    expect(dockerfile).toContain('obsReq.resolve("better-sqlite3/package.json")');
    expect(dockerfile).toContain('cd "$SQLITE_DIR"');
    expect(dockerfile).toContain("node-gyp/bin/node-gyp.js rebuild --release --nodedir=/usr/local");
    expect(dockerfile).toContain("COPY --from=builder /tmp/better_sqlite3.node /tmp/better_sqlite3.node");
    expect(dockerfile).toContain('cp /tmp/better_sqlite3.node "$SQLITE_DIR/build/Release/better_sqlite3.node"');
    expect(dockerfile).not.toContain("npm rebuild better-sqlite3");
  });

  it("fails the image build when the SQLite binding cannot load", () => {
    expect(dockerfile).toContain("new Database(':memory:')");
    expect(dockerfile).not.toContain("|| true");
  });
});
