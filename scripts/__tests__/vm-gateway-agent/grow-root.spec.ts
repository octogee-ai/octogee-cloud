import { execFile } from "node:child_process";
import { mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { resolve } from "node:path";
import { promisify } from "node:util";
import { afterEach, describe, expect, it } from "vitest";

const run = promisify(execFile);
const script = resolve(import.meta.dirname, "../../../desktop/image/rootfs/usr/local/bin/octo-grow-root");
const roots: string[] = [];
afterEach(async () => { await Promise.all(roots.splice(0).map((root) => rm(root, { recursive: true, force: true }))); });

const GIB = 1024 ** 3;
const mock = `#!/usr/bin/python3
import json, os, pathlib, sys
root = pathlib.Path(os.environ['GROW_FIXTURE'])
command = pathlib.Path(sys.argv[0]).name
args = sys.argv[1:]
stdin = sys.stdin.read() if command == 'sfdisk' else ''
with (root / 'calls').open('a') as out: out.write(json.dumps([command, *args, *([stdin] if stdin else [])]) + '\\n')
layout = json.loads((root / 'layout.json').read_text())
if command == 'findmnt': print('/dev/sda2[/@]' if layout.get('unencrypted') else '/dev/mapper/root[/@]')
elif command == 'lsblk' and args[0] == '-nsrpo' and layout.get('unencrypted'): print('/dev/sda2 btrfs\\n/dev/sda ')
elif command == 'lsblk' and args[0] == '-nsrpo': print('/dev/mapper/root btrfs\\n/dev/sda2 crypto_LUKS\\n/dev/sda ')
elif command == 'lsblk' and args[-1] == '/dev/sda2': print(f"sda 2 {layout['start']} {layout['size']}")
elif command == 'lsblk': print(layout['disk'])
elif command == 'sfdisk' and layout.get('sfdiskFails'): sys.exit(3)
elif command == 'cryptsetup' and layout.get('cryptsetupFails'): sys.exit(4)
`;

async function fixture(layout: Record<string, unknown>) {
  const root = await mkdtemp(`${tmpdir()}/octogee-grow-root-`);
  roots.push(root);
  await writeFile(`${root}/layout.json`, JSON.stringify(layout));
  for (const name of ["findmnt", "lsblk", "sfdisk", "partx", "cryptsetup", "btrfs"]) await writeFile(`${root}/${name}`, mock, { mode: 0o755 });
  const env = { ...process.env, PATH: `${root}:${process.env.PATH}`, GROW_FIXTURE: root };
  const calls = async () => (await readFile(`${root}/calls`, "utf8")).trim().split("\n").map((line) => JSON.parse(line) as string[]);
  return { env, calls };
}

const MIB = 1024 ** 2;
const START_SECTORS = 2048;
const imageSize = 40 * GIB - 2 * MIB;
const filledSize = 100 * GIB - 2 * MIB;
const locate = [
  ["findmnt", "-no", "SOURCE", "/"],
  ["lsblk", "-nsrpo", "NAME,FSTYPE", "/dev/mapper/root"],
  ["lsblk", "-bdno", "PKNAME,PARTN,START,SIZE", "/dev/sda2"],
  ["lsblk", "-bdno", "SIZE", "/dev/sda"],
];
const growPartition = ["sfdisk", "--no-reread", "--no-tell-kernel", "--force", "-N", "2", "/dev/sda", `, ${filledSize / 512}\n`];
const resizeMapping = ["cryptsetup", "resize", "--key-file", "/crypto_keyfile.bin", "root"];
const resizeFilesystem = ["btrfs", "filesystem", "resize", "max", "/"];

describe("octo-grow-root", () => {
  it("grows the LUKS partition, tells the kernel, then resizes the unlocked mapping before btrfs", async () => {
    const h = await fixture({ start: START_SECTORS, size: imageSize, disk: 100 * GIB });
    const { stdout } = await run("bash", [script], { env: h.env });
    expect(stdout).toContain("growing /dev/sda2");
    expect(await h.calls()).toEqual([...locate, growPartition, ["partx", "--update", "--nr", "2", "/dev/sda"], resizeMapping, resizeFilesystem]);
  });

  it("grows to whole mebibytes so the LUKS sector size divides the partition on a disk of any size", async () => {
    const h = await fixture({ start: START_SECTORS, size: imageSize, disk: 100 * GIB + 300 * 1024 + 512 });
    await run("bash", [script], { env: h.env });
    expect((await h.calls())[4]).toEqual(growPartition);
  });

  it("leaves a partition that already fills the disk alone but still resizes the mapping and filesystem to it", async () => {
    const h = await fixture({ start: START_SECTORS, size: filledSize, disk: 100 * GIB });
    const { stdout } = await run("bash", [script], { env: h.env });
    expect(stdout).toContain("already fills /dev/sda");
    expect(await h.calls()).toEqual([...locate, resizeMapping, resizeFilesystem]);
  });

  it("stops before touching the kernel, mapping or filesystem when the partition table write fails", async () => {
    const h = await fixture({ start: START_SECTORS, size: imageSize, disk: 100 * GIB, sfdiskFails: true });
    await expect(run("bash", [script], { env: h.env })).rejects.toMatchObject({ code: 3 });
    expect((await h.calls()).map((call) => call[0])).toEqual(["findmnt", "lsblk", "lsblk", "lsblk", "sfdisk"]);
  });

  it("leaves btrfs alone when the boot key cannot resize the mapping", async () => {
    const h = await fixture({ start: START_SECTORS, size: filledSize, disk: 100 * GIB, cryptsetupFails: true });
    await expect(run("bash", [script], { env: h.env })).rejects.toMatchObject({ code: 4 });
    expect((await h.calls()).at(-1)).toEqual(resizeMapping);
  });

  it("refuses a root that is not on a LUKS volume before reading the partition table", async () => {
    const h = await fixture({ unencrypted: true, start: START_SECTORS, size: imageSize, disk: 100 * GIB });
    await expect(run("bash", [script], { env: h.env })).rejects.toMatchObject({ code: 1, stderr: expect.stringContaining("/ is on /dev/sda2, which is not a LUKS volume") });
    expect((await h.calls()).map((call) => call[0])).toEqual(["findmnt", "lsblk"]);
  });
});
