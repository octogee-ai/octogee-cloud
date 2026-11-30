import { spawnSync } from "node:child_process";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { afterEach, describe, expect, it, vi } from "vitest";

import { logger } from "@octogee/core/http/logging";

const packageRoot = resolve(dirname(fileURLToPath(import.meta.url)), "..");

describe("gateway router entry point", () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it("names its log lines gateway-router", async () => {
    await import("./main.js");
    const logSpy = vi.spyOn(console, "log").mockImplementation(() => undefined);

    logger.info("router line");

    expect(JSON.parse(String(logSpy.mock.calls[0]![0]))).toMatchObject({ service: "gateway-router", message: "router line" });
  });

  it("boots and listens with only its namespace and port", () => {
    const result = spawnSync(
      process.execPath,
      [
        "--import",
        "tsx",
        "-e",
        [
          'import("./src/main.ts").then(',
          "(m) => { const done = () => m.default.close(() => process.exit(0)); ",
          "if (m.default.listening) done(); else m.default.once(\"listening\", done); },",
          "(err) => { console.error(err); process.exit(1); },",
          ");",
        ].join(""),
      ],
      {
        cwd: packageRoot,
        env: { PATH: process.env.PATH, NODE_ENV: "production", K8S_NAMESPACE: "octogee-test", PORT: "0" },
        encoding: "utf8",
        timeout: 30_000,
      },
    );

    expect(result.status, result.stderr || result.stdout).toBe(0);
  });
});
