const fs = require("node:fs");

const launcher = "/usr/local/bin/openclaw";
const nodeExecutable = "/usr/local/bin/node";
const aotExecutable = "/opt/openclaw-aot/openclaw";
const gatewayArgs = ["gateway", "run", "--bind", "lan", "--port", "18789"];

function openClawGatewayProcess() {
  const names = ["openclaw", launcher, aotExecutable];
  const gateways = [];
  for (const pid of fs.readdirSync("/proc").filter(name => /^[1-9]\d*$/.test(name))) {
    const proc = "/proc/" + pid;
    try {
      const args = fs.readFileSync(proc + "/cmdline", "utf8").split("\0").filter(Boolean);
      const nameIndex = args.findIndex(arg => names.includes(arg));
      const commandIndex = nameIndex < 0 ? -1 : args.indexOf("gateway", nameIndex + 1);
      if (commandIndex < 0 || !/^(run$|-)/.test(args[commandIndex + 1] ?? "run")) continue;
      const executable = fs.readlinkSync(proc + "/exe");
      const isNode = executable === nodeExecutable && args[1] === launcher && JSON.stringify(args.slice(2)) === JSON.stringify(gatewayArgs);
      const isAot = executable === aotExecutable && names.includes(args[0]) && JSON.stringify(args.slice(1)) === JSON.stringify(gatewayArgs);
      if (!isNode && !isAot) throw new Error("unexpected OpenClaw gateway process");
      gateways.push({ proc, executable });
    } catch (error) {
      if (!["ENOENT", "ESRCH"].includes(error.code)) throw error;
    }
  }
  if (gateways.length !== 1) throw new Error("expected one OpenClaw gateway process, found " + gateways.length);
  return gateways[0];
}

module.exports = { openClawGatewayProcess };
