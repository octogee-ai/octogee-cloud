#!/usr/bin/env node
import { randomBytes } from "node:crypto";
import { execFileSync } from "node:child_process";
import { closeSync, constants, existsSync, openSync, lstatSync, mkdirSync, readFileSync, realpathSync, writeFileSync, renameSync } from "node:fs";
import { homedir } from "node:os";
import { join, resolve } from "node:path";
import { checkout, validateRepository } from "./github.mjs";
import { profile } from "./profile.mjs";

const image = "octogee-connectors:local";
const env = process.env;

function privateDirectory(path) {
  mkdirSync(path, { recursive: true, mode: 0o700 });
  const stat = lstatSync(path);
  if (!stat.isDirectory() || stat.uid !== process.getuid() || (stat.mode & 0o077)) {
    throw new Error("Use a private directory you own (mode 0700) for " + path);
  }
  return realpathSync(path);
}

export function docker(args, options = {}) {
  const binary = ["/usr/bin/docker", "/usr/local/bin/docker", "/opt/homebrew/bin/docker",
    join(homedir(), ".docker/bin/docker"), "/snap/bin/docker"].find(path => existsSync(path));
  if (!binary) throw new Error("Install the Docker CLI");
  return execFileSync(binary, args, { stdio: "inherit", ...options });
}

export function containerOptions(file, state, workspace, secrets) {
  return [
    "--user", process.getuid() + ":" + process.getgid(), "--cap-drop=ALL",
    "--security-opt=no-new-privileges", "--read-only", "--tmpfs", "/tmp:rw,nosuid,nodev",
    "--tmpfs", "/work:rw,nosuid,nodev,mode=1777",
    "--mount", "type=bind,src=" + file + ",dst=/etc/octogee.json,readonly",
    "--mount", "type=bind,src=" + state + ",dst=/state",
    "--mount", "type=bind,src=" + workspace + ",dst=/work/repo",
    ...secrets.flatMap(key => ["--env", key]),
  ];
}

export function bindProject(lock, boundary) {
  try {
    writeFileSync(lock, boundary, { flag: "wx", mode: 0o600 });
  } catch (error) {
    if (error.code !== "EEXIST") throw error;
    const fd = openSync(lock, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
    try {
      if (readFileSync(fd, "utf8") !== boundary) throw new Error("Different project or channel. Choose a fresh OCTOGEE_HOME.");
    } finally {
      closeSync(fd);
    }
  }
}

async function start(target, checkOnly) {
  const { config, secrets } = profile(target, env);
  validateRepository(env);
  const dir = resolve(env.OCTOGEE_HOME || join(homedir(), ".octogee-cloud"));
  if (/[,:\n]/.test(dir) || dir === "/" || dir === homedir()) throw new Error("Choose a dedicated OCTOGEE_HOME without commas or colons");
  if (process.getuid() === 0) throw new Error("Run as a non-root Docker user");
  execFileSync("/usr/bin/git", ["--version"]);
  docker(["info", "--format", "{{.ServerVersion}}"]);
  console.log("Local configuration valid. No remote credentials verified.");
  if (checkOnly) return;
  const home = privateDirectory(dir);
  const state = privateDirectory(join(home, "state"));
  const workspace = join(home, "workspace");
  const file = join(home, "openclaw.json");
  const name = "octogee-" + target;
  const existing = docker(["ps", "-a", "--format", "{{.Names}}"], { stdio: "pipe", encoding: "utf8" });
  if (existing.split("\n").includes(name)) throw new Error("Already installed. See docs/connectors.md to reconfigure " + name);
  const channel = target === "teams" ? config.channels.msteams : config.channels.slack;
  const boundary = JSON.stringify([target, env.GITHUB_REPO, channel.tenantId,
    channel.appId, Object.keys(channel.teams || channel.channels), Object.values(channel.teams || {}).map(t => Object.keys(t.channels))]);
  const lock = join(home, "project.json");
  bindProject(lock, boundary);
  const dockerfile = readFileSync(new URL("Dockerfile", import.meta.url));
  docker(["build", "-t", image, "-"], { input: dockerfile, stdio: ["pipe", "inherit", "inherit"] });
  const repo = await checkout(env, workspace);
  console.log("Review branch", repo.branch, "based on", repo.base);
  const temp = file + "." + randomBytes(8).toString("hex");
  writeFileSync(temp, JSON.stringify(config, null, 2), { flag: "wx", mode: 0o600 });
  renameSync(temp, file);
  const options = containerOptions(file, state, workspace, secrets);
  const { GITHUB_TOKEN: _token, ...host } = env;
  const runtime = { env: { ...host, OPENCLAW_GATEWAY_TOKEN: randomBytes(32).toString("hex") } };
  docker(["run", "--rm", "--network=none", ...options, image, "config", "validate"], runtime);
  const ports = target === "teams" ? ["-p", "127.0.0.1:18789:18789"] : [];
  docker(["run", "-d", "--init", "--name", name, "--restart=unless-stopped",
    ...ports, ...options, image], runtime);
  console.log("Started " + name + ". Verify delivery using docs/" + target + ".md");
}

if (import.meta.main) {
  process.umask(0o077);
  start(process.argv[2], process.argv.includes("--check-only")).catch(error => {
    console.error(error.message);
    process.exitCode = 1;
  });
}
