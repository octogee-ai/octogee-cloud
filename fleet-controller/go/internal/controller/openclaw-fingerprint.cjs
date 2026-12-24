/* global aotExecutable, fs, launcher, openClawGatewayProcess */
const assert = require("node:assert/strict");
const { createHash } = require("node:crypto");
const path = require("node:path");

const nativePackage = "/usr/local/lib/node_modules/openclaw";
const aotRoot = "/opt/openclaw-aot";
const imageRoots = [
  nativePackage,
  aotRoot,
  "/opt/openclaw-runtime-deps",
  "/octogee/extensions",
];
const imageFiles = [
  "/usr/local/bin/node",
  "/usr/local/bin/openclaw",
  "/usr/local/bin/entrypoint.sh",
  "/octogee/gateway/bundled-entrypoint-runner.sh",
  "/etc/ld.so.conf",
  "/etc/ld.so.conf.d",
  "/etc/ld.so.cache",
  "/etc/ld.so.preload",
];
const allowedImageFile = file => imageRoots.some(root => file === root || file.startsWith(root + "/")) ||
  imageFiles.some(root => file === root || file.startsWith(root + "/")) ||
  /^\/(?:usr\/lib(?:64)?|lib(?:64)?)\//.test(file);

function executableMappings(proc, expectedExe) {
  const files = new Set();
  for (const row of fs.readFileSync(proc + "/maps", "utf8").split("\n")) {
    if (!row) continue;
    const permMatch = /^\S+\s+(\S+)/.exec(row);
    assert.ok(permMatch);
    const perms = permMatch[1];
    if (expectedExe === aotExecutable) {
      assert.ok(!(perms.includes("w") && perms.includes("x")));
    }
    const match = /^\S+\s+(\S+)\s+\S+\s+\S+\s+\S+\s+(\/.+)$/.exec(row);
    if (!match?.[1].includes("x")) continue;
    const file = match[2];
    assert.ok(allowedImageFile(file) && !file.endsWith(" (deleted)"));
    files.add(file);
  }
  assert.ok(files.has(expectedExe));
  return [...files].sort();
}

function fingerprint(proc, executable, mappings) {
  const digest = createHash("sha256");
  const chunk = Buffer.allocUnsafe(256 * 1024);
  let files = 0;
  let bytes = 0;
  const append = value => digest.update(JSON.stringify(value) + "\0");

  function fileContent(name, stat) {
    bytes += stat.size;
    assert.ok(bytes <= 2 * 1024 * 1024 * 1024);
    append(stat.size);
    const fd = fs.openSync(name, fs.constants.O_RDONLY | fs.constants.O_NOFOLLOW);
    try {
      assert.equal(fs.fstatSync(fd).ino, stat.ino);
      let count;
      let total = 0;
      while ((count = fs.readSync(fd, chunk, 0, chunk.length, null)) > 0) {
        total += count;
        assert.ok(total <= stat.size);
        digest.update(chunk.subarray(0, count));
      }
      assert.equal(total, stat.size);
      const after = fs.fstatSync(fd);
      assert.deepEqual([after.ino, after.mode, after.uid, after.gid, after.size, after.mtimeMs],
        [stat.ino, stat.mode, stat.uid, stat.gid, stat.size, stat.mtimeMs]);
    } finally { fs.closeSync(fd); }
  }

  function verifyLink(name) {
    const link = fs.readlinkSync(name);
    append(link);
    const referent = path.resolve(path.dirname(name), link);
    assert.ok(allowedImageFile(referent));
    let real;
    try { real = fs.realpathSync(name); }
    catch (error) {
      if (error.code !== "ENOENT") throw error;
      append("absent");
      return;
    }
    assert.ok(allowedImageFile(real));
    if ([...imageRoots, ...imageFiles].some(root => real === root || real.startsWith(root + "/")) ||
        mappings.includes(real)) return;
    const stat = fs.lstatSync(real);
    assert.ok(stat.isFile());
    append([real, stat.mode, stat.uid, stat.gid]);
    fileContent(real, stat);
  }

  function visit(name, optional = false) {
    let stat;
    try { stat = fs.lstatSync(name); }
    catch (error) {
      if (!optional || error.code !== "ENOENT") throw error;
      append([name, "absent"]);
      return;
    }
    files++;
    assert.ok(files <= 80_000);
    append([name, stat.mode, stat.uid, stat.gid]);
    if (stat.isDirectory()) {
      for (const child of fs.readdirSync(name).sort()) visit(path.join(name, child));
      const after = fs.lstatSync(name);
      assert.equal(after.ino, stat.ino);
      assert.equal(after.mtimeMs, stat.mtimeMs);
    } else if (stat.isSymbolicLink()) {
      verifyLink(name);
    } else {
      assert.ok(stat.isFile());
      fileContent(name, stat);
    }
  }

  append(process.versions);
  const activeRoot = executable === aotExecutable ? aotRoot : nativePackage;
  for (const input of [...imageRoots, ...imageFiles]) {
    const required = input === activeRoot || input === launcher;
    visit(input, !required);
  }
  for (const mapped of mappings) visit(mapped);
  assert.deepEqual(openClawGatewayProcess(), { proc, executable });
  assert.deepEqual(executableMappings(proc, executable), mappings);
  return digest.digest("hex");
}

try {
  assert.equal(process.env.POD_UID, process.argv[1]);
  assert.equal(process.env.GATEWAY_CLASS, "shared");
  const { proc, executable } = openClawGatewayProcess();
  const mappings = executableMappings(proc, executable);
  process.stdout.write(fingerprint(proc, executable, mappings));
} catch {
  process.exitCode = 2;
}
