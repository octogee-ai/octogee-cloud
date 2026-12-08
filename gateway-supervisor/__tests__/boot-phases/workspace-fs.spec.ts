import { describe, expect, it, vi } from "vitest";
import {
  BootExit,
  ensureWorkspaceStructure,
  prepareCanonicalPluginRoots,
  projectImagePlugins,
  writeGiteaSshConfig,
} from "../../lib/boot-phases/index.js";
import { createMockBootDeps } from "./test-deps.js";

describe("boot-phases/workspace-fs", () => {
  it("creates workspace dirs, strips permissions to 0o700, seeds mattermost-accounts.json at 0o600, and requires GATEWAY_ID", () => {
    const { deps } = createMockBootDeps({ env: { GATEWAY_ID: "gw-1" } });
    const result = ensureWorkspaceStructure(deps, "/home/node/.openclaw");

    expect(result).toEqual({ gatewayId: "gw-1" });
    expect(deps.fs.chmod).toHaveBeenCalledWith("/home/node/.openclaw", 0o700);
    expect(deps.fs.writeFile).toHaveBeenCalledWith(
      "/home/node/.openclaw/secrets/mattermost-accounts.json",
      "{}\n",
      0o600,
    );
    expect(deps.fs.chmod).toHaveBeenCalledWith(
      "/home/node/.openclaw/secrets/mattermost-accounts.json",
      0o600,
    );

    const missingId = createMockBootDeps({ env: {} });
    expect(() => ensureWorkspaceStructure(missingId.deps, "/home/node/.openclaw")).toThrow(BootExit);
    expect(missingId.stderrLines.join("")).toContain("GATEWAY_ID env var is required");
  });

  it("writes Gitea SSH config with 0o600 and validates isolated slugs", () => {
    const isolated = createMockBootDeps({ env: { GIT_SSH_HOST: "gitea.local" } });
    writeGiteaSshConfig(isolated.deps, {
      gatewayClass: "isolated",
      openclawDir: "/home/node/.openclaw",
      builderSlug: "alice-1",
    });
    expect(isolated.deps.fs.writeFile).toHaveBeenCalledWith(
      expect.stringMatching(/\.ssh\/config$/),
      expect.stringContaining("IdentityFile /home/node/.openclaw/customer-keys/alice-1/id_ed25519"),
      0o600,
    );
    expect(isolated.deps.fs.chmod).toHaveBeenCalledWith(expect.stringMatching(/\.ssh\/config$/), 0o600);

    const badSlug = createMockBootDeps();
    expect(() =>
      writeGiteaSshConfig(badSlug.deps, {
        gatewayClass: "isolated",
        openclawDir: "/home/node/.openclaw",
        builderSlug: "../escape",
      }),
    ).toThrow(BootExit);
    expect(badSlug.logs).toContain("FATAL: a valid user slug is required for user SSH");
  });

  it.each([false, true])("preserves existing checkout conflict detection (held: %s)", async durableRebuildHeld => {
    const conflict = createMockBootDeps({
      fs: { lstat: vi.fn((target) => target.endsWith("/.git") ? { isSymbolicLink: () => false } : undefined) },
    });
    conflict.runMock.mockResolvedValueOnce({ status: 0, stdout: "npm/pkg.json\n" });
    await expect(
      prepareCanonicalPluginRoots(conflict.deps, {
        gatewayClass: "isolated",
        openclawDir: "/home/node/.openclaw",
        openclawConfigPath: "/home/node/.openclaw/system_config/openclaw.json",
        durableRebuildHeld,
      }),
    ).rejects.toThrow(BootExit);
    expect(conflict.logs).toContain(
      "FATAL: tracked system_config path conflicts with OpenClaw runtime root: npm",
    );
  });

  it("lazily quarantines non-symlink runtime roots without rm -rf", async () => {
    const quarantine = createMockBootDeps({
      env: { TMPDIR: "/var/tmp" },
      fs: {
        lstat: vi.fn((p) => (p.endsWith("/npm") ? { isSymbolicLink: () => false } : undefined)),
      },
    });
    await prepareCanonicalPluginRoots(quarantine.deps, {
      gatewayClass: "isolated",
      openclawDir: "/home/node/.openclaw",
      openclawConfigPath: "/home/node/.openclaw/system_config/openclaw.json",
    });
    expect(quarantine.deps.fs.mkdtemp).toHaveBeenCalledTimes(1);
    expect(quarantine.deps.fs.rename).toHaveBeenCalledWith(
      "/home/node/.openclaw/system_config/npm",
      "/var/tmp/openclaw-system-config.abcdef/npm",
    );
    expect(quarantine.deps.fs.rm).not.toHaveBeenCalled();
  });

  it("projects /octogee/extensions when present and fails if /opt/openclaw-runtime-deps/npm is absent", () => {
    const present = createMockBootDeps({
      fs: {
        isDirectory: vi.fn(() => true),
        lstat: vi.fn(() => ({ isSymbolicLink: () => true })),
      },
    });
    projectImagePlugins(present.deps, "/home/node/.openclaw");
    expect(present.deps.fs.symlink).toHaveBeenCalledWith(
      "/octogee/extensions",
      "/home/node/.openclaw/extensions",
    );
    expect(present.deps.fs.symlink).toHaveBeenCalledWith(
      "/opt/openclaw-runtime-deps/npm",
      "/home/node/.openclaw/npm",
    );

    const missingNpm = createMockBootDeps({
      fs: { isDirectory: vi.fn(() => false) },
    });
    expect(() => projectImagePlugins(missingNpm.deps, "/home/node/.openclaw")).toThrow(BootExit);
    expect(missingNpm.logs).toContain(
      "FATAL: /opt/openclaw-runtime-deps absent — required runtime plugins unavailable",
    );
  });

  it("preserves the shipped extension alias across a restart and unlinks only the stale npm alias", () => {
    const extensions = "/home/node/.openclaw/extensions";
    const npm = "/home/node/.openclaw/npm";
    const mounted = createMockBootDeps({
      fs: {
        isDirectory: vi.fn(() => true),
        lstat: vi.fn(() => ({ isSymbolicLink: () => true })),
        readlink: vi.fn((target) => target === extensions ? "/octogee/extensions" : "/retired/npm"),
      },
    });

    projectImagePlugins(mounted.deps, "/home/node/.openclaw");

    expect(mounted.deps.fs.rm).not.toHaveBeenCalled();
    expect(mounted.deps.fs.unlink).toHaveBeenCalledExactlyOnceWith(npm);
    expect(mounted.deps.fs.symlink).toHaveBeenCalledExactlyOnceWith("/opt/openclaw-runtime-deps/npm", npm);
  });
});
