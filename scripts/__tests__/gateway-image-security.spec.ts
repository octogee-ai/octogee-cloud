import { spawnSync } from "node:child_process";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { describe, expect, it } from "vitest";

const repoRoot = path.resolve(__dirname, "../..");
const dockerfile = fs.readFileSync(path.join(repoRoot, "gateway/Dockerfile"), "utf8");
const tsxShimPath = path.join(repoRoot, "gateway/retired-tsx-shim.sh");

describe("gateway image secret resolver permissions", () => {
  it("keeps the resolver executable private and owned by the OpenClaw runtime user", () => {
    expect(dockerfile).toContain(
      "exec /usr/local/bin/octogee-supervisor secret-resolver",
    );
    expect(dockerfile).toContain(
      "> /octogee/scripts/secret-resolver.mjs",
    );
    expect(dockerfile).toContain("chown node:node /octogee/scripts/secret-resolver.mjs");
    expect(dockerfile).toContain("chown root:root /octogee/scripts");
    expect(dockerfile).toContain("chmod 755 /octogee/scripts");
    expect(dockerfile).toContain("chmod 500 /octogee/scripts/secret-resolver.mjs");
  });
});

describe("legacy VM boot disk octo-gateway-agent tsx entrypoint shim", () => {
  it("installs /octogee/scripts/node_modules/.bin/tsx in gateway-runtime after copying scripts and node_modules", () => {
    const runtimeStage = dockerfile.slice(
      dockerfile.indexOf("FROM ${RUNTIME_BASE_IMAGE} AS gateway-runtime"),
    );
    const copyNodeModules = runtimeStage.indexOf(
      "COPY --link --from=gateway-production-dependencies --chown=1000:1000 /octogee/scripts/node_modules /octogee/scripts/node_modules",
    );
    const copyScripts = runtimeStage.indexOf(
      "COPY --from=gateway-payload --chown=node:node /octogee/scripts /octogee/scripts",
    );
    const copyTsxShim = runtimeStage.indexOf(
      "COPY --chown=node:node --chmod=755 gateway/retired-tsx-shim.sh /octogee/scripts/node_modules/.bin/tsx",
    );
    expect(copyNodeModules).toBeGreaterThan(-1);
    expect(copyScripts).toBeGreaterThan(copyNodeModules);
    expect(copyTsxShim).toBeGreaterThan(copyScripts);
    expect(runtimeStage).toContain("test -x /octogee/scripts/node_modules/.bin/tsx");
    expect(runtimeStage).toContain("test -x /octogee/scripts/entrypoints/vm-gateway-agent.ts");
  });

  it("execs executable entrypoint shims directly without Node or tsx", () => {
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "retired-tsx-shim-"));
    try {
      const target = path.join(tmp, "vm-gateway-agent.ts");
      fs.writeFileSync(
        target,
        '#!/bin/sh\nprintf "vm-agent:%s\\n" "$*"\n',
        { mode: 0o755 },
      );

      // Direct pre-Dec-13 GCE boot disk invocation:
      // docker run --entrypoint /octogee/scripts/node_modules/.bin/tsx "$GATEWAY_IMAGE" /octogee/scripts/entrypoints/vm-gateway-agent.ts
      const direct = spawnSync("/bin/sh", [tsxShimPath, target], { encoding: "utf8" });
      expect(direct.status, direct.stderr).toBe(0);
      expect(direct.stdout.trim()).toBe("vm-agent:");

      const withFlags = spawnSync(
        "/bin/sh",
        [tsxShimPath, "--no-warnings", "--tsconfig", "tsconfig.json", "--import=./hook.mjs", "--", target, "--once"],
        { encoding: "utf8" },
      );
      expect(withFlags.status, withFlags.stderr).toBe(0);
      expect(withFlags.stdout.trim()).toBe("vm-agent:--once");

      const badFlag = spawnSync("/bin/sh", [tsxShimPath, "-e", "process.exit(0)"], { encoding: "utf8" });
      expect(badFlag.status).toBe(1);
      expect(badFlag.stderr).toContain("retired tsx shim: unsupported flag -e");

      const noTarget = spawnSync("/bin/sh", [tsxShimPath], { encoding: "utf8" });
      expect(noTarget.status).toBe(1);
      expect(noTarget.stderr).toContain("retired tsx shim: target script required");
    } finally {
      fs.rmSync(tmp, { recursive: true, force: true });
    }
  });
});
