import { spawnSync } from "node:child_process";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { afterEach, describe, expect, it, vi } from "vitest";

import { logger } from "@octogee/core/http/logging";
import { signingKey } from "./test-setup/signature-keys.js";

const packageRoot = resolve(dirname(fileURLToPath(import.meta.url)), "..");

describe("Mattermost callback router entry point", () => {
  afterEach(() => {
    vi.restoreAllMocks();
    vi.unstubAllEnvs();
  });

  it("names its log lines mattermost-callback-router", async () => {
    vi.stubEnv("AGENT_CONTROL_ROUTER_KEY", signingKey);
    await import("./main.js");
    const logSpy = vi.spyOn(console, "log").mockImplementation(() => undefined);

    logger.info("callback line");

    expect(JSON.parse(String(logSpy.mock.calls[0]![0]))).toMatchObject({
      service: "mattermost-callback-router",
      message: "callback line",
    });
  });

  it("boots and listens with only its namespace, port and signing key", () => {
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
        env: {
          PATH: process.env.PATH,
          NODE_ENV: "production",
          K8S_NAMESPACE: "octogee-test",
          PORT: "0",
          AGENT_CONTROL_ROUTER_KEY: signingKey,
        },
        encoding: "utf8",
        timeout: 30_000,
      },
    );

    expect(result.status, result.stderr || result.stdout).toBe(0);
  });
});
