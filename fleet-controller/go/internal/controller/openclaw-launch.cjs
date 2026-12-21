const { createHash } = require("node:crypto");
const fs = require("node:fs");
if (process.env.POD_UID !== process.argv[1] || process.env.GATEWAY_CLASS !== "shared") process.exit(2);
const launcher = "/usr/local/bin/openclaw";
const nodeExecutable = "/usr/local/bin/node";
const aotExecutable = "/opt/openclaw-aot/openclaw";
const expectedArgs = [launcher, "gateway", "run", "--bind", "lan", "--port", "18789"];
const candidates = [];
for (const pid of fs.readdirSync("/proc").filter(value => /^[1-9]\d*$/.test(value))) {
  const proc = "/proc/" + pid;
  try {
    const args = fs.readFileSync(proc + "/cmdline", "utf8").split("\0").filter(Boolean);
    if (!args.includes(launcher) && !args.includes(aotExecutable)) continue;
    const env = fs.readFileSync(proc + "/environ", "utf8").split("\0").filter(Boolean);
    candidates.push({ args, env, executable: fs.readlinkSync(proc + "/exe") });
  } catch (error) {
    if (!["ENOENT", "ESRCH"].includes(error.code)) process.exit(3);
  }
}
if (candidates.length !== 1) process.exit(4);
const { args, env, executable } = candidates[0];
const isNode = executable === nodeExecutable && JSON.stringify(args.slice(1)) === JSON.stringify(expectedArgs);
const isAot = executable === aotExecutable && (args[0] === launcher || args[0] === aotExecutable) && JSON.stringify(args.slice(1)) === JSON.stringify(expectedArgs.slice(1));
if (!isNode && !isAot) process.exit(5);
const localCredentials = new Set(["OPENCLAW_AGENT_STORE_DSN", "OPENCLAW_GATEWAY_TOKEN"]);
const runtimeEnv = env.filter(value => {
  const key = value.split("=", 1)[0];
  return /^(OPENCLAW_|NODE_|BUN_|GIGACAGE_|LD_|PATH$|HOME$)/.test(key) && !localCredentials.has(key);
}).sort();
process.stdout.write(createHash("sha256").update(JSON.stringify({ executable, args: expectedArgs, runtimeEnv })).digest("hex"));
