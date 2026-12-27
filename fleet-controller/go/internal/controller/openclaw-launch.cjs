const { createHash } = require("node:crypto");
const fs = require("node:fs");
const path = require("node:path");
if (process.env.POD_UID !== process.argv[1] || process.env.GATEWAY_CLASS !== "shared") process.exit(2);
const launcher = "/usr/local/bin/openclaw";
const nodeExecutable = "/usr/local/bin/node";
const aotExecutable = "/opt/openclaw-aot/openclaw";
const aotRuntimeDist = "/opt/openclaw-aot/runtime/dist/";
const longRunningWorkers = ["infra/directory-watch-host.worker.js", "process/spawn-broker/worker.js"].map(file => aotRuntimeDist + file);
const codeLoadingVariables = ["LD_PRELOAD", "LD_AUDIT", "LD_LIBRARY_PATH", "BUN_OPTIONS", "BUN_BE_BUN"];
const expectedArgs = [launcher, "gateway", "run", "--bind", "lan", "--port", "18789"];
const aotLaunchNames = new Set(["openclaw", launcher, aotExecutable]);
const isAotWorker = (args, executable) =>
  executable === aotExecutable &&
  args[0] === aotExecutable &&
  args[1] === "--no-install" &&
  typeof args[2] === "string" &&
  path.posix.isAbsolute(args[2]) &&
  path.posix.normalize(args[2]) === args[2] &&
  args[2].startsWith(aotRuntimeDist);
const localCredentials = new Set(["OPENCLAW_AGENT_STORE_DSN", "OPENCLAW_GATEWAY_TOKEN", "NODE_CHANNEL_FD"]);
const filterRuntimeEnv = env => env.filter(value => {
  const key = value.split("=", 1)[0];
  return /^(OPENCLAW_|NODE_|BUN_|GIGACAGE_|LD_|PATH$|HOME$)/.test(key) && !localCredentials.has(key);
}).sort();
const candidates = [];
const workerEnvs = [];
let hasAotWorkers = false;
for (const pid of fs.readdirSync("/proc").filter(value => /^[1-9]\d*$/.test(value))) {
  const proc = "/proc/" + pid;
  try {
    const args = fs.readFileSync(proc + "/cmdline", "utf8").split("\0").filter(Boolean);
    if (!args.includes(launcher) && !args.includes(aotExecutable) && !(args[0] === "openclaw" && args[1] === "gateway")) continue;
    const executable = fs.readlinkSync(proc + "/exe");
    if (isAotWorker(args, executable)) {
      hasAotWorkers = true;
      if (!longRunningWorkers.includes(args[2])) continue;
      const workerEnv = fs.readFileSync(proc + "/environ", "utf8").split("\0").filter(Boolean);
      if (workerEnv.length) workerEnvs.push(workerEnv);
      continue;
    }
    const isNode = executable === nodeExecutable && JSON.stringify(args.slice(1)) === JSON.stringify(expectedArgs);
    const isAot = executable === aotExecutable && aotLaunchNames.has(args[0]) && JSON.stringify(args.slice(1)) === JSON.stringify(expectedArgs.slice(1));
    if (!isNode && !isAot) process.exit(5);
    const env = fs.readFileSync(proc + "/environ", "utf8").split("\0").filter(Boolean);
    candidates.push({ env, executable, isAot });
  } catch (error) {
    if (!["ENOENT", "ESRCH"].includes(error.code)) process.exit(3);
  }
}
if (candidates.length !== 1) process.exit(4);
const { env, executable, isAot } = candidates[0];
if (!isAot && hasAotWorkers) process.exit(5);
const runtimeEnv = filterRuntimeEnv(env);
const codeLoading = env => JSON.stringify(codeLoadingVariables.map(key => env.find(value => value.startsWith(key + "=")) ?? null));
const workerCodeLoading = new Set(workerEnvs.map(codeLoading));
workerCodeLoading.delete(codeLoading(env));
process.stdout.write(createHash("sha256").update(JSON.stringify({ executable, args: expectedArgs, runtimeEnv, workerCodeLoading: [...workerCodeLoading].sort() })).digest("hex"));
