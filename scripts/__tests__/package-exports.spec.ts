import { existsSync, readFileSync } from "node:fs";
import { resolve } from "node:path";
import { describe, expect, it } from "vitest";

const platformRoot = resolve(import.meta.dirname, "../..");
const GO_COMMAND_PACKAGES = [
  { pkg: "llm-broker", main: "llm-broker/go/main.go", binary: "llm-broker", buildSuffix: "." },
  { pkg: "platform-api", main: "platform-api/go/cmd/octogee-api/main.go", binary: "octogee-api", buildSuffix: "./cmd/octogee-api" },
] as const;

const manifest = (name: string) => JSON.parse(readFileSync(resolve(platformRoot, name, "package.json"), "utf8")) as {
  private?: boolean;
  files?: string[];
  exports?: Record<string, unknown>;
  scripts?: Record<string, string>;
};

describe.each(GO_COMMAND_PACKAGES)("$pkg command interface", ({ pkg, main, binary, buildSuffix }) => {
  const manifestData = manifest(pkg);

  it("keeps the pnpm adapter private and free of JavaScript exports", () => {
    expect(manifestData).toMatchObject({ private: true, files: ["dist"] });
    expect(manifestData.exports).toBeUndefined();
    expect(manifestData).not.toHaveProperty("main");
    expect(manifestData).not.toHaveProperty("types");
  });

  it("builds and starts the Go executable", () => {
    expect(existsSync(resolve(platformRoot, main))).toBe(true);
    const buildPattern = new RegExp(`go build .* -o \\.\\./dist/${binary} ${buildSuffix.replace(".", "\\.")}$`);
    expect(manifestData).toMatchObject({
      scripts: { build: expect.stringMatching(buildPattern), start: `./dist/${binary}` },
    });
  });

  it("keeps the pinned product check commands backed by Go", () => {
    expect(manifestData).toMatchObject({
      scripts: { test: expect.stringContaining("go test -race"), typecheck: expect.stringContaining("go vet ./...") },
    });
  });
});

describe("gateway-edge command interface", () => {
  const edge = manifest("gateway-edge");

  it("keeps the pnpm adapter private and free of JavaScript exports", () => {
    expect(edge).toMatchObject({ private: true, files: expect.arrayContaining(["dist"]) });
    expect(edge.exports).toBeUndefined();
    expect(edge).not.toHaveProperty("main");
    expect(edge).not.toHaveProperty("types");
  });

  it("builds and starts the Go executable", () => {
    expect(existsSync(resolve(platformRoot, "gateway-edge/go/cmd/gateway-edge/main.go"))).toBe(true);
    expect(edge).toMatchObject({
      scripts: { build: expect.stringMatching(/go build .* -o \.\.\/dist\/octogee-gateway-edge \.\/cmd\/gateway-edge$/), start: "./dist/octogee-gateway-edge" },
    });
  });

  it("keeps the pinned product check commands backed by Go", () => {
    expect(edge).toMatchObject({
      scripts: { test: expect.stringContaining("go test -race"), typecheck: expect.stringContaining("go vet ./...") },
    });
  });
});
