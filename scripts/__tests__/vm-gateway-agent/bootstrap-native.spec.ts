import { afterEach, describe, expect, it } from "vitest";
import { spawn } from "node:child_process";
import { mkdtemp, mkdir, readFile, rm, stat, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { resolve } from "node:path";

const roots: string[] = [];
afterEach(async () => { await Promise.all(roots.splice(0).map((root) => rm(root, { recursive: true, force: true }))); });

const mock = `#!/usr/bin/python3
import json, os, pathlib, sys, time
root=pathlib.Path(os.environ['BOOTSTRAP_FIXTURE'])
command=pathlib.Path(sys.argv[0]).name
args=sys.argv[1:]
if command == 'curl':
    if (root/'metadata-down').exists(): sys.exit(7)
    key=args[-1].split('/')[-1]
    known={'id':'4242','token':'{"access_token":"fixture-token"}'}
    value=known.get(key, (root/key).read_text() if (root/key).exists() else '')
    if '-w' in args: sys.stdout.write(value+'\\n'+('200' if key in known or (root/key).exists() else '404'))
    else: print(value)
elif command == 'df':
    print('Filesystem 1024-blocks Used Available Capacity Mounted')
    print('fixture 0 0 33554432 0% /')
elif command == 'iptables' and 'DOCKER-USER' in args:
    # The firewall reads the chain back after installing its managed prefix.
    state = root/'docker-user.json'
    rules = json.loads(state.read_text()) if state.exists() else []
    op, chain, *rest = args[1:] if args[0] == '-w' else args
    if op == '-S':
        for rule in rules: print('-A', chain, *rule)
    elif op == '-I': rules.insert(int(rest[0])-1, rest[1:])
    elif op == '-A': rules.append(rest)
    elif op == '-D': rules.pop(int(rest[0])-1)
    elif op != '-N': sys.exit(2)
    state.write_text(json.dumps(rules))
elif command == 'ufw':
    with (root/'events').open('a') as out: out.write(json.dumps(['ufw', *args])+'\\n')
elif command == 'docker':
    with (root/'events').open('a') as out: out.write(json.dumps(args)+'\\n')
    if args[:2] == ['image', 'inspect']: sys.exit(0 if (root/'cached').exists() and (root/'cached').read_text() == args[-1] else 1)
    if args[0] == 'pull':
        (root/'cached').write_text(args[-1])
        (root/'pull-token').write_text(os.environ.get('OCTOGEE_REGISTRY_TOKEN', ''))
    if args[:2] == ['image', 'prune']: print('Total reclaimed space: 38.2GB')
    if args[0] == 'run':
        while not (root/'stopped').exists(): time.sleep(0.02)
    if args[0] == 'stop':
        while (root/'stop-hangs').exists(): time.sleep(0.02)
        (root/'stopped').touch()
`;

async function bootAssigned(prefix: string, env: Record<string, string> = {}) {
  const root = await mkdtemp(`${tmpdir()}/${prefix}`);
  roots.push(root);
  await mkdir(`${root}/bin`);
  for (const name of ["curl", "df", "docker", "iptables", "ufw"]) await writeFile(`${root}/bin/${name}`, mock, { mode: 0o755 });
  const binaries = resolve(import.meta.dirname, "../../../desktop/image/rootfs/usr/local/bin");
  await writeFile(`${root}/bin/octo-gateway-firewall`, await readFile(`${binaries}/octo-gateway-firewall`), { mode: 0o755 });
  await writeFile(`${root}/bin/octo-desktop-control-secret`, await readFile(`${binaries}/octo-desktop-control-secret`), { mode: 0o755 });
  await writeFile(
    `${root}/bootstrap`,
    (await readFile(`${binaries}/octo-gateway-agent`, "utf8"))
      .replace("/usr/local/bin/octo-gateway-firewall", `${root}/bin/octo-gateway-firewall`)
      .replace("/usr/local/bin/octo-desktop-control-secret", `OCTO_CONTROL_SECRET_DIR="${root}/control-secret" ${root}/bin/octo-desktop-control-secret`),
  );
  for (const [key, value] of Object.entries({ "gateway-id": "b-fixture", "gateway-image": "registry.invalid/gateway@sha256:old", "octogee-api-url": "https://api.invalid" })) {
    await writeFile(`${root}/${key}`, value);
  }
  const child = spawn("bash", [`${root}/bootstrap`], {
    env: { ...process.env, PATH: `${root}/bin:${process.env.PATH}`, BOOTSTRAP_FIXTURE: root, OCTO_VM_STATE_ROOT: `${root}/state`, OCTO_ASSIGNMENT_POLL_SECONDS: "0.05", ...env },
    stdio: ["ignore", "pipe", "pipe"],
  });
  const output = { text: "" };
  child.stdout.on("data", (chunk) => { output.text += chunk; });
  child.stderr.on("data", (chunk) => { output.text += chunk; });
  const done = new Promise<number | null>((accept, reject) => { child.once("close", accept); child.once("error", reject); });
  const events = async () => (await readFile(`${root}/events`, "utf8").catch(() => "")).trim().split("\n").filter(Boolean).map((line) => JSON.parse(line) as string[]);
  await expect.poll(async () => (await events()).some((args) => args[0] === "run"), { timeout: 5_000 }).toBe(true);
  return { root, child, output, done, events };
}

describe("native VM bootstrap supervision", () => {
  it.each(["gateway-image", "gateway-id", "octogee-api-url"])("stops the old registration agent when %s changes without stopping runtime containers", async (attribute) => {
    const root = await mkdtemp(`${tmpdir()}/octogee-bootstrap-`);
    roots.push(root);
    await mkdir(`${root}/bin`);
    for (const name of ["curl", "df", "docker", "iptables", "ufw"]) await writeFile(`${root}/bin/${name}`, mock, { mode: 0o755 });
    const assignment = { "gateway-id": "b-fixture", "gateway-image": "registry.invalid/gateway@sha256:old", "octogee-api-url": "https://api.invalid" };
    for (const [key, value] of Object.entries(assignment)) await writeFile(`${root}/${key}`, value);
    const binaries = resolve(import.meta.dirname, "../../../desktop/image/rootfs/usr/local/bin");
    const script = `${root}/bootstrap`;
    await writeFile(`${root}/bin/octo-gateway-firewall`, await readFile(`${binaries}/octo-gateway-firewall`), { mode: 0o755 });
    await writeFile(`${root}/bin/octo-desktop-control-secret`, await readFile(`${binaries}/octo-desktop-control-secret`), { mode: 0o755 });
    await writeFile(
      script,
      (await readFile(`${binaries}/octo-gateway-agent`, "utf8"))
        .replace("/usr/local/bin/octo-gateway-firewall", `${root}/bin/octo-gateway-firewall`)
        .replace("/usr/local/bin/octo-desktop-control-secret", `OCTO_CONTROL_SECRET_DIR="${root}/control-secret" ${root}/bin/octo-desktop-control-secret`),
    );
    const providers = "registry.example:5000 secret-ref projects/fixture/secrets/registry-pull/versions/3";
    await writeFile(`${root}/registry-credentials`, `${providers}\n`);
    const child = spawn("bash", [script], {
      env: {
        ...process.env, PATH: `${root}/bin:${process.env.PATH}`, BOOTSTRAP_FIXTURE: root, OCTO_VM_STATE_ROOT: `${root}/state`, OCTO_ASSIGNMENT_POLL_SECONDS: "0.05",
        OCTOGEE_REGISTRY_CREDENTIALS_FILE: `${root}/registry-credentials`,
      },
      stdio: ["ignore", "pipe", "pipe"],
    });
    let output = "";
    child.stdout.on("data", (chunk) => { output += chunk; });
    child.stderr.on("data", (chunk) => { output += chunk; });
    const done = new Promise<number | null>((accept, reject) => { child.once("close", accept); child.once("error", reject); });
    const timer = setTimeout(() => child.kill("SIGTERM"), 8_000);
    try {
      await expect.poll(async () => readFile(`${root}/events`, "utf8").catch(() => ""), { timeout: 5_000 }).toContain('"run"');
      await writeFile(`${root}/${attribute}`, `${assignment[attribute as keyof typeof assignment]}-updated`);
      expect(await done, output).toBe(0);
      expect(output).toContain("bootstrap metadata changed; restarting the agent");
      const events = (await readFile(`${root}/events`, "utf8")).trim().split("\n").map((line) => JSON.parse(line) as string[]);
      expect(events.slice(0, 6)).toEqual([
        ["ufw", "status", "verbose"],
        ["ufw", "default", "deny", "incoming"],
        ...[3001, 3003, 30873].map((port) => ["ufw", "allow", "proto", "tcp", "from", "10.117.0.0/17", "to", "any", "port", String(port)]),
        ["ufw", "--force", "enable"],
      ]);
      expect((await stat(`${root}/state/tokens`)).mode & 0o777).toBe(0o700);
      expect(events.filter((args) => args[0] === "stop")).toEqual([["stop", "--time", "20", "octo-gateway-agent"]]);
      expect(events.filter((args) => args[0] === "rm")).toEqual([["rm", "-f", "octo-gateway-agent"]]);
      const runArgs = events.find((args) => args[0] === "run");
      expect(runArgs).toContain(`OCTOGEE_REGISTRY_CREDENTIALS=${providers}`);
      expect(runArgs?.at(-1)).toContain("/usr/local/bin/octogee-vm-gateway-agent");
      expect(runArgs?.at(-1)).toContain("/octogee/scripts/entrypoints/vm-gateway-agent.ts");
      const dockerVerbs = events.filter((args) => args[0] !== "ufw").map((args) => args.slice(0, 2).join(" "));
      expect(dockerVerbs.slice(0, 2)).toEqual(["image inspect", "pull -q"]);
      expect(events.some((args) => args[0] === "login" || args[0] === "logout")).toBe(false);
      expect(await readFile(`${root}/pull-token`, "utf8")).toBe("fixture-token");
      expect(output).not.toContain("fixture-token");
      expect(events.some((args) => args[0] === "image" && args[1] === "prune")).toBe(false);
    } finally {
      clearTimeout(timer);
      if (child.exitCode === null) child.kill("SIGTERM");
      await done;
    }
  });
});

it("keeps the bound agent while metadata is unreachable and restarts once metadata answers with a removed binding", async () => {
  const { root, child, output, done, events } = await bootAssigned("octogee-bootstrap-unreachable-");
  try {
    await writeFile(`${root}/metadata-down`, "");
    await new Promise((r) => setTimeout(r, 600));
    expect(child.exitCode, output.text).toBeNull();
    expect((await events()).filter((args) => args[0] === "stop")).toEqual([]);
    expect(output.text).not.toContain("bootstrap metadata changed");
    expect(output.text.match(/metadata server unreachable; keeping the bound agent/g)).toHaveLength(1);
    await rm(`${root}/metadata-down`);
    await new Promise((r) => setTimeout(r, 300));
    expect(child.exitCode, output.text).toBeNull();
    await rm(`${root}/gateway-id`);
    expect(await done, output.text).toBe(0);
    expect(output.text).toContain("bootstrap metadata changed; restarting the agent");
    expect((await events()).filter((args) => args[0] === "stop")).toEqual([["stop", "--time", "20", "octo-gateway-agent"]]);
  } finally {
    if (child.exitCode === null) child.kill("SIGTERM");
    await done;
  }
});

it("bounds the agent stop when Docker does not answer", async () => {
  const { root, child, output, done } = await bootAssigned("octogee-bootstrap-stop-hang-", { OCTO_AGENT_STOP_TIMEOUT_SECONDS: "1" });
  try {
    await writeFile(`${root}/stop-hangs`, "");
    await writeFile(`${root}/gateway-id`, "b-fixture-updated");
    const exited = await Promise.race([done, new Promise((r) => setTimeout(() => r("still stopping"), 6_000))]);
    expect(exited, output.text).toBe(0);
    expect(output.text).toContain("docker stop did not finish within 1s; killing the agent client");
  } finally {
    await rm(`${root}/stop-hangs`, { force: true });
    if (child.exitCode === null) child.kill("SIGTERM");
    await done;
  }
});

it.each(["omarchy", "x11"])("gives the %s agent the home disk's desktop-home, never the boot disk's login home", async (desktop) => {
  const root = await mkdtemp(`${tmpdir()}/octogee-bootstrap-home-`);
  roots.push(root);
  await mkdir(`${root}/bin`);
  for (const name of ["curl", "df", "docker", "iptables", "ufw"]) await writeFile(`${root}/bin/${name}`, mock, { mode: 0o755 });
  const binaries = resolve(import.meta.dirname, "../../../desktop/image/rootfs/usr/local/bin");
  await writeFile(`${root}/bin/octo-gateway-firewall`, await readFile(`${binaries}/octo-gateway-firewall`), { mode: 0o755 });
  await writeFile(`${root}/bin/octo-desktop-control-secret`, await readFile(`${binaries}/octo-desktop-control-secret`), { mode: 0o755 });
  const script = `${root}/bootstrap`;
  await writeFile(
    script,
    (await readFile(`${binaries}/octo-gateway-agent`, "utf8"))
      .replace("/usr/local/bin/octo-gateway-firewall", `${root}/bin/octo-gateway-firewall`)
      .replace("/usr/local/bin/octo-desktop-control-secret", `OCTO_CONTROL_SECRET_DIR="${root}/control-secret" ${root}/bin/octo-desktop-control-secret`),
  );
  const assignment = { "gateway-id": "b-fixture", "gateway-image": "registry.invalid/gateway@sha256:old", "octogee-api-url": "https://api.invalid", "octogee-computer-desktop": desktop };
  for (const [key, value] of Object.entries(assignment)) await writeFile(`${root}/${key}`, value);
  const child = spawn("bash", [script], {
    env: { ...process.env, PATH: `${root}/bin:${process.env.PATH}`, BOOTSTRAP_FIXTURE: root, OCTO_VM_STATE_ROOT: `${root}/state`, OCTO_ASSIGNMENT_POLL_SECONDS: "0.05" },
    stdio: ["ignore", "pipe", "pipe"],
  });
  const done = new Promise<number | null>((accept, reject) => { child.once("close", accept); child.once("error", reject); });
  const events = async () => (await readFile(`${root}/events`, "utf8").catch(() => "")).trim().split("\n").filter(Boolean).map((line) => JSON.parse(line) as string[]);
  try {
    await expect.poll(async () => (await events()).some((args) => args[0] === "run"), { timeout: 5_000 }).toBe(true);
    const run = (await events()).find((args) => args[0] === "run")!;
    const volumes = run.flatMap((arg, index) => run[index - 1] === "-v" ? [arg] : []);
    expect(volumes).toContain(`${root}/state:${root}/state`);
    expect(volumes).toContain("/run/octogee-desktop-control:/run/octogee-desktop-control:ro");
    expect(volumes.filter((volume) => volume.split(":")[1]?.startsWith(`${root}/state/`))).toEqual([]);
    expect(volumes.some((volume) => volume.startsWith("/home/octo"))).toBe(false);
  } finally {
    child.kill("SIGTERM");
    await done;
  }
});

it("prefetches before assignment, refreshes a changed image, and reuses it without pruning", async () => {
  const root = await mkdtemp(`${tmpdir()}/octogee-bootstrap-prefetch-`);
  roots.push(root);
  await mkdir(`${root}/bin`);
  for (const name of ["curl", "df", "docker", "iptables", "ufw"]) await writeFile(`${root}/bin/${name}`, mock, { mode: 0o755 });
  const binaries = resolve(import.meta.dirname, "../../../desktop/image/rootfs/usr/local/bin");
  await writeFile(`${root}/bin/octo-gateway-firewall`, await readFile(`${binaries}/octo-gateway-firewall`), { mode: 0o755 });
  await writeFile(`${root}/bin/octo-desktop-control-secret`, await readFile(`${binaries}/octo-desktop-control-secret`), { mode: 0o755 });
  const script = `${root}/bootstrap`;
  await writeFile(
    script,
    (await readFile(`${binaries}/octo-gateway-agent`, "utf8"))
      .replace("/usr/local/bin/octo-gateway-firewall", `${root}/bin/octo-gateway-firewall`)
      .replace("/usr/local/bin/octo-desktop-control-secret", `OCTO_CONTROL_SECRET_DIR="${root}/control-secret" ${root}/bin/octo-desktop-control-secret`),
  );
  await writeFile(`${root}/gateway-image`, "registry.invalid/gateway@sha256:old");
  const child = spawn("bash", [script], {
    env: { ...process.env, PATH: `${root}/bin:${process.env.PATH}`, BOOTSTRAP_FIXTURE: root, OCTO_VM_STATE_ROOT: `${root}/state`, OCTO_ASSIGNMENT_POLL_SECONDS: "0.05" },
    stdio: ["ignore", "pipe", "pipe"],
  });
  const done = new Promise<number | null>((accept, reject) => { child.once("close", accept); child.once("error", reject); });
  const events = async () => (await readFile(`${root}/events`, "utf8").catch(() => "")).trim().split("\n").filter(Boolean).map((line) => JSON.parse(line) as string[]);
  try {
    await expect.poll(async () => readFile(`${root}/cached`, "utf8").catch(() => ""), { timeout: 5_000 }).toBe("registry.invalid/gateway@sha256:old");
    expect((await events()).some((args) => args[0] === "run")).toBe(false);
    await writeFile(`${root}/gateway-image`, "registry.invalid/gateway@sha256:next");
    await expect.poll(async () => readFile(`${root}/cached`, "utf8"), { timeout: 5_000 }).toBe("registry.invalid/gateway@sha256:next");
    await writeFile(`${root}/gateway-id`, "b-fixture");
    await writeFile(`${root}/octogee-api-url`, "https://api.invalid");
    await expect.poll(async () => (await events()).some((args) => args[0] === "run"), { timeout: 5_000 }).toBe(true);
    expect((await events()).filter((args) => args[0] === "pull")).toHaveLength(2);
    expect((await events()).filter((args) => args[0] === "image" && args[1] === "rm")).toEqual([["image", "rm", "--", "registry.invalid/gateway@sha256:old"]]);
    expect((await events()).some((args) => args[0] === "image" && args[1] === "prune")).toBe(false);
  } finally {
    child.kill("SIGTERM");
    await done;
  }
});

it("stays in warm standby without starting tenant containers until bound and transitions sub-second on default polling", async () => {
  const root = await mkdtemp(`${tmpdir()}/octogee-bootstrap-warm-`);
  roots.push(root);
  await mkdir(`${root}/bin`);
  for (const name of ["curl", "df", "docker", "iptables", "ufw"]) await writeFile(`${root}/bin/${name}`, mock, { mode: 0o755 });
  const binaries = resolve(import.meta.dirname, "../../../desktop/image/rootfs/usr/local/bin");
  await writeFile(`${root}/bin/octo-gateway-firewall`, await readFile(`${binaries}/octo-gateway-firewall`), { mode: 0o755 });
  await writeFile(`${root}/bin/octo-desktop-control-secret`, await readFile(`${binaries}/octo-desktop-control-secret`), { mode: 0o755 });
  const script = `${root}/bootstrap`;
  await writeFile(
    script,
    (await readFile(`${binaries}/octo-gateway-agent`, "utf8"))
      .replace("/usr/local/bin/octo-gateway-firewall", `${root}/bin/octo-gateway-firewall`)
      .replace("/usr/local/bin/octo-desktop-control-secret", `OCTO_CONTROL_SECRET_DIR="${root}/control-secret" ${root}/bin/octo-desktop-control-secret`),
  );
  await writeFile(`${root}/gateway-image`, "registry.invalid/gateway@sha256:warm");
  await writeFile(`${root}/octogee-claimed`, "false");
  const child = spawn("bash", [script], {
    env: { ...process.env, PATH: `${root}/bin:${process.env.PATH}`, BOOTSTRAP_FIXTURE: root, OCTO_VM_STATE_ROOT: `${root}/state` },
    stdio: ["ignore", "pipe", "pipe"],
  });
  const done = new Promise<number | null>((accept, reject) => { child.once("close", accept); child.once("error", reject); });
  const events = async () => (await readFile(`${root}/events`, "utf8").catch(() => "")).trim().split("\n").filter(Boolean).map((line) => JSON.parse(line) as string[]);
  try {
    await expect.poll(async () => readFile(`${root}/cached`, "utf8").catch(() => ""), { timeout: 5_000 }).toBe("registry.invalid/gateway@sha256:warm");
    await writeFile(`${root}/octogee-claimed`, "true");
    await new Promise((r) => setTimeout(r, 200));
    expect((await events()).some((args) => args[0] === "run")).toBe(false);
    const boundAt = Date.now();
    await writeFile(`${root}/gateway-id`, "b-warm");
    await writeFile(`${root}/octogee-api-url`, "https://api.invalid");
    await expect.poll(async () => (await events()).some((args) => args[0] === "run"), { timeout: 4_500, interval: 25 }).toBe(true);
    expect(Date.now() - boundAt).toBeLessThan(4_500);
  } finally {
    child.kill("SIGTERM");
    await done;
  }
});

it("refreshes bound cluster-pod-cidr firewall and mounts hot-attached home disk before docker run on warm bind", async () => {
  const root = await mkdtemp(`${tmpdir()}/octogee-bootstrap-warm-bind-`);
  roots.push(root);
  await mkdir(`${root}/bin`);
  for (const name of ["curl", "df", "docker", "iptables", "ufw"]) await writeFile(`${root}/bin/${name}`, mock, { mode: 0o755 });
  await writeFile(
    `${root}/bin/mountpoint`,
    `#!/usr/bin/env bash\n[ -f "${root}/home-mounted" ]\n`,
    { mode: 0o755 },
  );
  await writeFile(
    `${root}/bin/octo-home-disk`,
    `#!/usr/bin/env bash\nset -euo pipefail\necho '["octo-home-disk"]' >> "${root}/events"\nrm -rf "${root}/state/tokens" "${root}/state/volumes"\ntouch "${root}/home-mounted"\n`,
    { mode: 0o755 },
  );
  const binaries = resolve(import.meta.dirname, "../../../desktop/image/rootfs/usr/local/bin");
  await writeFile(`${root}/bin/octo-gateway-firewall`, await readFile(`${binaries}/octo-gateway-firewall`), { mode: 0o755 });
  await writeFile(`${root}/bin/octo-desktop-control-secret`, await readFile(`${binaries}/octo-desktop-control-secret`), { mode: 0o755 });
  const script = `${root}/bootstrap`;
  await writeFile(
    script,
    (await readFile(`${binaries}/octo-gateway-agent`, "utf8"))
      .replace("/usr/local/bin/octo-gateway-firewall", `${root}/bin/octo-gateway-firewall`)
      .replace("/usr/local/bin/octo-desktop-control-secret", `OCTO_CONTROL_SECRET_DIR="${root}/control-secret" ${root}/bin/octo-desktop-control-secret`),
  );
  await writeFile(`${root}/gateway-image`, "registry.invalid/gateway@sha256:warm");
  await writeFile(`${root}/octogee-claimed`, "false");
  const child = spawn("bash", [script], {
    env: {
      ...process.env,
      PATH: `${root}/bin:${process.env.PATH}`,
      BOOTSTRAP_FIXTURE: root,
      OCTO_VM_STATE_ROOT: `${root}/state`,
      OCTO_HOME_DISK_BIN: `${root}/bin/octo-home-disk`,
      OCTO_HOME_DEVICE: `${root}/fake-home-dev`,
    },
    stdio: ["ignore", "pipe", "pipe"],
  });
  const done = new Promise<number | null>((accept, reject) => { child.once("close", accept); child.once("error", reject); });
  const events = async () => (await readFile(`${root}/events`, "utf8").catch(() => "")).trim().split("\n").filter(Boolean).map((line) => JSON.parse(line) as string[]);
  try {
    await expect.poll(async () => readFile(`${root}/cached`, "utf8").catch(() => ""), { timeout: 5_000 }).toBe("registry.invalid/gateway@sha256:warm");
    await writeFile(`${root}/fake-home-dev`, "attached");
    await writeFile(`${root}/cluster-pod-cidr`, "10.200.0.0/16");
    await writeFile(`${root}/gateway-id`, "b-warm-bound");
    await writeFile(`${root}/octogee-api-url`, "https://api.invalid");
    await expect.poll(async () => (await events()).some((args) => args[0] === "run"), { timeout: 5_000, interval: 25 }).toBe(true);
    const all = await events();
    const refreshedFwIdx = all.findIndex((args) => args[0] === "ufw" && args.includes("10.200.0.0/16"));
    const homeDiskIdx = all.findIndex((args) => args[0] === "octo-home-disk");
    const runIdx = all.findIndex((args) => args[0] === "run");
    expect(refreshedFwIdx).toBeGreaterThan(-1);
    expect(homeDiskIdx).toBeGreaterThan(-1);
    expect(refreshedFwIdx).toBeLessThan(runIdx);
    expect(homeDiskIdx).toBeLessThan(runIdx);
    expect((await stat(`${root}/state/tokens`)).mode & 0o777).toBe(0o700);
    expect((await stat(`${root}/state/volumes`)).isDirectory()).toBe(true);
  } finally {
    child.kill("SIGTERM");
    await done;
  }
});
