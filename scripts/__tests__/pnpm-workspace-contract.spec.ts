import { execFileSync } from "node:child_process";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { fileURLToPath } from "node:url";
import { describe, expect, it } from "vitest";

const GIT_BIN = "/usr/bin/git";
const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");

const WORKSPACE_PACKAGES = [
  "shared",
  "core",
  "core-testing",
  "platform-api",
  "llm-broker",
  "fleet-controller",
  "provisioning-service",
  "gateway-edge",
  "gateway-supervisor",
  "gateway-router",
  "mattermost-callback-router",
  "npm-cache-proxy",
  "vm-gateway-agent",
  "scripts",
  "tests",
] as const;

const INTERNAL_LIBRARIES = ["@octogee/shared", "@octogee/core", "@octogee/core-testing"] as const;

function readJson(relPath: string): Record<string, any> {
  return JSON.parse(fs.readFileSync(path.join(REPO_ROOT, relPath), "utf8")) as Record<string, any>;
}

describe("pnpm workspace contract", () => {
  it("pins pnpm@12.23.0 with root workspace config, multi-platform architectures, and 7-day release-age cooldown", () => {
    const rootPkg = readJson("package.json");
    expect(rootPkg.packageManager).toBe("pnpm@12.23.0");
    expect(rootPkg.workspaces).toBeUndefined();

    const workspaceYaml = fs.readFileSync(path.join(REPO_ROOT, "pnpm-workspace.yaml"), "utf8");
    for (const pkg of WORKSPACE_PACKAGES) {
      expect(workspaceYaml).toContain(`- ${pkg}`);
    }
    expect(workspaceYaml).toContain("- gateway/extensions/platform/*");
    expect(workspaceYaml).toContain("minimumReleaseAge: 10080");
    expect(workspaceYaml).toMatch(/os:\s*\n\s*- linux\s*\n\s*- darwin/);
    expect(workspaceYaml).toMatch(/cpu:\s*\n\s*- x64\s*\n\s*- arm64/);

    const lockfile = fs.readFileSync(path.join(REPO_ROOT, "pnpm-lock.yaml"), "utf8");
    expect(lockfile).toContain("linux-x64");
    expect(lockfile).toContain("darwin-arm64");
  });

  it("uses workspace:* for all internal @octogee/* dependencies and removes sync-local-file-deps hooks", () => {
    for (const pkg of WORKSPACE_PACKAGES) {
      const manifest = readJson(`${pkg}/package.json`);
      for (const section of ["dependencies", "devDependencies", "optionalDependencies"]) {
        const deps = (manifest[section] ?? {}) as Record<string, string>;
        for (const lib of INTERNAL_LIBRARIES) {
          if (lib in deps) {
            expect(deps[lib], `${pkg}/package.json ${section}.${lib}`).toBe("workspace:*");
          }
        }
      }
      for (const [scriptName, scriptCmd] of Object.entries((manifest.scripts ?? {}) as Record<string, string>)) {
        expect(scriptCmd, `${pkg}/package.json scripts.${scriptName}`).not.toContain("sync-local-file-deps");
        expect(scriptCmd, `${pkg}/package.json scripts.${scriptName}`).not.toContain("verify-committed-dist");
      }
    }
  });

  it("keeps shared/dist, core/dist, and core-testing/dist untracked and gitignored", () => {
    // Source archives contain no Git index. Exercise their ignore rules in a
    // fresh repository while checking the real index in every checkout.
    const archive = !fs.existsSync(path.join(REPO_ROOT, ".git"));
    const cwd = archive ? fs.mkdtempSync(path.join(os.tmpdir(), "octogee-ignore-")) : REPO_ROOT;
    try {
      if (archive) {
        execFileSync(GIT_BIN, ["init", "--quiet"], { cwd });
        fs.copyFileSync(path.join(REPO_ROOT, ".gitignore"), path.join(cwd, ".gitignore"));
      }
      for (const pkg of ["shared", "core", "core-testing"]) {
        if (!archive) {
          const tracked = execFileSync(GIT_BIN, ["ls-files", `${pkg}/dist`], { cwd, encoding: "utf8" });
          expect(tracked, `${pkg}/dist must not be tracked in git`).toBe("");
        }
        const file = `${pkg}/dist/index.js`;
        const ignored = execFileSync(GIT_BIN, ["check-ignore", "--no-index", file], { cwd, encoding: "utf8" });
        expect(ignored.trim()).toBe(file);
      }
    } finally {
      if (archive) fs.rmSync(cwd, { recursive: true, force: true });
    }
  });

  it("configures TypeScript project references across shared -> core -> core-testing", () => {
    const rootTsconfig = readJson("tsconfig.json");
    expect(rootTsconfig.references).toEqual([
      { path: "./shared" },
      { path: "./core" },
      { path: "./core-testing" },
    ]);
    expect(readJson("shared/tsconfig.json").compilerOptions.composite).toBe(true);
    expect(readJson("core/tsconfig.json").compilerOptions.composite).toBe(true);
    expect(readJson("core/tsconfig.json").references).toEqual([{ path: "../shared" }]);
    expect(readJson("core-testing/tsconfig.json").compilerOptions.composite).toBe(true);
    expect(readJson("core-testing/tsconfig.json").references).toEqual([
      { path: "../shared" },
      { path: "../core" },
    ]);
  });

  it("retires legacy local-file-deps, committed-dist, overlay scripts and workspace package-lock.json files", () => {
    for (const retired of [
      "scripts/ops/sync-local-file-deps.mjs",
      "scripts/ops/verify-committed-dist.mjs",
      "scripts/ops/overlay.mjs",
      "package-lock.json",
      ...WORKSPACE_PACKAGES.map((pkg) => `${pkg}/package-lock.json`),
    ]) {
      expect(fs.existsSync(path.join(REPO_ROOT, retired)), retired).toBe(false);
    }
  });

  it("resolves @octogee/shared and runtime dependencies from @octogee/core in filtered --prod installs", () => {
    const scratch = fs.mkdtempSync(path.join(os.tmpdir(), "octogee-pnpm-prod-"));
    try {
      for (const file of ["package.json", "pnpm-workspace.yaml", "pnpm-lock.yaml"]) {
        fs.copyFileSync(path.join(REPO_ROOT, file), path.join(scratch, file));
      }
      fs.cpSync(path.join(REPO_ROOT, "vendor/picomatch"), path.join(scratch, "vendor/picomatch"), { recursive: true });
      for (const pkg of ["shared", "core"]) {
        fs.mkdirSync(path.join(scratch, pkg), { recursive: true });
        fs.copyFileSync(path.join(REPO_ROOT, pkg, "package.json"), path.join(scratch, pkg, "package.json"));
        fs.cpSync(path.join(REPO_ROOT, pkg, "dist"), path.join(scratch, pkg, "dist"), { recursive: true });
      }
      for (const consumer of ["scripts"]) {
        fs.mkdirSync(path.join(scratch, consumer), { recursive: true });
        fs.copyFileSync(path.join(REPO_ROOT, consumer, "package.json"), path.join(scratch, consumer, "package.json"));
      }

      execFileSync(
        "pnpm",
        [
          "install",
          "--prefer-offline",
          "--frozen-lockfile",
          "--prod",
          "--ignore-scripts",
          "--filter",
          "@octogee/core...",
          "--filter",
          "@octogee/scripts...",
        ],
        { cwd: scratch, stdio: "pipe" },
      );

      const resolved = JSON.parse(
        execFileSync(
          process.execPath,
          [
            "--input-type=module",
            "-e",
            `import { createRequire } from "node:module";
             await import("./core/dist/openclaw-workspace-bootstrap.js");
             await import("./core/dist/platform-state/index.js");
             const coreReq = createRequire(new URL("./core/package.json", import.meta.url));
             console.log(JSON.stringify({
               shared: coreReq.resolve("@octogee/shared"),
               secretManager: coreReq.resolve("@google-cloud/secret-manager/package.json"),
             }));`,
          ],
          { cwd: scratch, encoding: "utf8" },
        ).trim(),
      ) as { shared: string; secretManager: string };
      expect(resolved.shared).toContain("shared/dist/types/index.js");
      expect(resolved.secretManager).toContain("@google-cloud/secret-manager");
    } finally {
      fs.rmSync(scratch, { recursive: true, force: true });
    }
  }, 60_000);
});
