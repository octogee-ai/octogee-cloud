const assert = require("node:assert/strict");
const { createHash } = require("node:crypto");
const fs = require("node:fs");
const path = require("node:path");

const nativePackage = "/usr/local/lib/node_modules/openclaw";
const aotRoot = "/opt/openclaw-aot";
const aotRuntimeDist = "/opt/openclaw-aot/runtime/dist/";
const nodeExecutable = "/usr/local/bin/node";
const aotExecutable = "/opt/openclaw-aot/openclaw";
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
const args = ["/usr/local/bin/openclaw", "gateway", "run", "--bind", "lan", "--port", "18789"];
const aotLaunchNames = new Set(["openclaw", args[0], aotExecutable]);
const isAotWorker = (cmd, executable) =>
  executable === aotExecutable &&
  cmd[0] === aotExecutable &&
  cmd[1] === "--no-install" &&
  typeof cmd[2] === "string" &&
  path.posix.isAbsolute(cmd[2]) &&
  path.posix.normalize(cmd[2]) === cmd[2] &&
  cmd[2].startsWith(aotRuntimeDist);
const coveredByRoots = file => [...imageRoots, ...imageFiles].some(root => file === root || file.startsWith(root + "/"));
const allowedImageFile = file => coveredByRoots(file) ||
  /^\/(?:usr\/lib(?:64)?|lib(?:64)?)\//.test(file);

function openClawProcess() {
  const candidates = [];
  const workers = [];
  for (const pid of fs.readdirSync("/proc").filter(name => /^[1-9]\d*$/.test(name))) {
    const proc = "/proc/" + pid;
    try {
      const cmd = fs.readFileSync(proc + "/cmdline", "utf8").split("\0").filter(Boolean);
      if (!cmd.includes(args[0]) && !cmd.includes(aotExecutable) && !(cmd[0] === "openclaw" && cmd[1] === "gateway")) continue;
      const executable = fs.readlinkSync(proc + "/exe");
      if (isAotWorker(cmd, executable)) {
        workers.push(proc);
        continue;
      }
      const isNode = executable === nodeExecutable && JSON.stringify(cmd.slice(1)) === JSON.stringify(args);
      const isAot = executable === aotExecutable && aotLaunchNames.has(cmd[0]) && JSON.stringify(cmd.slice(1)) === JSON.stringify(args.slice(1));
      assert.ok(isNode || isAot);
      candidates.push({ proc, executable });
    } catch (error) {
      if (!["ENOENT", "ESRCH"].includes(error.code)) throw error;
    }
  }
  assert.equal(candidates.length, 1);
  if (candidates[0].executable !== aotExecutable) assert.equal(workers.length, 0);
  return { ...candidates[0], workers };
}

function inspectProcesses() {
  const { proc, executable, workers } = openClawProcess();
  const mappings = mappedExecutables(fs.readFileSync(proc + "/maps", "utf8"), executable);
  assert.ok(mappings.has(executable));
  for (const worker of workers) checkWorker(worker);
  return { proc, executable, mappings: [...mappings].sort() };
}

function checkWorker(proc) {
  let maps;
  try { maps = fs.readFileSync(proc + "/maps", "utf8"); }
  catch (error) {
    if (!["ENOENT", "ESRCH"].includes(error.code)) throw error;
    return;
  }
  mappedExecutables(maps, aotExecutable);
}

function mappedExecutables(maps, expectedExe) {
  const files = new Set();
  for (const row of maps.split("\n")) {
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
  return files;
}

function fingerprint(processes) {
  const { executable, mappings } = processes;
  const digest = createHash("sha256");
  const chunk = Buffer.allocUnsafe(256 * 1024);
  const visited = new Set();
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
    if (coveredByRoots(real) || visited.has(real)) return;
    visited.add(real);
    const stat = fs.lstatSync(real);
    assert.ok(stat.isFile());
    append([real, stat.mode, stat.uid, stat.gid]);
    fileContent(real, stat);
  }

  function visit(name, optional = false) {
    if (visited.has(name)) return;
    visited.add(name);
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
    const required = input === activeRoot || input === args[0];
    visit(input, !required);
  }
  append(mappings);
  for (const mapped of mappings) {
    if (!coveredByRoots(mapped)) visit(mapped);
  }
  assert.deepEqual(inspectProcesses(), processes);
  return digest.digest("hex");
}

try {
  assert.equal(process.env.POD_UID, process.argv[1]);
  assert.equal(process.env.GATEWAY_CLASS, "shared");
  process.stdout.write(fingerprint(inspectProcesses()));
} catch {
  process.exitCode = 2;
}
