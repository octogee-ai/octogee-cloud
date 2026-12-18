import { spawnSync } from "node:child_process";
import { cpSync, mkdirSync, mkdtempSync, readFileSync, rmSync, symlinkSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { afterEach, describe, expect, it } from "vitest";

const repo = path.resolve(import.meta.dirname, "../..");
const roots: string[] = [];
const bootIdentitySource = readFileSync(
  path.join(repo, "gateway-supervisor/go/internal/identity/identity.go"),
  "utf8",
);
const preBootSource = readFileSync(
  path.join(repo, "gateway-supervisor/go/internal/gatewayboot/pre_boot_config.go"),
  "utf8",
);
const bootTypesSource = readFileSync(
  path.join(repo, "gateway-supervisor/go/internal/gatewayboot/types.go"),
  "utf8",
);

afterEach(() => {
  for (const root of roots.splice(0)) rmSync(root, { recursive: true, force: true });
});

describe("workspace identity boot in the gateway package layout", () => {
  it("writes and preserves workspace-identity-boot in gateway boot", () => {
    expect(bootIdentitySource).toContain("workspace-identity-boot");
    expect(bootTypesSource).toContain("BeginWorkspaceIdentityBoot: identity.BeginWorkspaceIdentityBoot");
    expect(preBootSource).toContain("deps.BeginWorkspaceIdentityBoot(deps.Env)");
  });

  it.each(["shared", "isolated"])("boots %s with dependencies installed under scripts", gatewayClass => {
    const root = mkdtempSync(path.join(tmpdir(), "workspace-identity-boot-"));
    roots.push(root);
    mkdirSync(path.join(root, "core"));
    cpSync(path.join(repo, "core/package.json"), path.join(root, "core/package.json"));
    cpSync(path.join(repo, "core/dist"), path.join(root, "core/dist"), { recursive: true });
    mkdirSync(path.join(root, "scripts"));
    symlinkSync(path.join(repo, "scripts/node_modules"), path.join(root, "scripts/node_modules"));
    const result = spawnSync(
      process.execPath,
      [
        "--input-type=module",
        "-e",
        'import { beginWorkspaceIdentityBoot } from "@octogee/core/openclaw-workspace-bootstrap"; beginWorkspaceIdentityBoot();',
      ],
      {
        cwd: path.join(root, "scripts"),
        encoding: "utf8",
        env: {
          PATH: process.env.PATH,
          GATEWAY_CLASS: gatewayClass,
          OPENCLAW_CONTROL_IDENTITY: "per-user",
          GATEWAY_ID: "test-gateway",
          OPENCLAW_DIR: root,
        },
      },
    );
    expect(result.status, result.stderr).toBe(0);
    if (gatewayClass === "isolated") {
      expect(readFileSync(path.join(root, "workspace-identity-boot"), "utf8")).toMatch(/^[0-9a-f-]{36}$/u);
    }
  });
});
