/* global fs, gatewayArgs, launcher, openClawGatewayProcess */
const { createHash } = require("node:crypto");
if (process.env.POD_UID !== process.argv[1] || process.env.GATEWAY_CLASS !== "shared") process.exit(2);
const { proc, executable } = openClawGatewayProcess();
const env = fs.readFileSync(proc + "/environ", "utf8").split("\0").filter(Boolean);
const localCredentials = new Set(["OPENCLAW_AGENT_STORE_DSN", "OPENCLAW_GATEWAY_TOKEN"]);
const runtimeEnv = env.filter(value => {
  const key = value.split("=", 1)[0];
  return /^(OPENCLAW_|NODE_|BUN_|GIGACAGE_|LD_|PATH$|HOME$)/.test(key) && !localCredentials.has(key);
}).sort();
process.stdout.write(createHash("sha256").update(JSON.stringify({ executable, args: [launcher, ...gatewayArgs], runtimeEnv })).digest("hex"));
