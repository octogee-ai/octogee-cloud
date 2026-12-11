import { afterEach, describe, expect, it, vi } from "vitest";

describe("npm cache proxy entry point", () => {
  afterEach(() => {
    vi.unstubAllEnvs();
    vi.restoreAllMocks();
  });

  it("names its log lines npm-cache-proxy", async () => {
    vi.stubEnv("NPM_CACHE_UPSTREAM_REGISTRY_URL", "https://us-npm.pkg.dev/example-project/npm/");
    const { logger } = await import("./main.js");
    const logSpy = vi.spyOn(console, "log").mockImplementation(() => undefined);

    logger.info("proxy line");

    expect(JSON.parse(String(logSpy.mock.calls[0]![0]))).toMatchObject({ service: "npm-cache-proxy", message: "proxy line" });
  });
});
