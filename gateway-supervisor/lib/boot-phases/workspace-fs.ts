import * as os from "node:os";
import * as path from "node:path";
import {
  BootExit,
  GATEWAY_CLASS_ISOLATED,
  GATEWAY_CLASS_SHARED,
  type BootDeps,
  type GatewayClass,
} from "./types.js";

const DEFAULT_GIT_SSH_HOST = "octogee-gitea-ssh.octogee.svc.cluster.local";
const VALID_SLUG_RE = /^[a-z0-9-]+$/;
const WORKSPACE_SUBDIRS = ["customers", "identity", "secrets", "agents"] as const;
const CANONICAL_RUNTIME_ROOTS = ["npm", "extensions"] as const;

export function ensureWorkspaceStructure(
  deps: Pick<BootDeps, "env" | "fs" | "stderr">,
  openclawDir: string,
): { gatewayId: string } {
  deps.fs.mkdir(openclawDir);
  deps.fs.chmod(openclawDir, 0o700);
  for (const subdir of WORKSPACE_SUBDIRS) {
    deps.fs.mkdir(path.join(openclawDir, subdir));
  }

  const mmSecretsPath = path.join(openclawDir, "secrets", "mattermost-accounts.json");
  if (!deps.fs.isFile(mmSecretsPath)) {
    deps.fs.writeFile(mmSecretsPath, "{}\n", 0o600);
  }
  deps.fs.chmod(mmSecretsPath, 0o600);

  const gatewayId = deps.env.GATEWAY_ID;
  if (!gatewayId) {
    deps.stderr("GATEWAY_ID env var is required (set via Helm values.env.gatewayId)\n");
    throw new BootExit(1);
  }
  deps.env.GATEWAY_ID = gatewayId;
  return { gatewayId };
}

export function writeGiteaSshConfig(
  deps: Pick<BootDeps, "env" | "paths" | "fs" | "log">,
  options: {
    gatewayClass: GatewayClass;
    openclawDir: string;
    builderSlug: string;
  },
): void {
  const gitSshHost = deps.env.GIT_SSH_HOST || DEFAULT_GIT_SSH_HOST;
  if (
    options.gatewayClass === GATEWAY_CLASS_ISOLATED &&
    !VALID_SLUG_RE.test(options.builderSlug)
  ) {
    deps.log("FATAL: a valid user slug is required for user SSH");
    throw new BootExit(1);
  }

  const sshDir = path.join(deps.paths.homeDir, ".ssh");
  deps.fs.mkdir(sshDir);

  const lines = [
    "Host gitea",
    `  HostName ${gitSshHost}`,
    "  Port 2222",
    "  User git",
    "  StrictHostKeyChecking no",
    "  UserKnownHostsFile /dev/null",
    "  LogLevel ERROR",
  ];
  if (options.gatewayClass === GATEWAY_CLASS_ISOLATED) {
    lines.push(
      `  IdentityFile ${options.openclawDir}/customer-keys/${options.builderSlug}/id_ed25519`,
      "  IdentitiesOnly yes",
    );
  }

  const sshConfigPath = path.join(sshDir, "config");
  deps.fs.writeFile(sshConfigPath, `${lines.join("\n")}\n`, 0o600);
  deps.fs.chmod(sshConfigPath, 0o600);
  deps.log(`SSH config written for Gitea (host: ${gitSshHost}, class: ${options.gatewayClass})`);
}

function ensureGitExcludeEntry(
  fsApi: BootDeps["fs"],
  configDir: string,
  runtimeName: string,
): void {
  const excludePath = path.join(configDir, ".git", "info", "exclude");
  const entry = `/${runtimeName}`;
  if (fsApi.isFile(excludePath)) {
    const existingLines = fsApi.readFile(excludePath).split("\n");
    if (existingLines.includes(entry)) return;
  }
  fsApi.appendFile(excludePath, `${entry}\n`);
}

async function checkTrackedRuntimeRootConflict(
  deps: Pick<BootDeps, "env" | "paths" | "spawn" | "log">,
  configDir: string,
  runtimeName: string,
): Promise<void> {
  const result = await deps.spawn.run(
    deps.paths.gitBinary,
    ["-C", configDir, "ls-files", "--", runtimeName, `${runtimeName}/**`],
    { env: deps.env, captureStdout: true },
  );
  if (result.stdout.trim().length > 0) {
    deps.log(`FATAL: tracked system_config path conflicts with OpenClaw runtime root: ${runtimeName}`);
    throw new BootExit(1);
  }
}

export async function prepareCanonicalPluginRoots(
  deps: Pick<BootDeps, "env" | "paths" | "fs" | "spawn" | "log">,
  options: {
    gatewayClass: GatewayClass;
    openclawDir: string;
    openclawConfigPath: string;
    durableRebuildHeld?: boolean;
  },
): Promise<void> {
  if (options.gatewayClass === GATEWAY_CLASS_SHARED) return;
  const configDir = path.dirname(options.openclawConfigPath);
  if (configDir === options.openclawDir) return;

  const unversionedHeldConfig = options.durableRebuildHeld && !deps.fs.lstat(path.join(configDir, ".git"));
  let quarantineDir = "";
  for (const runtimeName of CANONICAL_RUNTIME_ROOTS) {
    const runtimeRoot = path.join(configDir, runtimeName);
    if (options.gatewayClass === GATEWAY_CLASS_ISOLATED && !unversionedHeldConfig) {
      await checkTrackedRuntimeRootConflict(deps, configDir, runtimeName);
      ensureGitExcludeEntry(deps.fs, configDir, runtimeName);
    }

    const stat = deps.fs.lstat(runtimeRoot);
    if (stat?.isSymbolicLink()) {
      const target = deps.fs.readlink(runtimeRoot);
      if (target !== path.join(options.openclawDir, runtimeName)) {
        deps.log(`FATAL: unrecognized system_config runtime alias: ${runtimeName}`);
        throw new BootExit(1);
      }
      deps.fs.unlink(runtimeRoot);
    } else if (stat) {
      if (!quarantineDir) {
        const tmpBase = deps.env.TMPDIR || os.tmpdir();
        quarantineDir = deps.fs.mkdtemp(path.join(tmpBase, "openclaw-system-config."));
      }
      deps.fs.rename(runtimeRoot, path.join(quarantineDir, runtimeName));
      deps.log(`Existing system_config runtime root quarantined: ${runtimeName}`);
    }
  }
  deps.log("Config-adjacent plugin aliases retired");
}

function replaceWithSymlink(fsApi: BootDeps["fs"], source: string, destination: string): void {
  const existing = fsApi.lstat(destination);
  if (existing?.isSymbolicLink()) {
    if (fsApi.readlink(destination) === source) return;
    fsApi.unlink(destination);
  } else if (existing) {
    fsApi.rm(destination, { recursive: true, force: true });
  }
  fsApi.symlink(source, destination);
}

export function projectImagePlugins(
  deps: Pick<BootDeps, "paths" | "fs" | "log">,
  openclawDir: string,
): void {
  if (deps.fs.isDirectory(deps.paths.imageExtensionsDir)) {
    replaceWithSymlink(
      deps.fs,
      deps.paths.imageExtensionsDir,
      path.join(openclawDir, "extensions"),
    );
    deps.log("Plugin extensions projected from image");
  }

  if (deps.fs.isDirectory(deps.paths.runtimeDepsNpmDir)) {
    replaceWithSymlink(deps.fs, deps.paths.runtimeDepsNpmDir, path.join(openclawDir, "npm"));
    deps.log("OpenClaw runtime plugins projected from /opt/openclaw-runtime-deps/npm");
    return;
  }

  deps.log("FATAL: /opt/openclaw-runtime-deps absent — required runtime plugins unavailable");
  throw new BootExit(1);
}
