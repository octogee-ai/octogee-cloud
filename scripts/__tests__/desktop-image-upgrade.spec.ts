import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { createServer, type Server } from 'node:net';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { spawnSync } from 'node:child_process';
import { describe, expect, it } from 'vitest';

it('installs desktop packages from a dated Arch snapshot without upgrading the installed OS', () => {
  const dir = mkdtempSync(path.join(tmpdir(), 'vm-upgrade-'));
  try {
    const probe = path.join(dir, 'invocation');
    writeFileSync(path.join(dir, 'pacman'), '#!/bin/sh\nprintf "%s\\n" "${OMARCHY_ALLOW_DIRECT_PACMAN:-}" "$@" > "$UPGRADE_PROBE"\nexit 42\n', { mode: 0o755 });
    const source = readFileSync(path.resolve('../desktop/image/customize.sh'), 'utf8');
    const script = path.join(dir, 'customize.sh');
    writeFileSync(script, source.replaceAll('/tmp/pacman.log', path.join(dir, 'pacman.log')));
    const result = spawnSync('bash', [script], {
      env: { ...process.env, PATH: `${dir}:${process.env.PATH}`, OMARCHY_VERSION: '4.6.0', IMAGE_NAME: 'test', UPGRADE_PROBE: probe, OMARCHY_ALLOW_DIRECT_PACMAN: '' },
      encoding: 'utf8',
    });
    expect(result.status).toBe(1);
    const [optIn, ...args] = readFileSync(probe, 'utf8').trimEnd().split('\n');
    expect(optIn).toBe('1');
    expect(args.slice(0, 5)).toEqual(['--config', path.join(dir, 'pacman-build.conf'), '-Sy', '--noconfirm', '--needed']);
    const config = readFileSync(path.join(dir, 'pacman-build.conf'), 'utf8');
    expect(config).toContain('https://archive.archlinux.org/repos/2026/12/02/$repo/os/$arch');
    expect(config).toContain('CacheServer = https://geo.mirror.pkgbuild.com/$repo/os/$arch');
    expect(config).not.toContain('pkgs.omarchy.org');
    expect(config).toContain('SigLevel = Required DatabaseOptional');
    expect(args).toEqual(expect.arrayContaining(['at-spi2-core', 'python', 'python-pip']));
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

function listenOn(socketPath: string): Promise<Server> {
  return new Promise((resolve, reject) => {
    const server = createServer();
    server.once('error', reject);
    server.listen(socketPath, () => resolve(server));
  });
}

function stageMigrationRun(dir: string) {
  const runtimeDir = path.join(dir, 'run-user-1000');
  mkdirSync(runtimeDir);
  const stubs = {
    pacman: 'exit 0',
    id: 'echo 1000',
    loginctl: 'printf "%s\\n" "$@" >> "$SESSION_PROBE"\n[ "$1" = show-user ] && printf "%s\\n" "$RUNTIME_DIR"\nexit 0',
    systemctl: 'printf "%s\\n" "$@" >> "$SESSION_PROBE"\nexit 0',
    sleep: 'exit 0',
    install: 'printf "%s\\n" "$@" >> "$SESSION_PROBE"\ncat > "$SUDOERS_PROBE"',
    visudo: 'exit 0',
    sudo: 'printf "%s\\n" "${OMARCHY_ALLOW_DIRECT_PACMAN:-}" "$@" > "$MIGRATION_PROBE"\nexit "$MIGRATION_STATUS"',
  };
  for (const [name, body] of Object.entries(stubs)) {
    writeFileSync(path.join(dir, name), `#!/bin/sh\n${body}\n`, { mode: 0o755 });
  }
  const nextStep = path.join(dir, 'desktop-rootfs/usr/share/omarchy/octo-desktop/fetch-wlrctl.sh');
  mkdirSync(path.dirname(nextStep), { recursive: true });
  writeFileSync(nextStep, 'touch "$CONTINUATION_PROBE"\nexit 42\n');
  const source = readFileSync(path.resolve('../desktop/image/customize.sh'), 'utf8');
  const script = path.join(dir, 'customize.sh');
  writeFileSync(script, source.replaceAll('/tmp/pacman.log', path.join(dir, 'pacman.log')));
  const probes = {
    migration: path.join(dir, 'migration'), continued: path.join(dir, 'continued'),
    session: path.join(dir, 'session'), sudoers: path.join(dir, 'sudoers'),
  };
  const run = (migrationStatus: number) => spawnSync('bash', [script], {
    env: {
      ...process.env, PATH: `${dir}:${process.env.PATH}`, OMARCHY_VERSION: '4.6.0', IMAGE_NAME: 'test',
      OMARCHY_ALLOW_DIRECT_PACMAN: '', MIGRATION_PROBE: probes.migration, MIGRATION_STATUS: String(migrationStatus),
      CONTINUATION_PROBE: probes.continued, SESSION_PROBE: probes.session, SUDOERS_PROBE: probes.sudoers, RUNTIME_DIR: runtimeDir,
    },
    encoding: 'utf8',
  });
  return { runtimeDir, probes, run };
}

it.each([0, 37])('runs migrations inside the desktop user\'s session without sudo prompts and propagates migration status %s', async (migrationStatus) => {
  const dir = mkdtempSync(path.join(tmpdir(), 'vm-migration-'));
  let bus: Server | undefined;
  try {
    const { runtimeDir, probes, run } = stageMigrationRun(dir);
    bus = await listenOn(path.join(runtimeDir, 'bus'));
    const result = run(migrationStatus);
    expect(readFileSync(probes.session, 'utf8').trimEnd().split('\n')).toEqual([
      'enable-linger', 'octo',
      'start', 'user@1000.service',
      'show-user', 'octo', '--property=RuntimePath', '--value',
      '-m', '0440', '/dev/stdin', '/etc/sudoers.d/zz-octo-build',
    ]);
    expect(readFileSync(probes.sudoers, 'utf8')).toBe('Defaults:octo !authenticate\n');
    expect(readFileSync(probes.migration, 'utf8').trimEnd().split('\n')).toEqual([
      '', '-H', '-u', 'octo', 'env', `XDG_RUNTIME_DIR=${runtimeDir}`, `DBUS_SESSION_BUS_ADDRESS=unix:path=${runtimeDir}/bus`, 'bash', '-lc', 'omarchy migrate',
    ]);
    expect(result.status).toBe(migrationStatus === 0 ? 42 : migrationStatus);
    expect(existsSync(probes.continued)).toBe(migrationStatus === 0);
  } finally {
    bus?.close();
    rmSync(dir, { recursive: true, force: true });
  }
});

it('refuses to migrate when the desktop user\'s session bus never appears', () => {
  const dir = mkdtempSync(path.join(tmpdir(), 'vm-migration-'));
  try {
    const { runtimeDir, probes, run } = stageMigrationRun(dir);
    const result = run(0);
    expect(result.status).toBe(1);
    expect(result.stderr).toContain(`octo's user session bus never appeared at ${runtimeDir}/bus`);
    expect(existsSync(probes.sudoers)).toBe(false);
    expect(existsSync(probes.migration)).toBe(false);
    expect(existsSync(probes.continued)).toBe(false);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

it.each(["4.6.0-1", "4.5.0-3", "4.7.0-1", ""])("records the installed Omarchy version and refuses a stale or missing result (%s)", version => {
  const dir = mkdtempSync(path.join(tmpdir(), "vm-version-"));
  try {
    const source = readFileSync(path.resolve("../desktop/image/customize.sh"), "utf8");
    const fn = source.match(/^record_image_identity\(\) \{[\s\S]*?^\}/m)?.[0] ?? "";
    const envFile = path.join(dir, "vm.env");
    const result = spawnSync("bash", ["-c", `${fn.replaceAll("/etc/octogee-computer.env", envFile)}
omarchy() { printf '%s\\n' "$TEST_VERSION"; }
record_image_identity`], {
      env: { ...process.env, OMARCHY_VERSION: "4.6.0", OMARCHY_PACKAGE_VERSION: "4.6.0-1", IMAGE_NAME: "candidate", TEST_VERSION: version }, encoding: "utf8",
    });
    if (version === "4.6.0-1") {
      expect(result.status).toBe(0);
      expect(readFileSync(envFile, "utf8")).toBe("OMARCHY_ISO_VERSION=4.6.0\nOMARCHY_VERSION=4.6.0-1\nIMAGE_NAME=candidate\n");
    } else {
      expect(result.status).not.toBe(0);
      expect(existsSync(envFile)).toBe(false);
    }
  } finally { rmSync(dir, { recursive: true, force: true }); }
});

it.each([
  ["0.56.2-4", "7644cecdb947060682891a0db2a0cdc5c0b9e704"],
  ["0.57.0-2", "2e03a09a92ba8b0adcd2840a69d84ffc2174b886"],
  ["0.57.2-12", "2e03a09a92ba8b0adcd2840a69d84ffc2174b886"],
  ["1:0.57.2-12", "2e03a09a92ba8b0adcd2840a69d84ffc2174b886"],
  ["0.57.3-1", null],
])("selects the release-matched Hyprbars commit for Hyprland %s", (version, commit) => {
  const source = readFileSync(path.resolve("../desktop/image/customize.sh"), "utf8");
  const select = source.match(/^select_hyprbars_commit\(\) \{[\s\S]*?^\}/m)?.[0] ?? "";
  const result = spawnSync("bash", ["-c", `${select}\nselect_hyprbars_commit "$1"`, "hyprbars-pin", version], { encoding: "utf8" });
  if (commit) {
    expect(result.status).toBe(0);
    expect(result.stdout.trim()).toBe(commit);
  } else {
    expect(result.status).toBe(1);
    expect(result.stderr).toContain(`No Hyprbars pin for installed Hyprland ${version}`);
  }
});

describe("enroll_boot_unlock_key", () => {
  const enroll = (input: string, env: Record<string, string> = {}) => {
    const dir = mkdtempSync(path.join(tmpdir(), "boot-key-"));
    try {
      const source = readFileSync(path.resolve("../desktop/image/customize.sh"), "utf8");
      const fn = source.match(/^enroll_boot_unlock_key\(\) \{[\s\S]*?^\}/m)?.[0] ?? "";
      const calls = path.join(dir, "calls");
      const result = spawnSync("bash", ["-c", `${fn}
findmnt() { printf '/dev/mapper/root[/@]\\n'; }
lsblk() { [[ -n "\${TEST_UNENCRYPTED:-}" ]] && { printf '/dev/sda2 btrfs\\n/dev/sda \\n'; return; }; printf '/dev/mapper/root btrfs\\n/dev/sda2 crypto_LUKS\\n/dev/sda \\n'; }
omarchy-setup-security-passwordless-login() { printf 'enroll %s <%s>\\n' "$*" "$(cat)" >> "$CALLS"; return "\${TEST_ENROLL_STATUS:-0}"; }
cryptsetup() {
  if [[ "$1" == open ]]; then printf 'cryptsetup %s\\n' "$*" >> "$CALLS"; return "\${TEST_OPEN_STATUS:-0}"; fi
  printf 'cryptsetup %s <%s>\\n' "$*" "$(cat)" >> "$CALLS"
}
exec 3<&0 </dev/null
enroll_boot_unlock_key`], { env: { ...process.env, CALLS: calls, ...env }, input, encoding: "utf8" });
      return { status: result.status, stderr: result.stderr, calls: existsSync(calls) ? readFileSync(calls, "utf8").trimEnd().split("\n") : [] };
    } finally { rmSync(dir, { recursive: true, force: true }); }
  };
  const enrollKey = "enroll __enable always <4071>";
  const openWithKey = "cryptsetup open --test-passphrase --key-file /crypto_keyfile.bin /dev/sda2";

  it("enrolls the key file, proves it opens the volume, then removes the install passphrase", () => {
    expect(enroll("4071")).toMatchObject({ status: 0, calls: [enrollKey, openWithKey, "cryptsetup luksRemoveKey /dev/sda2 --key-file - <4071>"] });
  });

  it("keeps the install passphrase when the enrolled key does not open the volume", () => {
    const result = enroll("4071", { TEST_OPEN_STATUS: "2" });
    expect(result).toMatchObject({ status: 1, calls: [enrollKey, openWithKey] });
    expect(result.stderr).toContain("keeping the install passphrase");
  });

  it("stops when Omarchy cannot enroll the key file", () => {
    expect(enroll("4071", { TEST_ENROLL_STATUS: "1" })).toMatchObject({ status: 1, calls: [enrollKey] });
  });

  it("fails before touching the volume when no passphrase arrives on stdin", () => {
    const result = enroll("");
    expect(result).toMatchObject({ status: 1, calls: [] });
    expect(result.stderr).toContain("LUKS passphrase on stdin");
  });

  it("refuses a root the installer did not encrypt", () => {
    const result = enroll("4071", { TEST_UNENCRYPTED: "1" });
    expect(result).toMatchObject({ status: 1, calls: [] });
    expect(result.stderr).toContain("not a LUKS volume");
  });
});
